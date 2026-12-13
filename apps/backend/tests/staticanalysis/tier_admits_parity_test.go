// tier_admits_parity_test.go keeps the rule of
// 08_architecture/71_shared_cart_tickets_and_shop_ru.md §4.3 true: every path
// that copies a category's add-on mark (ticket_tiers.is_addon, migration
// 0197) also copies whether its tickets admit (ticket_tiers.admits, migration
// 0238). A path that carried only is_addon would silently write
// admits = true back on a re-import or a bot edit, and goods sold as a
// category would admit at the gate again.
//
// The scan finds every production Go file that names the add-on mark and
// requires it to name the admits flag too. The files that read is_addon only
// to apply the sale rule or to count what keeps a session on sale have
// nothing to copy and are listed below with the reason; a new one joins the
// list on purpose.
package staticanalysis

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

var (
	addonMention  = regexp.MustCompile(`is_addon|IsAddon|isAddon`)
	admitsMention = regexp.MustCompile(`admits|Admits`)
)

// addonWithoutAdmits are the files that read the add-on mark without copying
// a category, each with why admits does not belong there.
var addonWithoutAdmits = map[string]string{
	filepath.Join("internal", "adapters", "postgres", "gen", "ticket_tier_addon.sql.go"):   "the add-on queries themselves; the admits queries live in ticket_tier_admits.sql.go",
	filepath.Join("internal", "adapters", "postgres", "gen", "session_sales_state.sql.go"): "counts what keeps a session on sale",
	filepath.Join("internal", "adapters", "postgres", "gen", "public_series.sql.go"):       "counts what keeps a session on sale",
	filepath.Join("internal", "platform", "salesalert", "info.go"):                         "counts what keeps a session on sale",
	filepath.Join("internal", "platform", "legacytickets", "import.go"):                    "picks a main category for imported tickets",
	filepath.Join("internal", "platform", "eventbot", "seat_layout.go"):                    "leaves add-ons out of the seat layout targets",
}

func TestTierAdmitsParity_EveryAddonPathCopiesAdmits(t *testing.T) {
	backend := filepath.Join(repoRoot(t), "apps", "backend")

	var violations []string
	seen := map[string]bool{}
	for _, root := range []string{"internal", "cmd"} {
		_ = filepath.WalkDir(filepath.Join(backend, root), func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, _ := filepath.Rel(backend, path)
			src, rerr := os.ReadFile(path) // #nosec G304 — repo-local test scan
			if rerr != nil {
				t.Fatalf("read %s: %v", path, rerr)
			}
			code := stripBlockAndLineComments(string(src))
			if !addonMention.MatchString(code) {
				return nil
			}
			seen[rel] = true
			if _, ok := addonWithoutAdmits[rel]; ok {
				return nil
			}
			if !admitsMention.MatchString(code) {
				violations = append(violations, rel+" reads or writes the add-on mark but not whether the category admits")
			}
			return nil
		})
	}
	for rel := range addonWithoutAdmits {
		if !seen[rel] {
			violations = append(violations, rel+" is listed but no longer names the add-on mark: remove it")
		}
	}
	sort.Strings(violations)
	for _, v := range violations {
		t.Error(v)
	}
}
