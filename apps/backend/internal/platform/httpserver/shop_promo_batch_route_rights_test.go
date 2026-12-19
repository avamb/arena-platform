package httpserver

// shop_promo_batch_route_rights_test.go - the promo batch writes (and the CSV,
// which holds the codes) stay in the shop.manage group of mount_shop.go and
// only the list is readable with shop.read. A static guard: the live
// 403/201 behaviour is in shop_promo_batches_integration_test.go and
// shop_promo_batch_codes_integration_test.go.

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

func TestShopPromoBatchRoutes_PermissionGroups(t *testing.T) {
	src, err := os.ReadFile("mount_shop.go")
	if err != nil {
		t.Fatal(err)
	}
	authRe := regexp.MustCompile(`s\.applyAuth\(pr, "([a-z_.]+)"`)
	want := map[string]string{
		`pr.Get(base+"/promo-batches",`:                        "shop.read",
		`pr.Post(base+"/promo-batches",`:                       "shop.manage",
		`pr.Post(base+"/promo-batches/{batch_id}/deactivate",`: "shop.manage",
		`pr.Get(base+"/promo-batches/{batch_id}/codes.csv",`:   "shop.manage",
	}
	seen := map[string]bool{}
	perm := ""
	for _, line := range strings.Split(string(src), "\n") {
		if m := authRe.FindStringSubmatch(line); m != nil {
			perm = m[1]
		}
		for route, need := range want {
			if strings.Contains(line, route) {
				seen[route] = true
				if perm != need {
					t.Errorf("%s is mounted under %q; want %q", route, perm, need)
				}
			}
		}
	}
	for route := range want {
		if !seen[route] {
			t.Errorf("%s is not mounted in mount_shop.go", route)
		}
	}
}
