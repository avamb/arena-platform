// shop_subscription_purge_guard_test.go keeps the one hatch of the
// append-only subscription journal (spec 08_architecture/73 §3.10,
// migration 0247) closed.
//
// The journal trigger lets a DELETE through only for the subscription named
// in the transaction-local setting shop_subscription.purge. This test allows
// that setting to be WRITTEN only in internal/platform/shopsub/erasure.go
// (shopsub.PurgeJournalTx) and in _test.go files, and there only in its
// transaction-local form (SET LOCAL, or set_config(..., true)); a session-wide
// SET or set_config(..., false) would leave the hatch open on a pooled
// connection. Migrations may only READ it (current_setting). Comments are
// ignored. To allow a new place on purpose, extend purgeAllowedWriters and
// say why in the commit.
//
// The journal has no TRUNCATE trigger (the test harness pgtest.TruncateAll
// empties every table, as for every other append-only table of the repo), so
// this test also refuses a TRUNCATE naming shop_subscription_events in any
// file but a _test.go.
package staticanalysis

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const purgeToken = "shop_subscription" + ".purge"

// purgeAllowedWriters are the non-test files that may set the hatch.
var purgeAllowedWriters = map[string]bool{
	"internal/platform/shopsub/erasure.go": true,
}

const purgeGuardSelf = "tests/staticanalysis/shop_subscription_purge_guard_test.go"

var (
	purgeLocalSet = regexp.MustCompile(`(?i)(SET\s+LOCAL\s+` + regexp.QuoteMeta(purgeToken) + `\b|set_config\(\s*'` +
		regexp.QuoteMeta(purgeToken) + `'\s*,[^,]*,\s*true\s*\))`)
	journalTruncate = regexp.MustCompile(`(?i)\bTRUNCATE\b.*\bshop_subscription_events\b`)
	purgeRead       = regexp.MustCompile(`current_setting\(\s*'` + regexp.QuoteMeta(purgeToken) + `'`)
)

// purgeViolations returns "file:line" of every line that touches the hatch
// where it may not. files maps a path relative to apps/backend to content.
func purgeViolations(files map[string]string) []string {
	var out []string
	for rel, content := range files {
		if rel == purgeGuardSelf {
			continue
		}
		isSQL := strings.HasSuffix(rel, ".sql")
		isTest := strings.HasSuffix(rel, "_test.go")
		for i, line := range strings.Split(content, "\n") {
			if !isTest && journalTruncate.MatchString(line) {
				out = append(out, rel+":"+strconv.Itoa(i+1))
				continue
			}
			if !strings.Contains(line, purgeToken) {
				continue
			}
			trim := strings.TrimSpace(line)
			if strings.HasPrefix(trim, "//") || strings.HasPrefix(trim, "--") {
				continue
			}
			ok := false
			switch {
			case isSQL:
				ok = strings.HasPrefix(rel, "internal/migrations/sql/") && purgeRead.MatchString(line) && !purgeLocalSet.MatchString(line)
			case purgeAllowedWriters[rel] || isTest:
				ok = purgeLocalSet.MatchString(line)
			}
			if !ok {
				out = append(out, rel+":"+strconv.Itoa(i+1))
			}
		}
	}
	sort.Strings(out)
	return out
}

func TestShopSubscriptionPurgeGuard_ProvedOnFixtures(t *testing.T) {
	q := "'" + purgeToken + "'"
	files := map[string]string{
		"internal/platform/shopsub/erasure.go":                       "x := `SELECT set_config(" + q + ", $1, true)`\n// " + purgeToken + " in a comment\n",
		"internal/platform/shopsub/other.go":                         "x := `SELECT set_config(" + q + ", $1, true)`\n",
		"internal/platform/shop/z.go":                                "tx.Exec(ctx, `SET LOCAL " + purgeToken + " = 'x'`)\n",
		"internal/platform/shopsub/session_test.go":                  "tx.Exec(ctx, `SET " + purgeToken + " = 'x'`)\n",
		"internal/platform/shopsub/local_test.go":                    "tx.Exec(ctx, `SET LOCAL " + purgeToken + " = 'x'`)\n",
		"internal/platform/shopsub/notlocal_test.go":                 "x := `SELECT set_config(" + q + ", $1, false)`\n",
		"internal/migrations/sql/0247_x.sql":                         "-- " + purgeToken + "\n IF current_setting(" + q + ", true) = x THEN\n",
		"internal/migrations/sql/0999_backdoor.sql":                  "SET " + purgeToken + " = 'x';\n",
		"internal/adapters/postgres/queries/purge.sql":               "SELECT current_setting(" + q + ", true);\n",
		"internal/platform/shopsub/wipe.go":                          "tx.Exec(ctx, `TRUNCATE shop_subscription_events`)\n",
		"internal/platform/shopsub/wipe_test.go":                     "tx.Exec(ctx, `TRUNCATE shop_subscription_events`)\n",
		"tests/staticanalysis/shop_subscription_purge_guard_test.go": "SET " + purgeToken + "\n",
	}
	got := purgeViolations(files)
	want := []string{
		"internal/adapters/postgres/queries/purge.sql:1",
		"internal/migrations/sql/0999_backdoor.sql:1",
		"internal/platform/shop/z.go:1",
		"internal/platform/shopsub/notlocal_test.go:1",
		"internal/platform/shopsub/other.go:1",
		"internal/platform/shopsub/session_test.go:1",
		"internal/platform/shopsub/wipe.go:1",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("violations\n got: %v\nwant: %v", got, want)
	}
}

func TestShopSubscriptionPurgeGuard_Repository(t *testing.T) {
	base := filepath.Join(repoRoot(t), "apps", "backend")
	files := map[string]string{}
	sawErasure := false
	for _, top := range []string{"cmd", "internal", "tests"} {
		root := filepath.Join(base, top)
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testdata" || d.Name() == ".gomodcache" || d.Name() == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, ".sql") {
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(base, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if rel == "internal/platform/shopsub/erasure.go" {
				sawErasure = strings.Contains(string(raw), purgeToken)
			}
			if strings.Contains(string(raw), purgeToken) || strings.Contains(string(raw), "shop_subscription_events") {
				files[rel] = string(raw)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}
	if !sawErasure {
		t.Fatal("internal/platform/shopsub/erasure.go no longer sets the hatch; did the walk break or the file move?")
	}
	if vs := purgeViolations(files); len(vs) > 0 {
		t.Errorf("the journal purge setting may be written only by shopsub.PurgeJournalTx and tests, transaction-locally (spec 73 §3.10):\n  %s",
			strings.Join(vs, "\n  "))
	}
}
