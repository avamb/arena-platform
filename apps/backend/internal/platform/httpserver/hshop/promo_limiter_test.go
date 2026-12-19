package hshop

import (
	"testing"
	"time"
)

func TestFailLimiter_BlocksAfterLimitUntilWindowEnds(t *testing.T) {
	l := newFailLimiter(3, 15*time.Minute)
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		if blocked, _ := l.blocked("shop|1.2.3.4", now); blocked {
			t.Fatalf("blocked after %d failures; want blocked only after 3", i)
		}
		l.fail("shop|1.2.3.4", now)
	}
	blocked, retry := l.blocked("shop|1.2.3.4", now.Add(time.Minute))
	if !blocked || retry != 14*60 {
		t.Fatalf("after 3 failures blocked=%v retry=%d; want blocked for 840 s", blocked, retry)
	}
	if blocked, _ := l.blocked("shop|5.6.7.8", now); blocked {
		t.Fatal("another address is blocked")
	}
	if blocked, _ := l.blocked("shop|1.2.3.4", now.Add(15*time.Minute)); blocked {
		t.Fatal("still blocked after the window ended")
	}
}

func TestCountsAsWrongPromo(t *testing.T) {
	for code, want := range map[string]bool{
		"promo.not_applicable":       true,
		"promo.used":                 true,
		"promo.below_minimum":        false,
		"promo.not_better_than_sale": false,
		"shop.invalid_items":         false,
	} {
		if got := countsAsWrongPromo(code); got != want {
			t.Errorf("%s: counts = %v; want %v", code, got, want)
		}
	}
}
