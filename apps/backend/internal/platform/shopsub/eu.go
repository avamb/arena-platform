// Package shopsub is the subscription to the goods of an organizer's shop
// (spec 08_architecture/73_shop_subscription_execution_ru.md): plans,
// subscriptions with versioned box and address, monthly cycles, skips and the
// append-only journal. Every payment attempt of a cycle is an ordinary shop
// order of origin subscription (shop.PlaceSubscriptionOrderTx).
//
// Money rules (red zone): every write goes through the caller's transaction,
// in the lock order of spec 73 §5.1 (payment_intents, then
// shop_subscriptions, cycles, charges, cards, shop_orders, shop_variants);
// non-critical writes sit behind a SAVEPOINT; never a pool-bound query inside
// an open transaction.
package shopsub

import "strings"

// EUCountries are the member states of the European Union. A plan never ships
// there and an address there is refused (spec 73 §3.6, §10.3). The list must
// equal the shop_subscription_plans_no_eu CHECK of migration 0246; a unit test
// compares them.
var EUCountries = []string{
	"AT", "BE", "BG", "HR", "CY", "CZ", "DK", "EE", "FI", "FR", "DE", "GR", "HU", "IE", "IT",
	"LV", "LT", "LU", "MT", "NL", "PL", "PT", "RO", "SK", "SI", "ES", "SE",
}

var euSet = func() map[string]bool {
	m := make(map[string]bool, len(EUCountries))
	for _, c := range EUCountries {
		m[c] = true
	}
	return m
}()

// IsEU tells whether a two-letter country code (any case) is an EU member.
func IsEU(country string) bool {
	return euSet[strings.ToUpper(strings.TrimSpace(country))]
}

// NormalizeCountry trims and upper-cases a country code; ok is false unless
// the result is exactly two letters A-Z.
func NormalizeCountry(raw string) (string, bool) {
	c := strings.ToUpper(strings.TrimSpace(raw))
	if len(c) != 2 || c[0] < 'A' || c[0] > 'Z' || c[1] < 'A' || c[1] > 'Z' {
		return c, false
	}
	return c, true
}
