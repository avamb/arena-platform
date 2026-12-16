package shopsub

import (
	"testing"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// specCycleTable is spec 73 §3.4 written out row by row ("" = any reason).
var specCycleTable = []CycleTransition{
	{CycleScheduled, CycleSkipped, ""},
	{CycleSkipped, CycleScheduled, ""},
	{CycleScheduled, CycleCharging, ""}, {CycleDunning, CycleCharging, ""},
	{CycleScheduled, CycleLinkOpen, ""}, {CycleDunning, CycleLinkOpen, ""},
	{CycleScheduled, CycleBlocked, ""}, {CycleDunning, CycleBlocked, ""},
	{CycleCharging, CycleBlocked, BlockMerchantConfig},
	{CycleCharging, CycleBlocked, BlockNoCard},
	{CycleCharging, CycleScheduled, ""},
	{CycleBlocked, CycleScheduled, ""}, {CycleBlocked, CycleDunning, ""},
	{CycleBlocked, CycleSkipped, BlockOutOfStock},
	{CycleBlocked, CycleUnpaid, ""},
	{CycleCharging, CyclePaid, ""}, {CycleLinkOpen, CyclePaid, ""},
	{CycleCharging, CycleDunning, ""},
	{CycleLinkOpen, CycleDunning, ""},
	{CycleCharging, CycleUnpaid, ""}, {CycleLinkOpen, CycleUnpaid, ""}, {CycleDunning, CycleUnpaid, ""},
	{CycleCharging, CycleReview, ""}, {CycleLinkOpen, CycleReview, ""}, {CycleUnpaid, CycleReview, ""}, {CycleDunning, CycleReview, ""},
	{CycleReview, CyclePaid, ""},
	{CycleReview, CycleUnpaid, ""}, {CycleReview, CycleCancelled, ""},
	{CycleScheduled, CycleCancelled, ""}, {CycleDunning, CycleCancelled, ""}, {CycleBlocked, CycleCancelled, ""}, {CycleSkipped, CycleCancelled, ""},
	{CycleCharging, CycleCancelled, ""},
	// S5: a link closed after the subscription was cancelled or paused.
	{CycleLinkOpen, CycleCancelled, ""},
	// S5 review: a resume's "pay now" reopens the month left unpaid.
	{CycleUnpaid, CycleScheduled, ""},
	// S8a: late money credited to a month left scheduled or blocked.
	{CycleScheduled, CyclePaid, ""}, {CycleBlocked, CyclePaid, ""},
}

func TestCycleTransitions_TableIsComplete(t *testing.T) {
	table := CycleTransitions()
	if len(table) != len(specCycleTable) {
		t.Fatalf("table has %d rows, spec has %d", len(table), len(specCycleTable))
	}
	inSpec := func(from, to, reason string) bool {
		if to == CycleBlocked && reason == "" {
			return false // entering blocked always needs a reason
		}
		for _, r := range specCycleTable {
			if r.From == from && r.To == to && (r.OnlyReason == "" || r.OnlyReason == reason) {
				return true
			}
		}
		return false
	}
	reasons := append([]string{""}, BlockReasons...)
	for _, from := range CycleStates {
		for _, to := range CycleStates {
			for _, r := range reasons {
				if got, want := CycleTransitionAllowed(from, to, r), inSpec(from, to, r); got != want {
					t.Errorf("CycleTransitionAllowed(%s, %s, %q) = %v, spec says %v", from, to, r, got, want)
				}
			}
		}
	}
	// Every state is reachable or left by some row.
	seen := map[string]bool{}
	for _, r := range table {
		seen[r.From], seen[r.To] = true, true
	}
	for _, s := range CycleStates {
		if !seen[s] {
			t.Errorf("state %s appears in no transition", s)
		}
	}
}

func TestCycleFinalStatesOnlyLeaveByTheirException(t *testing.T) {
	for _, r := range CycleTransitions() {
		if !CycleFinal(r.From) {
			continue
		}
		if r.From != CycleUnpaid || (r.To != CycleReview && r.To != CycleScheduled) {
			t.Errorf("final state %s must not move to %s", r.From, r.To)
		}
	}
	if !CycleTransitionAllowed(CycleUnpaid, CycleReview, "") {
		t.Error("a late success must still send an unpaid cycle to review")
	}
	if CycleTransitionAllowed(CyclePaid, CycleScheduled, "") {
		t.Error("a full refund must not reopen a paid cycle")
	}
}

func TestCycle_SkipFromBlockedOnlyForMissingGoods(t *testing.T) {
	if !CycleTransitionAllowed(CycleBlocked, CycleSkipped, BlockOutOfStock) {
		t.Fatal("out_of_stock may be skipped")
	}
	for _, r := range BlockReasons {
		if r != BlockOutOfStock && CycleTransitionAllowed(CycleBlocked, CycleSkipped, r) {
			t.Errorf("blocked(%s) must not be skipped", r)
		}
	}
	if !UnpaidAfterBlockKeepsActive(BlockOutOfStock) || UnpaidAfterBlockKeepsActive(BlockNoCard) {
		t.Error("only missing goods keep the subscription active after a long block")
	}
	if !CycleTransitionAllowed(CycleCharging, CycleBlocked, BlockMerchantConfig) ||
		CycleTransitionAllowed(CycleCharging, CycleBlocked, BlockOutOfStock) {
		t.Error("a charging cycle is blocked only for the merchant's configuration")
	}
	if !CycleTransitionAllowed(CycleScheduled, CycleBlocked, BlockOutOfStock) || CycleTransitionAllowed(CycleScheduled, CycleBlocked, "") {
		t.Error("entering blocked needs a valid reason")
	}
	if UnblockTarget(true) != CycleDunning || UnblockTarget(false) != CycleScheduled {
		t.Error("unblock returns where the cycle came from")
	}
}

func TestSchedule(t *testing.T) {
	jer, err := LoadLocation("Asia/Jerusalem")
	if err != nil {
		t.Fatal(err)
	}
	// 31 December 23:30 UTC is already 1 January in Jerusalem.
	t1 := time.Date(2027, 12, 31, 23, 30, 0, 0, time.UTC)
	if pm := PeriodMonthOf(t1, jer); pm != time.Date(2028, 1, 1, 0, 0, 0, 0, time.UTC) {
		t.Fatalf("PeriodMonthOf = %v", pm)
	}
	if d := AnchorDayOf(time.Date(2027, 1, 30, 10, 0, 0, 0, jer), jer); d != 28 {
		t.Fatalf("AnchorDayOf(30th) = %d, want 28", d)
	}
	c := ChargeAtFor(time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC), 15, 10, jer)
	if c.In(jer).Hour() != 10 || c.In(jer).Day() != 15 {
		t.Fatalf("ChargeAtFor = %v", c.In(jer))
	}
	n := NextChargeAt(c, 15, 10, jer)
	if n.In(jer).Month() != time.March || n.In(jer).Day() != 15 {
		t.Fatalf("NextChargeAt after the charge = %v", n.In(jer))
	}
	n = NextChargeAt(c.Add(-time.Hour), 15, 10, jer)
	if !n.Equal(c) {
		t.Fatalf("NextChargeAt before the charge = %v, want %v", n, c)
	}
	if _, err := LoadLocation(""); err == nil {
		t.Fatal("an empty zone must be refused")
	}
}

// TestBlockReasons_EqualShopRefusals: a refused subscription order blocks the
// cycle with its reason as is, so the shop's reasons must be block reasons.
func TestBlockReasons_EqualShopRefusals(t *testing.T) {
	pairs := map[string]string{
		shop.SubscriptionBlockOutOfStock:      BlockOutOfStock,
		shop.SubscriptionBlockModuleClosed:    BlockModuleClosed,
		shop.SubscriptionBlockShopDisabled:    BlockShopDisabled,
		shop.SubscriptionBlockCurrencyChanged: BlockCurrencyChanged,
		shop.SubscriptionBlockInvalidAddress:  BlockInvalidAddress,
	}
	for s, b := range pairs {
		if s != b || !ValidBlockReason(s) {
			t.Errorf("shop reason %q is not the block reason %q", s, b)
		}
	}
}
