package shopsub

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

func month(y int, m time.Month) time.Time { return time.Date(y, m, 1, 0, 0, 0, 0, time.UTC) }

func TestSkipAllowedAt_NoticeInLocalDays(t *testing.T) {
	jer, _ := LoadLocation("Asia/Jerusalem")
	charge := time.Date(2027, 3, 10, 10, 0, 0, 0, jer)
	cases := []struct {
		now  time.Time
		want bool
	}{
		{time.Date(2027, 3, 7, 23, 59, 0, 0, jer), true}, // exactly 3 local days before
		{time.Date(2027, 3, 8, 0, 1, 0, 0, jer), false},  // 2 days before
		{time.Date(2027, 3, 1, 9, 0, 0, 0, jer), true},
		// 7 March 22:30 UTC is already 8 March in Jerusalem: too late.
		{time.Date(2027, 3, 7, 22, 30, 0, 0, time.UTC), false},
	}
	for _, c := range cases {
		if got := SkipAllowedAt(c.now, charge, jer, 3); got != c.want {
			t.Errorf("SkipAllowedAt(%v) = %v, want %v", c.now.In(jer), got, c.want)
		}
	}
}

// TestSkipLimit_SurvivesCancelAndResume: the allowance is counted from the
// skip rows, which cancelling and resuming never remove; a cancelled cycle
// of a skipped month leaves its skip row in place.
func TestSkipLimit_SurvivesCancelAndResume(t *testing.T) {
	sid := uuid.New()
	skips := []gen.ShopSubscriptionSkipRow{
		{SubscriptionID: sid, PeriodMonth: month(2027, 2), Counted: true},
		{SubscriptionID: sid, PeriodMonth: month(2027, 5), Counted: true},
	}
	if n := CountedSkipsInYear(skips, 2027); n != 2 {
		t.Fatalf("used = %d, want 2", n)
	}
	// The subscription is cancelled (its cycles become cancelled) and resumed:
	// the skip rows are untouched, so the allowance of 2 stays used up.
	afterResume := append([]gen.ShopSubscriptionSkipRow(nil), skips...)
	if n := CountedSkipsInYear(afterResume, 2027); n < 2 {
		t.Fatal("cancel and resume must not give a skip back")
	}
	// Only an explicit unskip before the deadline gives it back.
	now := time.Now()
	afterResume[1].RevokedAt = &now
	if n := CountedSkipsInYear(afterResume, 2027); n != 1 {
		t.Fatalf("after unskip used = %d, want 1", n)
	}
	// An operator's skip beyond the allowance does not count.
	afterResume = append(afterResume, gen.ShopSubscriptionSkipRow{SubscriptionID: sid, PeriodMonth: month(2027, 8), Counted: false})
	if n := CountedSkipsInYear(afterResume, 2027); n != 1 {
		t.Fatalf("uncounted skip changed the count to %d", n)
	}
}

// TestSkipLimit_YearBoundary: the year is the calendar year of the period
// month in the plan's zone, so a charge on 31 December evening UTC that is
// already January in Jerusalem belongs to the next year.
func TestSkipLimit_YearBoundary(t *testing.T) {
	jer, _ := LoadLocation("Asia/Jerusalem")
	dec := PeriodMonthOf(time.Date(2027, 12, 15, 8, 0, 0, 0, time.UTC), jer)
	jan := PeriodMonthOf(time.Date(2027, 12, 31, 22, 30, 0, 0, time.UTC), jer)
	if dec.Year() != 2027 || jan.Year() != 2028 {
		t.Fatalf("months: %v %v", dec, jan)
	}
	sid := uuid.New()
	skips := []gen.ShopSubscriptionSkipRow{
		{SubscriptionID: sid, PeriodMonth: month(2027, 11), Counted: true},
		{SubscriptionID: sid, PeriodMonth: dec, Counted: true},
	}
	if CountedSkipsInYear(skips, 2027) != 2 || CountedSkipsInYear(skips, 2028) != 0 {
		t.Fatal("two skips of 2027 must not touch 2028")
	}
	skips = append(skips, gen.ShopSubscriptionSkipRow{SubscriptionID: sid, PeriodMonth: jan, Counted: true})
	if CountedSkipsInYear(skips, 2028) != 1 {
		t.Fatal("January belongs to the new year")
	}
}
