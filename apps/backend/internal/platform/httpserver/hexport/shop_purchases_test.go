package hexport

import (
	"testing"
	"time"
)

func TestPurchaseDayStart(t *testing.T) {
	for _, tt := range []struct{ zone, day, want string }{
		{"Europe/Madrid", "2026-03-29", "2026-03-28T23:00:00Z"},
		{"Europe/Madrid", "2026-03-30", "2026-03-29T22:00:00Z"},
		{"America/Sao_Paulo", "2018-11-04", "2018-11-04T03:00:00Z"}, // Midnight skipped.
		{"America/Havana", "2020-11-01", "2020-11-01T04:00:00Z"},    // Midnight repeated.
		{"Pacific/Apia", "2011-12-30", "2011-12-30T10:00:00Z"},      // Entire day skipped.
		{"UTC", "2026-03-29", "2026-03-29T00:00:00Z"},
	} {
		t.Run(tt.zone+"/"+tt.day, func(t *testing.T) {
			zone, err := time.LoadLocation(tt.zone)
			if err != nil {
				t.Fatal(err)
			}
			day, err := time.Parse(time.DateOnly, tt.day)
			if err != nil {
				t.Fatal(err)
			}
			if got := purchaseDayStart(day, zone).UTC().Format(time.RFC3339); got != tt.want {
				t.Errorf("day starts at %s, want %s", got, tt.want)
			}
		})
	}
}
