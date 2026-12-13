//go:build integration

// guest_list_admits_integration_test.go — a ticket of a category whose
// tickets do not admit (migration 0238: goods handed over by the barcode) is
// not a guest: the guest list file and workbook leave it out (spec
// 08_architecture/71 §11). An add-on that still admits stays on the list.
//
// Run against a fresh migrated database (AGENTS.md CI-Integration recipe).
package httpserver

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestGuestList_LeavesOutTicketsThatDoNotAdmit(t *testing.T) {
	f := newEC07Fixture(t)
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.q.DB().Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%q: %v", sql, err)
		}
	}
	wine := uuid.New()
	exec(`INSERT INTO ticket_tiers (id, session_id, name, pricing_mode, price_amount, currency, capacity, is_addon)
	      VALUES ($1, $2, 'Wine', 'fixed', 1000, 'EUR', 10, true)`, wine, f.sessID)
	exec(`UPDATE tickets SET tier_id = $1 WHERE id = $2`, wine, f.ticket2)
	t.Cleanup(func() {
		c := context.Background()
		_, _ = f.q.DB().Exec(c, `UPDATE tickets SET tier_id = (SELECT tier_id FROM tickets WHERE id = $1) WHERE id = $2`, f.ticket1, f.ticket2)
		_, _ = f.q.DB().Exec(c, `DELETE FROM ticket_tiers WHERE id = $1`, wine)
	})

	manager := f.member(t, "organizer")
	base := "/v1/organizations/" + f.orgID.String() + "/sessions/" + f.sessID.String()
	rows := func() (int, string) {
		t.Helper()
		st, _, body := f.get(t, base+"/guest-list.csv?locale=en", manager, nil)
		if st != http.StatusOK {
			t.Fatalf("guest list: %d %s", st, body)
		}
		lines := ec07Lines(t, body)
		st, hdr, xbody := f.get(t, base+"/guest-list.xlsx?locale=en", manager, nil)
		if st != http.StatusOK {
			t.Fatalf("guest list workbook: %d %s", st, xbody)
		}
		return len(lines) - 1, hdr.Get("X-Row-Count") + "|" + strings.Join(lines[1:], "\n")
	}

	if n, dump := rows(); n != 2 {
		t.Fatalf("an add-on that admits is a guest: %d rows, want 2 (%s)", n, dump)
	}

	exec(`UPDATE ticket_tiers SET admits = false, admits_changed_at = now() WHERE id = $1`, wine)
	n, dump := rows()
	if n != 1 || !strings.HasPrefix(dump, "1|") || strings.Contains(dump, `"Wine"`) {
		t.Fatalf("a ticket that does not admit is not a guest: %d rows (%s), want 1 without Wine", n, dump)
	}
}
