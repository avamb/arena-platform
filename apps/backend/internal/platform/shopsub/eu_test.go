package shopsub

import (
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/migrations"
)

// TestEUCountries_MatchMigrationCheck: the Go list and the
// shop_subscription_plans_no_eu CHECK of migration 0246 are the same set.
func TestEUCountries_MatchMigrationCheck(t *testing.T) {
	raw, err := migrations.FS.ReadFile("sql/0246_shop_subscriptions.sql")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`(?s)CONSTRAINT shop_subscription_plans_no_eu CHECK \(NOT \(ship_countries && ARRAY\[(.*?)\]\)\)`)
	m := re.FindStringSubmatch(string(raw))
	if m == nil {
		t.Fatal("shop_subscription_plans_no_eu CHECK not found in migration 0246")
	}
	var fromSQL []string
	for _, q := range regexp.MustCompile(`'([A-Z]{2})'`).FindAllStringSubmatch(m[1], -1) {
		fromSQL = append(fromSQL, q[1])
	}
	goList := append([]string(nil), EUCountries...)
	sort.Strings(fromSQL)
	sort.Strings(goList)
	if strings.Join(fromSQL, ",") != strings.Join(goList, ",") {
		t.Fatalf("EU lists differ\n sql: %v\n  go: %v", fromSQL, goList)
	}
	if len(goList) != 27 {
		t.Fatalf("the EU has 27 members, the list has %d", len(goList))
	}
	seen := map[string]bool{}
	for _, c := range goList {
		if seen[c] {
			t.Fatalf("duplicate %s", c)
		}
		seen[c] = true
	}
}

func TestIsEUAndCountry(t *testing.T) {
	if !IsEU("de") || !IsEU(" CZ ") || IsEU("IL") || IsEU("GB") || IsEU("CH") {
		t.Fatal("IsEU is wrong")
	}
	if c, ok := NormalizeCountry(" il "); !ok || c != "IL" {
		t.Fatalf("NormalizeCountry = %q %v", c, ok)
	}
	for _, bad := range []string{"", "I", "ISR", "1L", "Ü1"} {
		if _, ok := NormalizeCountry(bad); ok {
			t.Errorf("NormalizeCountry(%q) accepted", bad)
		}
	}
}

// TestSubscriptionMigrations_LockTimeoutAndDown: each of 0246-0248 sets a lock
// timeout before its first statement, in Up and in Down, and has a Down.
func TestSubscriptionMigrations_LockTimeoutAndDown(t *testing.T) {
	for _, name := range []string{"sql/0246_shop_subscriptions.sql", "sql/0247_shop_subscription_charges.sql", "sql/0248_shop_orders_subscription.sql"} {
		raw, err := migrations.FS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		s := string(raw)
		up, down := strings.Index(s, "-- +goose Up"), strings.Index(s, "-- +goose Down")
		if up < 0 || down < up {
			t.Fatalf("%s: needs an Up section followed by a Down section", name)
		}
		for part, body := range map[string]string{"Up": s[up:down], "Down": s[down:]} {
			lock := strings.Index(body, "SET LOCAL lock_timeout = '5s';")
			first := -1
			for _, kw := range []string{"CREATE ", "ALTER ", "DROP ", "DO $$"} {
				if i := strings.Index(body, kw); i >= 0 && (first < 0 || i < first) {
					first = i
				}
			}
			if lock < 0 || first < 0 || lock > first {
				t.Errorf("%s %s: SET LOCAL lock_timeout must come before the first statement", name, part)
			}
		}
	}
}

// TestBlockReasons_MatchMigrationCheck: the Go block reasons equal the
// block_reason CHECK of shop_subscription_cycles (migration 0246).
func TestBlockReasons_MatchMigrationCheck(t *testing.T) {
	raw, err := migrations.FS.ReadFile("sql/0246_shop_subscriptions.sql")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?s)block_reason\s+text NULL CHECK \(block_reason IN\s*\((.*?)\)\)`).FindStringSubmatch(string(raw))
	if m == nil {
		t.Fatal("block_reason CHECK not found in migration 0246")
	}
	var fromSQL []string
	for _, q := range regexp.MustCompile(`'([a-z_]+)'`).FindAllStringSubmatch(m[1], -1) {
		fromSQL = append(fromSQL, q[1])
	}
	goList := append([]string(nil), BlockReasons...)
	sort.Strings(fromSQL)
	sort.Strings(goList)
	if strings.Join(fromSQL, ",") != strings.Join(goList, ",") {
		t.Fatalf("block reasons differ\n sql: %v\n  go: %v", fromSQL, goList)
	}
}
