package shopsub

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// MaxItemQty is the most of one position a box may hold
// (shop_subscription_items.qty).
const MaxItemQty = 48

// ItemChoice is one position the buyer picked.
type ItemChoice struct {
	VariantID uuid.UUID
	Qty       int
}

// Item refusals.
var (
	ErrInvalidBoxSize = newErr(http.StatusUnprocessableEntity, "shop_subscription.invalid_box_size",
		"choose one of the plan's box sizes")
	ErrInvalidItems = newErr(http.StatusUnprocessableEntity, "shop_subscription.invalid_items",
		"every position must be a product of the plan, and the quantities must fill the box exactly")
	ErrPriceChanged = newErr(http.StatusConflict, "shop_subscription.price_changed",
		"the monthly total changed; review it and try again")
	ErrOverLimit = newErr(http.StatusUnprocessableEntity, "shop_subscription.over_limit",
		"this box costs more than the plan allows per month")
)

// BuildItems turns a choice into the positions of a box version (spec 73
// §3.2): the size must be one of the plan's and the quantities must add up to
// it; every variant must be on the plan's list and on sale (present in
// current). A position that stays from the version in force keeps its own
// unit price (keep); an added one takes the current regular price, never a
// sale price. The positions come back sorted by variant id.
func BuildItems(plan gen.ShopSubscriptionPlanRow, planVariants map[uuid.UUID]bool, boxSize int, choice []ItemChoice,
	current map[uuid.UUID]int64, keep map[uuid.UUID]int64) ([]gen.ShopSubscriptionItemRow, error) {
	if !PlanAllowsBoxSize(plan, boxSize) {
		return nil, ErrInvalidBoxSize
	}
	if len(choice) == 0 {
		return nil, ErrInvalidItems
	}
	seen := map[uuid.UUID]bool{}
	sum := 0
	out := make([]gen.ShopSubscriptionItemRow, 0, len(choice))
	for _, c := range choice {
		if c.VariantID == uuid.Nil || c.Qty < 1 || c.Qty > MaxItemQty || seen[c.VariantID] || !planVariants[c.VariantID] {
			return nil, ErrInvalidItems
		}
		seen[c.VariantID] = true
		sum += c.Qty
		price, kept := keep[c.VariantID]
		if !kept {
			p, onSale := current[c.VariantID]
			if !onSale {
				return nil, ErrInvalidItems
			}
			price = p
		}
		out = append(out, gen.ShopSubscriptionItemRow{VariantID: c.VariantID, Qty: int16(c.Qty), UnitPriceMinor: price}) //nolint:gosec // qty <= 48
	}
	if sum != boxSize {
		return nil, ErrInvalidItems
	}
	sort.Slice(out, func(a, b int) bool { return out[a].VariantID.String() < out[b].VariantID.String() })
	return out, nil
}

// BoxTotal is what a cycle of the box costs: the positions plus shipping.
func BoxTotal(items []gen.ShopSubscriptionItemRow, shippingFeeMinor int64) (int64, error) {
	total := shippingFeeMinor
	for _, it := range items {
		if it.UnitPriceMinor < 0 || it.Qty < 1 {
			return 0, fmt.Errorf("shopsub: invalid position")
		}
		if it.UnitPriceMinor > (math.MaxInt64-total)/int64(it.Qty) {
			return 0, fmt.Errorf("shopsub: box total overflows")
		}
		total += it.UnitPriceMinor * int64(it.Qty)
	}
	return total, nil
}

// FromCycleNo picks the cycle a new version of the box or the address starts
// with (spec 73 §3.2): the first candidate, in cycle order, that is still
// open (not final, not pinned by an attempt) and whose charge is still far
// enough away by the SAME local-calendar-day rule as a skip (SkipAllowedAt in
// the plan's zone); when none qualifies, the cycle after the last candidate.
// candidates must include the next cycles not created yet (with their
// projected charge time), so the answer is never a cycle in the past.
func FromCycleNo(now time.Time, loc *time.Location, noticeDays int, candidates []CycleRef) int32 {
	sorted := append([]CycleRef(nil), candidates...)
	sort.Slice(sorted, func(a, b int) bool { return sorted[a].No < sorted[b].No })
	var last int32
	for _, c := range sorted {
		last = c.No
		if c.Pinned || CycleFinal(c.State) || c.State == CycleReview {
			continue
		}
		switch c.State {
		case CycleCharging, CycleLinkOpen, CycleDunning:
			continue
		}
		if SkipAllowedAt(now, c.ChargeAt, loc, noticeDays) {
			return c.No
		}
	}
	return last + 1
}

// versionCandidates are the existing cycles plus the next two not yet
// created, with projected charge times, for FromCycleNo. The next cycles are
// projected month by month from the LAST cycle's period month (one cycle per
// month), never as "the next anchor time after now": a subscription started
// on its anchor day before the charge hour would otherwise get a second
// charge in its first month.
func versionCandidates(sub gen.ShopSubscriptionRow, cycles []gen.ShopSubscriptionCycleRow, plan gen.ShopSubscriptionPlanRow,
	loc *time.Location, now time.Time) []CycleRef {
	refs := cycleRefs(cycles)
	anchor, hour := int(sub.AnchorDay), int(plan.ChargeHourLocal)
	var next time.Time
	if last, ok := lastPeriodMonth(cycles); ok {
		next = NextCycleChargeAt(last, anchor, hour, loc)
	} else {
		next = NextChargeAt(now, anchor, hour, loc)
	}
	refs = append(refs,
		CycleRef{No: sub.CycleSeq + 1, ChargeAt: next, State: CycleScheduled},
		CycleRef{No: sub.CycleSeq + 2, ChargeAt: NextCycleChargeAt(PeriodMonthOf(next, loc), anchor, hour, loc), State: CycleScheduled},
	)
	return refs
}

// lastPeriodMonth is the latest period month among the cycles that still
// count (a cancelled cycle's month may be taken again).
func lastPeriodMonth(cycles []gen.ShopSubscriptionCycleRow) (time.Time, bool) {
	var last time.Time
	ok := false
	for _, c := range cycles {
		if c.State == CycleCancelled {
			continue
		}
		if !ok || c.PeriodMonth.After(last) {
			last, ok = c.PeriodMonth, true
		}
	}
	return last, ok
}

// SaveItemsInput is a change of the box.
type SaveItemsInput struct {
	OrgID          uuid.UUID
	SubscriptionID uuid.UUID
	// ExpectedVersion is the subscription version the buyer saw;
	// ExpectedTotal the monthly total the buyer confirmed (nil skips it).
	ExpectedVersion int32
	ExpectedTotal   *int64
	BoxSize         int
	Items           []ItemChoice
	Actor           Actor
	Channel         string
	Now             time.Time
	// Consent is the buyer's agreement to a higher monthly amount (spec 73
	// §8.2); it is recorded in the items_changed entry like the consent of a
	// subscribe or a resume. nil when the amount did not grow.
	Consent *Consent
}

// SaveItemsResult is the version written and the cycle it starts with.
type SaveItemsResult struct {
	ItemSet gen.ShopSubscriptionItemSetRow
	Items   []gen.ShopSubscriptionItemRow
	Total   int64
	Version int32
}

// SaveItemsTx writes a new version of the box on the caller's transaction:
// the subscription is locked first (spec 73 §5.1), the version and the total
// the buyer saw are compared, prices of kept positions stay, and the version
// starts at FromCycleNo. A version for that cycle that no cycle pinned yet is
// rewritten in place.
func SaveItemsTx(ctx context.Context, tx pgx.Tx, in SaveItemsInput) (SaveItemsResult, error) {
	q := gen.New(tx)
	sub, err := lockSubscription(ctx, q, in.SubscriptionID, in.OrgID)
	if err != nil {
		return SaveItemsResult{}, err
	}
	if sub.Version != in.ExpectedVersion {
		return SaveItemsResult{}, ErrVersionConflict
	}
	switch sub.Status {
	case StatusEnded, StatusCancelled:
		return SaveItemsResult{}, ErrTransitionRefused
	}
	plan, err := q.GetShopSubscriptionPlan(ctx, sub.PlanID, sub.OrgID)
	if err != nil {
		return SaveItemsResult{}, err
	}
	if err := checkCurrency(ctx, q, sub, plan); err != nil {
		return SaveItemsResult{}, err
	}
	loc, err := LoadLocation(plan.Timezone)
	if err != nil {
		return SaveItemsResult{}, err
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	cycles, err := q.ListShopSubscriptionCycles(ctx, sub.ID)
	if err != nil {
		return SaveItemsResult{}, err
	}
	from := FromCycleNo(now, loc, int(plan.SkipNoticeDays), versionCandidates(sub, cycles, plan, loc, now))

	planVariants, current, err := planPrices(ctx, q, plan)
	if err != nil {
		return SaveItemsResult{}, err
	}
	keep := map[uuid.UUID]int64{}
	if inForce, err := q.GetShopSubscriptionItemSetAt(ctx, sub.ID, from); err == nil {
		kept, err := q.ListShopSubscriptionItems(ctx, inForce.ID)
		if err != nil {
			return SaveItemsResult{}, err
		}
		for _, it := range kept {
			keep[it.VariantID] = it.UnitPriceMinor
		}
	} else if !isNoRows(err) {
		return SaveItemsResult{}, err
	}
	items, err := BuildItems(plan, planVariants, in.BoxSize, in.Items, current, keep)
	if err != nil {
		return SaveItemsResult{}, err
	}
	total, err := BoxTotal(items, plan.ShippingFeeMinor)
	if err != nil {
		return SaveItemsResult{}, err
	}
	if in.ExpectedTotal != nil && *in.ExpectedTotal != total {
		e := *ErrPriceChanged
		e.Details = map[string]any{"total_minor": total}
		return SaveItemsResult{}, &e
	}
	if total > plan.MaxCycleMinor {
		return SaveItemsResult{}, ErrOverLimit
	}

	set, err := upsertItemSet(ctx, q, sub.ID, from, int16(in.BoxSize), plan.ShippingFeeMinor) //nolint:gosec // box size <= 48
	if err != nil {
		return SaveItemsResult{}, err
	}
	for i := range items {
		items[i].ItemSetID = set.ID
		if err := q.InsertShopSubscriptionItem(ctx, items[i]); err != nil {
			return SaveItemsResult{}, err
		}
	}
	v, err := q.BumpShopSubscriptionVersion(ctx, sub.ID, sub.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return SaveItemsResult{}, ErrVersionConflict
	}
	if err != nil {
		return SaveItemsResult{}, err
	}
	positions := make([]map[string]any, 0, len(items))
	for _, it := range items {
		positions = append(positions, map[string]any{"variant_id": it.VariantID.String(), "qty": it.Qty, "unit_price_minor": it.UnitPriceMinor})
	}
	data := map[string]any{"from_cycle_no": from, "box_size": in.BoxSize, "total_minor": total, "items": positions}
	if c := in.Consent; c != nil {
		data["consent_at"] = c.At.UTC()
		data["consent_terms_version"] = c.TermsVersion
		data["consent_text_sha256"] = c.TextSHA256
		data["consent_ip_hash"] = c.IPHash
	}
	if err := Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventItemsChanged, Actor: in.Actor, Channel: in.Channel,
		Data: data}); err != nil {
		return SaveItemsResult{}, err
	}
	return SaveItemsResult{ItemSet: set, Items: items, Total: total, Version: v}, nil
}

// upsertItemSet creates the version starting at from, or empties the one that
// already starts there (no cycle pinned it: FromCycleNo never picks a pinned
// cycle) so the caller writes its positions again.
func upsertItemSet(ctx context.Context, q *gen.Queries, subID uuid.UUID, from int32, boxSize int16, shipping int64) (gen.ShopSubscriptionItemSetRow, error) {
	existing, err := q.GetShopSubscriptionItemSetByFrom(ctx, subID, from)
	if isNoRows(err) {
		return q.InsertShopSubscriptionItemSet(ctx, subID, from, boxSize, shipping)
	}
	if err != nil {
		return gen.ShopSubscriptionItemSetRow{}, err
	}
	ok, err := q.UpdateShopSubscriptionItemSet(ctx, existing.ID, boxSize, shipping)
	if err != nil {
		return gen.ShopSubscriptionItemSetRow{}, err
	}
	if !ok {
		return gen.ShopSubscriptionItemSetRow{}, ErrVersionConflict
	}
	if err := q.DeleteShopSubscriptionItems(ctx, existing.ID); err != nil {
		return gen.ShopSubscriptionItemSetRow{}, err
	}
	existing.BoxSize, existing.ShippingFeeMinor = boxSize, shipping
	return existing, nil
}

// planPrices reads the plan's list and the current regular price of each of
// its variants that is on sale, on the caller's transaction.
func planPrices(ctx context.Context, q *gen.Queries, plan gen.ShopSubscriptionPlanRow) (map[uuid.UUID]bool, map[uuid.UUID]int64, error) {
	list, err := q.ListShopSubscriptionPlanItems(ctx, plan.ID)
	if err != nil {
		return nil, nil, err
	}
	planVariants := make(map[uuid.UUID]bool, len(list))
	ids := make([]uuid.UUID, 0, len(list))
	for _, it := range list {
		planVariants[it.VariantID] = true
		ids = append(ids, it.VariantID)
	}
	current := map[uuid.UUID]int64{}
	if len(ids) == 0 {
		return planVariants, current, nil
	}
	rows, err := q.ReadShopVariantsForCheckout(ctx, plan.OrgID, ids)
	if err != nil {
		return nil, nil, err
	}
	for _, v := range rows {
		if v.ProductStatus == "active" {
			current[v.ID] = v.PriceMinor
		}
	}
	return planVariants, current, nil
}

// checkCurrency refuses a change when the subscription's currency, the plan's
// and the shop's no longer agree (spec 73 §3.6); prices of the plan's goods
// are in the shop's currency.
func checkCurrency(ctx context.Context, q *gen.Queries, sub gen.ShopSubscriptionRow, plan gen.ShopSubscriptionPlanRow) error {
	settings, err := q.GetShopSettings(ctx, sub.OrgID)
	if isNoRows(err) {
		return ErrCurrencyChanged
	}
	if err != nil {
		return err
	}
	if !CurrenciesAgree(sub.Currency, plan.Currency, settings.Currency) {
		return ErrCurrencyChanged
	}
	return nil
}

// CurrenciesAgree tells whether the subscription, the plan and the shop use
// one currency.
func CurrenciesAgree(subscription, plan, shopCurrency string) bool {
	return subscription != "" && subscription == plan && plan == shopCurrency
}
