package hcheckout

import (
	"testing"
	"time"
)

func TestDateIsOver(t *testing.T) {
	end := time.Date(2026, 12, 26, 22, 0, 0, 0, time.UTC)
	for d, want := range map[time.Duration]bool{-time.Hour: false, -time.Second: false, 0: true, time.Hour: true} {
		if got := dateIsOver(end, end.Add(d)); got != want {
			t.Errorf("%v after the end: over = %v; want %v", d, got, want)
		}
	}
}
