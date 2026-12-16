package shopsub

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// AddressInput is a shipping address as the buyer typed it.
type AddressInput struct {
	Name    string
	Line1   string
	Line2   string
	City    string
	Postal  string
	Country string
}

// Address refusals.
var (
	ErrInvalidAddress = newErr(http.StatusUnprocessableEntity, "shop_subscription.invalid_address",
		"the address needs a name, a street, a city, a postal code and a two-letter country")
	ErrCountryNotAllowed = newErr(http.StatusUnprocessableEntity, "shop_subscription.country_not_allowed",
		"this plan does not deliver to that country")
)

// NormalizeAddress trims the fields, normalizes the country and checks the
// address with THE shop rule every attempt applies again
// (shop.ValidateShippingAddress: lengths, street, city, country, postal code
// of the country), then against the plan: a country the plan ships to and
// never in the EU (spec 73 §3.6, §10.3). A subscription therefore never
// starts with an address its orders would refuse. buyerName fills an empty
// Name. A shop refusal comes back as ErrInvalidAddress with the shop's code
// in Details["reason"].
func NormalizeAddress(in AddressInput, buyerName string, plan gen.ShopSubscriptionPlanRow) (gen.ShopSubscriptionAddressRow, error) {
	a := gen.ShopSubscriptionAddressRow{
		ShipName: strings.TrimSpace(in.Name), ShipLine1: strings.TrimSpace(in.Line1), ShipLine2: strings.TrimSpace(in.Line2),
		ShipCity: strings.TrimSpace(in.City), ShipPostal: strings.TrimSpace(in.Postal),
	}
	if a.ShipName == "" {
		a.ShipName = strings.TrimSpace(buyerName)
	}
	country, ok := NormalizeCountry(in.Country)
	if !ok || a.ShipName == "" {
		return a, ErrInvalidAddress
	}
	if err := shop.ValidateShippingAddress(ShopAddress(a, country)); err != nil {
		e := *ErrInvalidAddress
		if se, ok := shop.AsError(err); ok {
			e.Details = map[string]any{"reason": se.Code}
		}
		return a, &e
	}
	if !PlanShipsTo(plan, country) {
		return a, ErrCountryNotAllowed
	}
	a.ShipCountry = country
	return a, nil
}

// ShopAddress is an address version as the shop's own address type.
func ShopAddress(a gen.ShopSubscriptionAddressRow, country string) shop.Address {
	return shop.Address{Name: a.ShipName, Address1: a.ShipLine1, Address2: a.ShipLine2, City: a.ShipCity,
		Postal: a.ShipPostal, Country: country}
}

// SaveAddressInput is a change of the address.
type SaveAddressInput struct {
	OrgID           uuid.UUID
	SubscriptionID  uuid.UUID
	ExpectedVersion int32
	Address         AddressInput
	Actor           Actor
	Channel         string
	Now             time.Time
}

// SaveAddressResult is the version written and the subscription's new
// version.
type SaveAddressResult struct {
	Address gen.ShopSubscriptionAddressRow
	Version int32
}

// SaveAddressTx writes a new version of the address on the caller's
// transaction, starting at the same cycle a box change would (FromCycleNo).
func SaveAddressTx(ctx context.Context, tx pgx.Tx, in SaveAddressInput) (SaveAddressResult, error) {
	q := gen.New(tx)
	sub, err := lockSubscription(ctx, q, in.SubscriptionID, in.OrgID)
	if err != nil {
		return SaveAddressResult{}, err
	}
	if sub.Version != in.ExpectedVersion {
		return SaveAddressResult{}, ErrVersionConflict
	}
	switch sub.Status {
	case StatusEnded, StatusCancelled:
		return SaveAddressResult{}, ErrTransitionRefused
	}
	plan, err := q.GetShopSubscriptionPlan(ctx, sub.PlanID, sub.OrgID)
	if err != nil {
		return SaveAddressResult{}, err
	}
	loc, err := LoadLocation(plan.Timezone)
	if err != nil {
		return SaveAddressResult{}, err
	}
	addr, err := NormalizeAddress(in.Address, sub.BuyerName, plan)
	if err != nil {
		return SaveAddressResult{}, err
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	cycles, err := q.ListShopSubscriptionCycles(ctx, sub.ID)
	if err != nil {
		return SaveAddressResult{}, err
	}
	from := FromCycleNo(now, loc, int(plan.SkipNoticeDays), versionCandidates(sub, cycles, plan, loc, now))
	addr.SubscriptionID, addr.FromCycleNo = sub.ID, from

	existing, err := q.GetShopSubscriptionAddressByFrom(ctx, sub.ID, from)
	switch {
	case isNoRows(err):
		if addr, err = q.InsertShopSubscriptionAddress(ctx, addr); err != nil {
			return SaveAddressResult{}, err
		}
	case err != nil:
		return SaveAddressResult{}, err
	default:
		addr.ID, addr.CreatedAt = existing.ID, existing.CreatedAt
		ok, err := q.UpdateShopSubscriptionAddress(ctx, addr)
		if err != nil {
			return SaveAddressResult{}, err
		}
		if !ok {
			return SaveAddressResult{}, ErrVersionConflict
		}
	}
	v, err := q.BumpShopSubscriptionVersion(ctx, sub.ID, sub.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return SaveAddressResult{}, ErrVersionConflict
	}
	if err != nil {
		return SaveAddressResult{}, err
	}
	// The journal names the country and the cycle only: the address itself is
	// personal data and lives in its own row.
	if err := Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventAddressChanged, Actor: in.Actor, Channel: in.Channel,
		Data: map[string]any{"from_cycle_no": from, "address_id": addr.ID.String(), "country": addr.ShipCountry}}); err != nil {
		return SaveAddressResult{}, err
	}
	return SaveAddressResult{Address: addr, Version: v}, nil
}
