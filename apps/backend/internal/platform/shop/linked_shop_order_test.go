//go:build stage2_2

package shop

import (
	"strings"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// TestLinkedShopHoldQueryContract covers the query-level part of spec 71 §6.3:
// ticket-cart holds survive both pending payment and manual review without an
// expires_at gate. The integration tests cover the resulting rows and sweeps.
func TestLinkedShopHoldQueryContract(t *testing.T) {
	sql := strings.ToLower(gen.ShopHeldSQL)
	for _, fragment := range []string{"ticket_cart", "pending_payment", "manual_review"} {
		if !strings.Contains(sql, fragment) {
			t.Errorf("ShopHeldSQL is missing %q", fragment)
		}
	}
}
