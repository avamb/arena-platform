package shopsub

// charge.go — step A of a token attempt: preparing the charge of a cycle
// (spec 73 §5.3 А, stage S4).
//
// One transaction, the subscription locked by its FIRST statement: the
// checks of the cycle, the shop and the card, the cycle's versions pinned,
// the attempt's order built (its goods held for an hour), the payment intent
// recorded under the attempt's id (the provider's order reference), the
// attempt written as prepared and the cycle moved to charging. No provider is
// called here; a check that fails blocks the cycle with its reason instead.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/customers"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// ChargeHold is how long the order of a token attempt holds its goods by its
// own expires_at (spec 73 §5.3 А); while the attempt is not final the hold
// lasts longer (gen.ShopSubscriptionOrderAttemptLiveSQL).
const ChargeHold = 60 * time.Minute

// Local hours a card is charged in, [ChargeWindowFrom, ChargeWindowTo) in the
// plan's zone (spec 73 §3.4).
const (
	ChargeWindowFrom = 8
	ChargeWindowTo   = 20
)

// InChargeWindow tells whether t falls in the charging hours of the zone.
func InChargeWindow(t time.Time, loc *time.Location) bool {
	h := t.In(loc).Hour()
	return h >= ChargeWindowFrom && h < ChargeWindowTo
}

// CardExpired tells whether a card whose expiry the provider wrote as MMYY
// has run out by now (it is valid through the last day of that month). An
// expiry arena cannot read is not taken as expired: the provider decides.
func CardExpired(mmyy string, now time.Time) bool {
	if len(mmyy) != 4 {
		return false
	}
	m, err1 := strconv.Atoi(mmyy[:2])
	y, err2 := strconv.Atoi(mmyy[2:])
	if err1 != nil || err2 != nil || m < 1 || m > 12 {
		return false
	}
	firstAfter := time.Date(2000+y, time.Month(m), 1, 0, 0, 0, 0, time.UTC).AddDate(0, 1, 0)
	return !now.Before(firstAfter)
}

// ChargeCard picks the card a cycle is charged with (spec 73 §5.3 А, §3.3):
// the pending card first (a new card is tried at the next charge), else the
// active one; it must belong to the current payment configuration, fit its
// mode (no test card on a live configuration) and not be expired. ok=false:
// no card can be charged.
func ChargeCard(pending, active *gen.ShopSubscriptionCardRow, configID uuid.UUID, configLive bool, now time.Time) (gen.ShopSubscriptionCardRow, bool) {
	for _, c := range []*gen.ShopSubscriptionCardRow{pending, active} {
		if c == nil || c.ProviderConfigID != configID || CardExpired(c.CardExp, now) {
			continue
		}
		if c.TestMode == configLive {
			continue
		}
		return *c, true
	}
	return gen.ShopSubscriptionCardRow{}, false
}

// preparedCharge is what step A wrote: the attempt and its order.
type preparedCharge struct {
	charge gen.ShopSubscriptionChargeRow
	order  gen.ShopOrderRow
	// blocked: the cycle was blocked instead (nothing else was written).
	blocked *blockOutcome
	// skipped: nothing to do now (outside the charging hours, not due,
	// already taken); nothing was written.
	skipped string
}

// prepareChargeTx is step A on tx (the caller commits). mod is the
// organization's current card-charging configuration, resolved before the
// transaction.
func (s *Service) prepareChargeTx(ctx context.Context, tx pgx.Tx, due gen.ShopSubscriptionDue, mod TokenModule, now time.Time) (preparedCharge, error) {
	q := gen.New(tx)
	system := Actor{Type: ActorSystem}
	sub, err := lockSubscription(ctx, q, due.SubscriptionID, due.OrgID)
	if err != nil {
		return preparedCharge{}, err
	}
	if sub.Status != StatusActive && sub.Status != StatusPastDue {
		return preparedCharge{skipped: "subscription_" + sub.Status}, nil
	}
	if sub.PaymentMode != PaymentToken {
		return preparedCharge{skipped: "link_mode"}, nil
	}
	cycle, err := q.GetShopSubscriptionCycleForUpdate(ctx, due.CycleID, sub.ID)
	if err != nil {
		return preparedCharge{}, err
	}
	if cycle.State != CycleScheduled && cycle.State != CycleDunning {
		return preparedCharge{skipped: "cycle_" + cycle.State}, nil
	}
	if cycle.ChargeAt.After(now) {
		return preparedCharge{skipped: "not_due"}, nil
	}
	if _, err := q.GetLiveShopSubscriptionChargeOfCycleForUpdate(ctx, cycle.ID); err == nil {
		return preparedCharge{skipped: "live_attempt"}, nil
	} else if !isNoRows(err) {
		return preparedCharge{}, err
	}
	plan, err := q.GetShopSubscriptionPlan(ctx, sub.PlanID, sub.OrgID)
	if err != nil {
		return preparedCharge{}, err
	}
	loc, err := LoadLocation(plan.Timezone)
	if err != nil {
		return preparedCharge{}, err
	}
	if !InChargeWindow(now, loc) {
		return preparedCharge{skipped: "outside_hours"}, nil
	}

	block := func(b blockOutcome) (preparedCharge, error) {
		if _, err := SetCycleStateTx(ctx, tx, cycle, CycleBlocked, b.Reason, system); err != nil {
			return preparedCharge{}, err
		}
		return preparedCharge{blocked: &b}, nil
	}
	if err := checkCurrency(ctx, q, sub, plan); err != nil {
		if errors.Is(err, ErrCurrencyChanged) {
			return block(blockOutcome{Reason: BlockCurrencyChanged})
		}
		return preparedCharge{}, err
	}
	pinned, err := pinCycleTx(ctx, q, sub, cycle)
	if err != nil {
		return preparedCharge{}, err
	}
	cycle = pinned.cycle
	switch {
	case *cycle.AmountMinor > plan.MaxCycleMinor:
		return block(blockOutcome{Reason: BlockOverLimit})
	case !PlanShipsTo(plan, pinned.address.ShipCountry):
		return block(blockOutcome{Reason: BlockCountryNotAllowed})
	case plan.MinAge != nil && sub.AgeConfirmedMin < *plan.MinAge:
		return block(blockOutcome{Reason: BlockAgeReconfirm})
	}

	// Cards are locked after the cycle (and its attempts), before the order.
	var pending, active *gen.ShopSubscriptionCardRow
	if c, err := q.GetShopSubscriptionCardInStateForUpdate(ctx, sub.ID, CardPending); err == nil {
		pending = &c
	} else if !isNoRows(err) {
		return preparedCharge{}, err
	}
	if c, err := q.GetShopSubscriptionCardInStateForUpdate(ctx, sub.ID, CardActive); err == nil {
		active = &c
	} else if !isNoRows(err) {
		return preparedCharge{}, err
	}
	card, ok := ChargeCard(pending, active, mod.ConfigID, mod.Live, now)
	if !ok {
		return block(blockOutcome{Reason: BlockNoCard})
	}

	in := shop.SubscriptionOrderInput{
		OrgID: sub.OrgID, SubscriptionID: sub.ID, CycleID: cycle.ID, CustomerID: sub.CustomerID,
		Buyer:  shop.Buyer{Name: sub.BuyerName, Email: sub.BuyerEmail, Phone: sub.BuyerPhone},
		Ship:   ShopAddress(pinned.address, pinned.address.ShipCountry),
		Locale: sub.Locale, Currency: sub.Currency, ShippingFeeMinor: pinned.set.ShippingFeeMinor,
		HoldFor: ChargeHold, Now: now,
	}
	for _, it := range pinned.items {
		in.Lines = append(in.Lines, shop.SubscriptionLine{VariantID: it.VariantID, Qty: int(it.Qty), UnitPriceMinor: it.UnitPriceMinor})
	}
	if cycle.CycleNo == 1 && plan.GiftVariantID != nil {
		in.Gift = plan.GiftVariantID
		phone, _ := customers.NormalizePhone(sub.BuyerPhone, pinned.address.ShipCountry)
		in.GiftKeys = GiftKeys(sub.BuyerEmailNorm, phone)
	}
	placed, err := s.o.Shop.PlaceSubscriptionOrderTx(ctx, tx, in)
	if b, ok := shop.AsSubscriptionBlocked(err); ok {
		return block(blockOutcome{Reason: b.Reason, Items: b.Items, Code: b.Code})
	}
	if err != nil {
		return preparedCharge{}, err
	}

	chargeID := uuid.New()
	intent, err := q.InsertHostedPaymentAttempt(ctx, nil, sub.OrgID, CardProvider, chargeID.String(),
		placed.Order.Total, placed.Order.Currency, mod.configRef())
	if err != nil {
		return preparedCharge{}, fmt.Errorf("shopsub: record the payment attempt: %w", err)
	}
	if err := q.SetShopOrderPayment(ctx, placed.Order.ID, intent.ID, CardProvider); err != nil {
		return preparedCharge{}, err
	}
	cardID := card.ID
	charge, err := q.InsertShopSubscriptionCharge(ctx, gen.InsertShopSubscriptionChargeParams{
		ID: chargeID, CycleID: cycle.ID, LifecycleNo: sub.LifecycleNo, Kind: ChargeToken, CardID: &cardID,
		PaymentIntentID: intent.ID, ShopOrderID: placed.Order.ID, State: ChargePrepared,
	})
	if isUniqueViolation(err) {
		return preparedCharge{skipped: "live_attempt"}, ErrCycleBusy
	}
	if err != nil {
		return preparedCharge{}, fmt.Errorf("shopsub: record the token attempt: %w", err)
	}
	if _, err := SetCycleStateTx(ctx, tx, cycle, CycleCharging, "", system); err != nil {
		return preparedCharge{}, err
	}
	data := map[string]any{
		"charge_id": chargeID.String(), "kind": ChargeToken, "cycle_id": cycle.ID.String(), "cycle_no": cycle.CycleNo,
		"order_id": placed.Order.ID.String(), "amount_minor": placed.Order.Total, "currency": placed.Order.Currency,
		"card_id": card.ID.String(), "card_mask": card.CardMask, "gift_added": placed.GiftAdded,
	}
	if placed.GiftSkipped != "" {
		data["gift_skipped"] = placed.GiftSkipped
	}
	if err := Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventChargeCreated, Actor: system, Data: data}); err != nil {
		return preparedCharge{}, err
	}
	return preparedCharge{charge: charge, order: placed.Order}, nil
}
