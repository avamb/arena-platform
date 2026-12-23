//go:build integration

package salesnotify

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestPGStore_SaleSource_LiveDB: SaleByOrder reads orders.attribution and the
// sales link of its own organization, and MetaNames the stored names. Its rows
// belong to a throwaway organization. Needs DATABASE_URL.
func TestPGStore_SaleSource_LiveDB(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	n := time.Now().UnixNano()
	nonce := fmt.Sprintf("%d", n)
	id := func(sql string, args ...any) string {
		var out string
		if err := pool.QueryRow(ctx, sql+" RETURNING id::text", args...).Scan(&out); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return out
	}
	org := id(`INSERT INTO organizations (name, slug) VALUES ($1, $2)`, "Src Org "+nonce, "src-org-"+nonce)
	venue := id(`INSERT INTO venues (org_id, name, timezone) VALUES ($1, 'Hall', 'Europe/Prague')`, org)
	event := id(`INSERT INTO events (org_id, name, content_locale) VALUES ($1, 'Show', 'en')`, org)
	session := id(`INSERT INTO sessions (event_id, venue_id, start_at, end_at, capacity_total, currency)
		VALUES ($1, $2, now() + interval '1 day', now() + interval '2 days', 10, 'EUR')`, event, venue)
	channel := id(`INSERT INTO sales_channels (org_id, name) VALUES ($1, 'Web')`, org)
	reservation := id(`INSERT INTO reservations (org_id, channel_id, session_id, quantity, expires_at)
		VALUES ($1, $2, $3, 1, now() + interval '1 hour')`, org, channel, session)
	checkout := id(`INSERT INTO checkout_sessions (org_id, channel_id, reservation_id) VALUES ($1, $2, $3)`, org, channel, reservation)
	order := id(`INSERT INTO orders (org_id, channel_id, event_id, session_id, checkout_session_id, reservation_id, source, status, currency, attribution)
		VALUES ($1, $2, $3, $4, $5, $6, 'public_feed', 'paid', 'EUR',
		        '{"utm_source":"facebook","utm_medium":"fbclid","landed_at":"2026-03-01T10:00:00Z","first":{"utm_source":"ig","utm_campaign":"999","landed_at":"2026-02-01T10:00:00Z"}}')`,
		org, channel, event, session, checkout, reservation)
	defer func() {
		for _, q := range []string{
			`DELETE FROM orders WHERE org_id = $1`,
			`DELETE FROM sales_links WHERE org_id = $1`,
			`DELETE FROM meta_campaign_names WHERE org_id = $1`,
			`DELETE FROM checkout_sessions WHERE org_id = $1`,
			`DELETE FROM reservations WHERE org_id = $1`,
			`DELETE FROM sales_channels WHERE org_id = $1`,
			`DELETE FROM sessions WHERE event_id IN (SELECT id FROM events WHERE org_id = $1)`,
			`DELETE FROM events WHERE org_id = $1`,
			`DELETE FROM venues WHERE org_id = $1`,
			`DELETE FROM organizations WHERE id = $1`,
		} {
			if _, err := pool.Exec(ctx, q, org); err != nil {
				t.Logf("cleanup: %v", err)
			}
		}
	}()

	st := NewPGStore(pool)
	sale, err := st.SaleByOrder(ctx, order)
	if err != nil {
		t.Fatal(err)
	}
	if got := sourceText(sale); got != "Instagram ad · campaign 999" {
		t.Fatalf("attribution source = %q (%+v)", got, sale.Attribution)
	}

	if _, err := pool.Exec(ctx, `INSERT INTO meta_campaign_names (org_id, meta_id, name) VALUES ($1, '999', 'Spring')`, org); err != nil {
		t.Fatal(err)
	}
	names, err := st.MetaNames(ctx, org, []string{"999", "1000"})
	if err != nil || len(names) != 1 || names["999"] != "Spring" {
		t.Fatalf("MetaNames = %v, %v", names, err)
	}
	if other, err := st.MetaNames(ctx, uuid.NewString(), []string{"999"}); err != nil || len(other) != 0 {
		t.Fatalf("another organization's names = %v, %v", other, err)
	}

	code := []byte("aaaaaaa")
	for i, v := 0, n; i < len(code); i, v = i+1, v/24 {
		code[i] = "abcdefghjkmnpqrstuvwxyz2"[v%24]
	}
	link := id(`INSERT INTO sales_links (org_id, code, target_kind, label) VALUES ($1, $2, 'org_page', 'Flyer')`, org, string(code))
	if _, err := pool.Exec(ctx, `UPDATE orders SET sales_link_id = $2 WHERE id = $1`, order, link); err != nil {
		t.Fatal(err)
	}
	if sale, err = st.SaleByOrder(ctx, order); err != nil || sourceText(sale) != "sales link «Flyer»" {
		t.Fatalf("sales link source = %q, %v", sourceText(sale), err)
	}
}
