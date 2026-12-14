package shop

// event_offers.go — the shop products an event offers in its ticket cart
// (spec 71 sections 4.1 and 5, migration 0239).
//
// An offer is a whole product of the event's own organization: physical and
// active when it is saved, so it can be handed over at the session. The list
// is replaced as a whole under the event's row lock, guarded by its version
// (count and latest updated_at of the rows), so two editors cannot silently
// overwrite each other. The shop's currency must be the currency of every
// session of the event that is not cancelled.
//
// The organizer's view reports, per offer, whether it can sell now and why
// not. The public feed reads the same rows through FeedOffers and shows only
// what a buyer can take.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/net/html"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/orgmodules"
)

// Bounds of an event's offers (the CHECK constraints of migration 0239).
const (
	MaxEventOffers          = 20
	DefaultOfferMaxPerOrder = 6
	MinOfferMaxPerOrder     = 1
	MaxOfferMaxPerOrder     = 99
	DefaultOfferCutoff      = 1440
	MaxOfferCutoff          = 43200
)

// Reasons an offer cannot sell now (EventOffer.UnsellableReason).
const (
	OfferProductArchived    = "product_archived"
	OfferProductNotPhysical = "product_not_physical"
	OfferOutOfStock         = "out_of_stock"
	OfferShopDisabled       = "shop_disabled"
	OfferModuleClosed       = "module_closed"
	OfferCurrencyMismatch   = "currency_mismatch"
)

// Refusals of the offers' routes.
var (
	ErrEventNotFound         = newErr(http.StatusNotFound, "event.not_found", "event not found")
	errOffersVersionRequired = newErr(http.StatusPreconditionRequired, "event_shop.version_required",
		"send the version of the offers list you loaded in If-Match (or the body's version), so a colleague's change is not overwritten")
)

// EventOfferInput is one item of a PUT body; nil takes the default.
type EventOfferInput struct {
	ProductID     uuid.UUID
	MaxPerOrder   *int
	CutoffMinutes *int
}

// EventOfferSpec is a validated offer; its index in the list is its position.
type EventOfferSpec struct {
	ProductID     uuid.UUID
	Position      int32
	MaxPerOrder   int32
	CutoffMinutes int32
}

// NormalizeEventOffers validates a PUT body's list and fills the defaults:
// at most MaxEventOffers items, no product twice, max_per_order 1..99,
// cutoff_minutes 0..43200. The array order is the display order.
func NormalizeEventOffers(in []EventOfferInput) ([]EventOfferSpec, error) {
	if len(in) > MaxEventOffers {
		return nil, invalid("event_shop.too_many_offers", fmt.Sprintf("an event offers at most %d products", MaxEventOffers))
	}
	seen := make(map[uuid.UUID]bool, len(in))
	out := make([]EventOfferSpec, 0, len(in))
	for i, o := range in {
		if o.ProductID == uuid.Nil {
			return nil, invalid("event_shop.invalid_offer", "every offer needs a product_id")
		}
		if seen[o.ProductID] {
			e := invalid("event_shop.duplicate_product", "a product is offered once per event")
			e.Details = map[string]any{"product_id": o.ProductID.String()}
			return nil, e
		}
		seen[o.ProductID] = true
		spec := EventOfferSpec{ProductID: o.ProductID, Position: int32(i), MaxPerOrder: DefaultOfferMaxPerOrder, CutoffMinutes: DefaultOfferCutoff}
		if o.MaxPerOrder != nil {
			if *o.MaxPerOrder < MinOfferMaxPerOrder || *o.MaxPerOrder > MaxOfferMaxPerOrder {
				e := invalid("event_shop.invalid_max_per_order", "max_per_order must be between 1 and 99")
				e.Details = map[string]any{"product_id": o.ProductID.String()}
				return nil, e
			}
			spec.MaxPerOrder = int32(*o.MaxPerOrder)
		}
		if o.CutoffMinutes != nil {
			if *o.CutoffMinutes < 0 || *o.CutoffMinutes > MaxOfferCutoff {
				e := invalid("event_shop.invalid_cutoff", "cutoff_minutes must be between 0 and 43200 (30 days)")
				e.Details = map[string]any{"product_id": o.ProductID.String()}
				return nil, e
			}
			spec.CutoffMinutes = int32(*o.CutoffMinutes)
		}
		out = append(out, spec)
	}
	return out, nil
}

// EventOffersVersion is the opaque version of an event's offers list: the
// number of rows and their latest updated_at in microseconds. An empty list
// is "0.0".
func EventOffersVersion(count int32, last *time.Time) string {
	var micros int64
	if last != nil {
		micros = last.UTC().UnixMicro()
	}
	return fmt.Sprintf("%d.%d", count, micros)
}

// NormalizeVersion strips what an HTTP client may wrap an ETag in (quotes,
// a weak W/ prefix, spaces).
func NormalizeVersion(v string) string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "W/")
	return strings.Trim(v, `"`)
}

// OfferUnsellableReason decides why an offer cannot sell now ("" when it
// can). The organization-wide reasons come first: they are the ones the
// organizer must fix before any product matters.
func OfferUnsellableReason(moduleFull, shopEnabled, currencyOK bool, p gen.ShopProductRow, variants []gen.ShopVariantRow) string {
	switch {
	case !moduleFull:
		return OfferModuleClosed
	case !shopEnabled:
		return OfferShopDisabled
	case !currencyOK:
		return OfferCurrencyMismatch
	case p.DeletedAt != nil || p.Status != ProductActive:
		return OfferProductArchived
	case p.Kind != KindPhysical:
		return OfferProductNotPhysical
	}
	for _, v := range variants {
		if Available(v) != 0 {
			return ""
		}
	}
	return OfferOutOfStock
}

// CurrenciesMatch reports whether every session currency is the shop's.
func CurrenciesMatch(shopCurrency string, sessionCurrencies []string) bool {
	for _, c := range sessionCurrencies {
		if !strings.EqualFold(strings.TrimSpace(c), shopCurrency) {
			return false
		}
	}
	return true
}

// EventOffer is one offer as the organizer sees it.
type EventOffer struct {
	gen.EventShopOfferRow
	Product  gen.ShopProductRow
	Images   []gen.ShopProductImageRow
	Variants []gen.ShopVariantRow
	// Sellable is UnsellableReason == "".
	Sellable         bool
	UnsellableReason string
}

// EventOffers is an event's whole offers list.
type EventOffers struct {
	Version  string
	Currency string
	Offers   []EventOffer
	Pricing  SalePricing
}

// shopCurrency is the shop's currency, DefaultCurrency before its settings
// are saved; enabled is false then.
func shopCurrency(ctx context.Context, q *gen.Queries, orgID uuid.UUID) (currency string, enabled bool, ageGate *int32, err error) {
	st, err := q.GetShopSettings(ctx, orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return DefaultCurrency, false, nil, nil
	}
	if err != nil {
		return "", false, nil, err
	}
	return st.Currency, st.Enabled, st.AgeGateMinAge, nil
}

// offerRows reads an event's offers with their products (deleted ones too),
// pictures and live variants.
func offerRows(ctx context.Context, q *gen.Queries, orgID, eventID uuid.UUID) ([]gen.EventShopOfferRow, map[uuid.UUID]ProductView, error) {
	rows, err := q.ListEventShopOffers(ctx, eventID, orgID)
	if err != nil {
		return nil, nil, err
	}
	if len(rows) == 0 {
		return rows, map[uuid.UUID]ProductView{}, nil
	}
	ids := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		ids[i] = r.ProductID
	}
	ps, err := q.ListShopProductsByIDsAnyState(ctx, orgID, ids)
	if err != nil {
		return nil, nil, err
	}
	vs, err := views(ctx, q, ps)
	if err != nil {
		return nil, nil, err
	}
	byID := make(map[uuid.UUID]ProductView, len(vs))
	for _, v := range vs {
		byID[v.ID] = v
	}
	return rows, byID, nil
}

// ListEventOffers reads an event's offers for the organizer. An event that
// is not the organization's answers ErrEventNotFound.
func (s *Service) ListEventOffers(ctx context.Context, orgID, eventID uuid.UUID) (EventOffers, error) {
	if err := s.ready(); err != nil {
		return EventOffers{}, err
	}
	ok, err := s.q.EventInOrg(ctx, eventID, orgID)
	if err != nil {
		return EventOffers{}, err
	}
	if !ok {
		return EventOffers{}, ErrEventNotFound
	}
	return s.readEventOffers(ctx, s.q, orgID, eventID)
}

func (s *Service) readEventOffers(ctx context.Context, q *gen.Queries, orgID, eventID uuid.UUID) (EventOffers, error) {
	n, last, err := q.EventShopOffersStamp(ctx, eventID)
	if err != nil {
		return EventOffers{}, err
	}
	currency, enabled, _, err := shopCurrency(ctx, q, orgID)
	if err != nil {
		return EventOffers{}, err
	}
	mode, err := orgmodules.ShopMode(ctx, q, orgID, time.Now())
	if err != nil {
		return EventOffers{}, err
	}
	sessionCurrencies, err := q.ListEventSaleCurrencies(ctx, eventID)
	if err != nil {
		return EventOffers{}, err
	}
	rows, products, err := offerRows(ctx, q, orgID, eventID)
	if err != nil {
		return EventOffers{}, err
	}
	out := EventOffers{Version: EventOffersVersion(n, last), Currency: currency, Offers: make([]EventOffer, 0, len(rows))}
	currencyOK := CurrenciesMatch(currency, sessionCurrencies)
	for _, r := range rows {
		p, found := products[r.ProductID]
		if !found {
			// The product row cannot vanish (no hard delete); treat a miss as
			// archived rather than fail the whole list.
			p = ProductView{ShopProductRow: gen.ShopProductRow{ID: r.ProductID, Status: ProductArchived}}
		}
		reason := OfferUnsellableReason(mode == orgmodules.ModeFull, enabled, currencyOK, p.ShopProductRow, p.Variants)
		out.Offers = append(out.Offers, EventOffer{
			EventShopOfferRow: r, Product: p.ShopProductRow, Images: p.Images, Variants: p.Variants,
			Sellable: reason == "", UnsellableReason: reason,
		})
	}
	if len(out.Offers) > 0 {
		out.Pricing, err = salePricing(ctx, q.DB(), orgID, false)
		if err != nil {
			return EventOffers{}, err
		}
	}
	return out, nil
}

// ReplaceEventOffers makes the event's offers exactly specs, in ONE
// transaction under the event's row lock. version is the list's version the
// editor loaded ("" answers 428 event_shop.version_required, another one 409
// event_shop.changed). Every product must be a live, active, physical product
// of the organization (422 event_shop.product_not_allowed), and the shop's
// currency the currency of every non-cancelled session of the event (422
// event_shop.currency_mismatch). An empty list clears the offers.
func (s *Service) ReplaceEventOffers(ctx context.Context, orgID, eventID uuid.UUID, version string, specs []EventOfferSpec) (EventOffers, error) {
	version = NormalizeVersion(version)
	err := s.inTx(ctx, func(_ pgx.Tx, q *gen.Queries) error {
		if err := q.LockEventInOrg(ctx, eventID, orgID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrEventNotFound
			}
			return err
		}
		if version == "" {
			return errOffersVersionRequired
		}
		n, last, err := q.EventShopOffersStamp(ctx, eventID)
		if err != nil {
			return err
		}
		if cur := EventOffersVersion(n, last); cur != version {
			e := newErr(http.StatusConflict, "event_shop.changed",
				"the event's shop offers were changed by someone else since they were loaded; reload them and apply the change again")
			e.Details = map[string]any{"version": cur}
			return e
		}
		for _, sp := range specs {
			p, err := q.GetShopProduct(ctx, sp.ProductID, orgID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			reason := ""
			switch {
			case err != nil:
				reason = "not_found"
			case p.Kind != KindPhysical:
				reason = "not_physical"
			case p.Status != ProductActive:
				reason = "not_active"
			}
			if reason != "" {
				e := invalid("event_shop.product_not_allowed",
					"only an active physical product of this organization's shop can be offered with tickets")
				e.Details = map[string]any{"product_id": sp.ProductID.String(), "reason": reason}
				return e
			}
		}
		if len(specs) > 0 {
			currency, _, _, err := shopCurrency(ctx, q, orgID)
			if err != nil {
				return err
			}
			sessionCurrencies, err := q.ListEventSaleCurrencies(ctx, eventID)
			if err != nil {
				return err
			}
			if !CurrenciesMatch(currency, sessionCurrencies) {
				e := invalid("event_shop.currency_mismatch",
					"the shop sells in "+currency+" but the event's tickets are sold in another currency; goods and tickets are paid in one payment")
				e.Details = map[string]any{"shop_currency": currency, "session_currencies": sessionCurrencies}
				return e
			}
		}
		if err := q.DeleteEventShopOffers(ctx, eventID); err != nil {
			return err
		}
		for _, sp := range specs {
			if err := q.InsertEventShopOffer(ctx, gen.InsertEventShopOfferParams{
				OrgID: orgID, EventID: eventID, ProductID: sp.ProductID, Position: sp.Position,
				MaxPerOrder: sp.MaxPerOrder, CutoffMinutes: sp.CutoffMinutes,
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return EventOffers{}, err
	}
	return s.readEventOffers(ctx, s.q, orgID, eventID)
}

// ─────────────────────────────────────────────────────────────────────────────
// The public feed
// ─────────────────────────────────────────────────────────────────────────────

// FeedOffer is an offer a buyer may see: an active physical product with its
// pictures and the variants that still have stock.
type FeedOffer struct {
	gen.EventShopOfferRow
	Product  gen.ShopProductRow
	Images   []gen.ShopProductImageRow
	Variants []gen.ShopVariantRow
}

// FeedOffersBlock is what the feed needs to show the step "add goods".
type FeedOffersBlock struct {
	Currency      string
	AgeGateMinAge *int32
	Offers        []FeedOffer
	Pricing       SalePricing
}

// FeedOffers reads, on q (the feed's pool, no locks), the offers an event
// may show its buyers on a sales channel. ok is false when the step is not
// available at all: the storefront is closed, the shop module is not
// connected today, the channel cannot sell a combined cart, or the shop's
// currency is not the event's. Products that are not active and physical
// and variants without stock are left out.
func FeedOffers(ctx context.Context, q *gen.Queries, orgID, eventID, channelID uuid.UUID, now time.Time) (FeedOffersBlock, bool, error) {
	rows, err := q.ListEventShopOffers(ctx, eventID, orgID)
	if err != nil || len(rows) == 0 {
		return FeedOffersBlock{}, false, err
	}
	currency, enabled, ageGate, err := shopCurrency(ctx, q, orgID)
	if err != nil || !enabled {
		return FeedOffersBlock{}, false, err
	}
	mode, err := orgmodules.ShopMode(ctx, q, orgID, now)
	if err != nil || mode != orgmodules.ModeFull {
		return FeedOffersBlock{}, false, err
	}
	channel, err := q.GetSalesChannelByIDAnyKind(ctx, channelID, orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return FeedOffersBlock{}, false, nil
	}
	if err != nil || CheckLinkedShopChannel(channel) != nil {
		return FeedOffersBlock{}, false, err
	}
	sessionCurrencies, err := q.ListEventSaleCurrencies(ctx, eventID)
	if err != nil || !CurrenciesMatch(currency, sessionCurrencies) {
		return FeedOffersBlock{}, false, err
	}
	_, products, err := offerRows(ctx, q, orgID, eventID)
	if err != nil {
		return FeedOffersBlock{}, false, err
	}
	out := FeedOffersBlock{Currency: currency, AgeGateMinAge: ageGate}
	for _, r := range rows {
		p, found := products[r.ProductID]
		if !found || p.DeletedAt != nil || p.Status != ProductActive || p.Kind != KindPhysical {
			continue
		}
		var vs []gen.ShopVariantRow
		for _, v := range p.Variants {
			if Available(v) != 0 {
				vs = append(vs, v)
			}
		}
		if len(vs) == 0 {
			continue
		}
		out.Offers = append(out.Offers, FeedOffer{EventShopOfferRow: r, Product: p.ShopProductRow, Images: p.Images, Variants: vs})
	}
	if len(out.Offers) > 0 {
		out.Pricing, err = salePricing(ctx, q.DB(), orgID, false)
		if err != nil {
			return FeedOffersBlock{}, false, err
		}
	}
	return out, len(out.Offers) > 0, nil
}

// FeedAvailableCap is the most a buyer is told is left of a variant.
const FeedAvailableCap = 10

// FeedAvailable is a variant's stock as the feed shows it: capped at
// FeedAvailableCap, and the cap for a variant that does not track stock.
func FeedAvailable(v gen.ShopVariantRow) int {
	a := Available(v)
	if a < 0 || a > FeedAvailableCap {
		return FeedAvailableCap
	}
	return a
}

// OfferOrderUntil is the last moment an offer's goods can be ordered for a
// session that starts at start.
func OfferOrderUntil(start time.Time, cutoffMinutes int32) time.Time {
	return start.Add(-time.Duration(cutoffMinutes) * time.Minute)
}

// MaxSummaryLen caps the plain description the feed shows.
const MaxSummaryLen = 300

// PlainSummary is a product's short plain description: its SEO description
// when it has one, else the text of its body, whitespace collapsed and cut
// at MaxSummaryLen characters.
func PlainSummary(p gen.ShopProductRow) string {
	src := ""
	if p.SEODescription != nil && strings.TrimSpace(*p.SEODescription) != "" {
		src = *p.SEODescription
	} else {
		src = htmlText(p.BodyHTML)
	}
	text := strings.Join(strings.Fields(src), " ")
	if utf8.RuneCountInString(text) <= MaxSummaryLen {
		return text
	}
	r := []rune(text)
	return strings.TrimSpace(string(r[:MaxSummaryLen-1])) + "…"
}

// htmlText is the text content of an HTML fragment, blocks separated by a
// space.
func htmlText(s string) string {
	var b strings.Builder
	z := html.NewTokenizer(strings.NewReader(s))
	for {
		switch z.Next() {
		case html.ErrorToken:
			return b.String()
		case html.TextToken:
			b.Write(z.Text())
		case html.StartTagToken, html.EndTagToken, html.SelfClosingTagToken:
			b.WriteByte(' ')
		}
	}
}
