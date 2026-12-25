package eventbot

import (
	"fmt"
	"strings"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/metaconnect"
)

// FormatMoney renders a minor-unit amount as "1 234,50 EUR" (ru, uk) or
// "1,234.50 EUR" (en) or "1.234,50 EUR" (es). Integer arithmetic only: the
// amount is money.
func FormatMoney(minor int64, currency, locale string) string {
	return formatMinor(minor, 2, currency, locale)
}

// FormatCurrencyMoney is FormatMoney with the decimals of the currency, as the
// web does: the minor unit of a yen or a won is the whole unit.
func FormatCurrencyMoney(minor int64, currency, locale string) string {
	return formatMinor(minor, metaconnect.CurrencyExponent(currency), currency, locale)
}

// formatMinor takes exp 0 or 2.
func formatMinor(minor int64, exp int, currency, locale string) string {
	neg := minor < 0
	if neg {
		minor = -minor
	}
	whole, cents := minor, int64(0)
	if exp == 2 {
		whole, cents = minor/100, minor%100
	}
	thousands, decimal := ",", "."
	if NormalizeLocale(locale) == "es" {
		thousands, decimal = ".", ","
	}
	if l := NormalizeLocale(locale); l == "ru" || l == "uk" {
		thousands, decimal = " ", ","
	}
	digits := fmt.Sprintf("%d", whole)
	var b strings.Builder
	for i, r := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteString(thousands)
		}
		b.WriteRune(r)
	}
	out := b.String()
	if cents != 0 {
		out += fmt.Sprintf("%s%02d", decimal, cents)
	}
	if neg {
		out = "-" + out
	}
	return out + " " + strings.ToUpper(strings.TrimSpace(currency))
}

// venueZone is the zone a venue's times are read and written in. ok is false
// when the zone is unknown: a time may then be SHOWN in UTC, with "UTC" beside
// it, and is never written.
func venueZone(tz string) (loc *time.Location, ok bool) {
	tz = strings.TrimSpace(tz)
	if tz == "" {
		return time.UTC, false
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return time.UTC, false
	}
	return loc, true
}

// FormatWhen renders a session start in the venue's zone: "15.10.2026 20:00".
// An unknown or empty zone falls back to UTC and says so.
func FormatWhen(t time.Time, tz string) string {
	loc, ok := venueZone(tz)
	if !ok {
		// allow:timeformat: human-readable date for an organizer's chat message, not a wire timestamp
		return t.UTC().Format("02.01.2006 15:04") + " UTC"
	}
	// allow:timeformat: human-readable date for an organizer's chat message, not a wire timestamp
	return t.In(loc).Format("02.01.2006 15:04")
}
