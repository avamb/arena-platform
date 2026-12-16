// shop_subscription_card_token_guard_test.go keeps the saved-card token of
// the shop subscription where spec 08_architecture/73 §3.3 allows it.
//
// A card token charges the buyer without them. It may exist in the clear only
// in the AllPay adapter (which sends it to AllPay) and in the subscription's
// card store (internal/platform/shopsub/card*.go, which seals it). So, outside
// comments:
//
//   - CardToken.Reveal() is called only in internal/adapters/allpay/,
//     internal/domain/payments/ (the type's own package) and shopsub/card*.go;
//   - a token is built from a string (payments.CardToken(...)) only there
//     (and in _test.go fixtures);
//   - the AllPay field name allpay_token appears only in the adapter (and in
//     _test.go files, which use it to prove the journal refuses it);
//   - the sealed column (TokenSealed) is read only by its query wrapper and
//     shopsub/card*.go, so no API answer or log line can carry it.
//
// To allow a new place on purpose, extend cardTokenAllowed and say why in the
// commit.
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

var (
	cardTokenReveal  = regexp.MustCompile(`\.Reveal\(\)`)
	cardTokenBuild   = regexp.MustCompile(`\bpayments\.CardToken\(`)
	cardTokenField   = regexp.MustCompile(`allpay_token`)
	cardTokenSealed  = regexp.MustCompile(`\bTokenSealed\b`)
	shopsubCardFiles = regexp.MustCompile(`^internal/platform/shopsub/card[a-z_]*\.go$`)
)

const cardTokenGuardSelf = "tests/staticanalysis/shop_subscription_card_token_guard_test.go"

// cardTokenAllowed reports whether rel may use the rule's construct.
func cardTokenAllowed(rule, rel string) bool {
	isTest := strings.HasSuffix(rel, "_test.go")
	inAdapter := strings.HasPrefix(rel, "internal/adapters/allpay/")
	inStore := shopsubCardFiles.MatchString(rel)
	switch rule {
	case "reveal":
		return inAdapter || inStore || strings.HasPrefix(rel, "internal/domain/payments/")
	case "build":
		// A test may build a fixture token; it never reaches a log or a row
		// except through the store under test.
		return inAdapter || inStore || isTest || strings.HasPrefix(rel, "internal/domain/payments/")
	case "field":
		return inAdapter || isTest
	case "sealed":
		return inStore || isTest || rel == "internal/adapters/postgres/gen/shop_subscription_payments.sql.go"
	}
	return false
}

// cardTokenViolations returns "file:line rule" for every line that uses a
// guarded construct where it may not. files maps a path relative to
// apps/backend to its content.
func cardTokenViolations(files map[string]string) []string {
	rules := []struct {
		name string
		re   *regexp.Regexp
	}{{"reveal", cardTokenReveal}, {"build", cardTokenBuild}, {"field", cardTokenField}, {"sealed", cardTokenSealed}}
	var out []string
	for rel, content := range files {
		if rel == cardTokenGuardSelf {
			continue
		}
		for i, line := range strings.Split(content, "\n") {
			trim := strings.TrimSpace(line)
			if strings.HasPrefix(trim, "//") {
				continue
			}
			for _, r := range rules {
				if r.re.MatchString(line) && !cardTokenAllowed(r.name, rel) {
					out = append(out, rel+":"+strconv.Itoa(i+1)+" "+r.name)
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

func TestNoAllPayTokenOutsideAllowedFiles_ProvedOnFixtures(t *testing.T) {
	files := map[string]string{
		"internal/adapters/allpay/token.go":                                "params[\"allpay_token\"] = req.Token.Reveal()\n",
		"internal/adapters/allpay/allpaytest/allpaytest.go":                "\"allpay_token\": token,\n",
		"internal/platform/shopsub/card.go":                                "v.box.Seal([]byte(token.Reveal()))\nreturn payments.CardToken(pt)\nc.TokenSealed\n",
		"internal/platform/shopsub/card_job.go":                            "card.Token.Reveal()\n",
		"internal/platform/shopsub/paylink.go":                             "log(card.Token.Reveal())\n",
		"internal/platform/shopsub/settle_first.go":                        "x := c.TokenSealed\n",
		"internal/platform/httpserver/hshop/views.go":                      "out[\"allpay_token\"] = t\n// allpay_token in a comment\n",
		"internal/platform/httpserver/hcheckout/payment_apply.go":          "tok := payments.CardToken(raw)\n",
		"internal/platform/shopsub/items_test.go":                          "map[string]any{\"allpay_token\": \"x\"}\n",
		"internal/domain/payments/token_charge.go":                         "func (t CardToken) Reveal() string { return string(t) }\n",
		"internal/adapters/postgres/gen/shop_subscription_payments.go":     "&c.TokenSealed,\n",
		"internal/adapters/postgres/gen/shop_subscription_payments.sql.go": "&c.TokenSealed,\n",
		"tests/staticanalysis/shop_subscription_card_token_guard_test.go":  ".Reveal()\n",
	}
	got := cardTokenViolations(files)
	want := []string{
		"internal/adapters/postgres/gen/shop_subscription_payments.go:1 sealed",
		"internal/platform/httpserver/hcheckout/payment_apply.go:1 build",
		"internal/platform/httpserver/hshop/views.go:1 field",
		"internal/platform/shopsub/paylink.go:1 reveal",
		"internal/platform/shopsub/settle_first.go:1 sealed",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("violations\n got: %v\nwant: %v", got, want)
	}
}

func TestNoAllPayTokenOutsideAllowedFiles(t *testing.T) {
	base := filepath.Join(repoRoot(t), "apps", "backend")
	files := map[string]string{}
	sawStore := false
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
			if !strings.HasSuffix(path, ".go") {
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
			text := string(raw)
			if rel == "internal/platform/shopsub/card.go" {
				sawStore = cardTokenReveal.MatchString(text)
			}
			if cardTokenReveal.MatchString(text) || cardTokenBuild.MatchString(text) ||
				cardTokenField.MatchString(text) || cardTokenSealed.MatchString(text) {
				files[rel] = text
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}
	if !sawStore {
		t.Fatal("internal/platform/shopsub/card.go no longer seals the token; did the walk break or the store move?")
	}
	if vs := cardTokenViolations(files); len(vs) > 0 {
		t.Fatalf("the saved-card token is used outside the AllPay adapter and the card store (spec 73 §3.3):\n  %s",
			strings.Join(vs, "\n  "))
	}
}
