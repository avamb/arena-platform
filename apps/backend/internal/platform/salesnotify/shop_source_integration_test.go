//go:build integration

package salesnotify

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestPGStore_ShopSource_LiveDB: ShopOrder reads shop_orders.attribution and
// the stored Meta names; Cards says which chats hear shop_sale. Needs
// DATABASE_URL of a scratch database.
func TestPGStore_ShopSource_LiveDB(t *testing.T) {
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
	id := func(sql string, args ...any) string {
		var out string
		if err := pool.QueryRow(ctx, sql+" RETURNING id::text", args...).Scan(&out); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return out
	}
	nonce := uuid.NewString()[:8]
	org := id(`INSERT INTO organizations (name, slug) VALUES ($1, $2)`, "Shop src "+nonce, "shop-src-"+nonce)
	order := id(`INSERT INTO shop_orders (org_id, order_token, status, currency, subtotal, total, attribution)
		VALUES ($1, $2, 'paid', 'EUR', 100, 100, '{"utm_source":"ig","campaign_id":"120"}')`,
		org, strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", ""))
	if _, err := pool.Exec(ctx, `INSERT INTO meta_campaign_names (org_id, meta_id, name) VALUES ($1, '120', 'Spring')`, org); err != nil {
		t.Fatal(err)
	}
	st := NewPGStore(pool)
	so, err := st.ShopOrder(ctx, org, order)
	if err != nil {
		t.Fatal(err)
	}
	if got := shopSourceLine(so); got != "📣 Source: Instagram ad · campaign «Spring»" {
		t.Fatalf("source line %q (%+v)", got, so.Attribution)
	}
	// A top-up stores '{}': its line comes from the ticket order it adds to.
	venue := id(`INSERT INTO venues (org_id, name, timezone) VALUES ($1, 'Hall', 'Europe/Prague')`, org)
	event := id(`INSERT INTO events (org_id, name) VALUES ($1, 'Show')`, org)
	session := id(`INSERT INTO sessions (event_id, venue_id, start_at, end_at, capacity_total, currency)
		VALUES ($1, $2, now() + interval '1 day', now() + interval '2 days', 10, 'EUR')`, event, venue)
	channel := id(`INSERT INTO sales_channels (org_id, name) VALUES ($1, 'Web')`, org)
	reservation := id(`INSERT INTO reservations (org_id, channel_id, session_id, quantity, expires_at)
		VALUES ($1, $2, $3, 1, now() + interval '1 hour')`, org, channel, session)
	checkout := id(`INSERT INTO checkout_sessions (org_id, channel_id, reservation_id) VALUES ($1, $2, $3)`, org, channel, reservation)
	tickets := id(`INSERT INTO orders (org_id, channel_id, event_id, session_id, checkout_session_id, reservation_id,
			source, status, currency, attribution)
		VALUES ($1, $2, $3, $4, $5, $6, 'public_feed', 'paid', 'EUR', '{"utm_source":"ig","campaign_id":"120"}')`,
		org, channel, event, session, checkout, reservation)
	topup := id(`INSERT INTO shop_orders (org_id, order_token, status, currency, subtotal, total, origin, delivery_kind,
			ticket_order_id, pickup_session_id)
		VALUES ($1, $2, 'paid', 'EUR', 100, 100, 'ticket_topup', 'pickup', $3, $4)`,
		org, strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", ""), tickets, session)
	so, err = st.ShopOrder(ctx, org, topup)
	if err != nil {
		t.Fatal(err)
	}
	if got := shopSourceLine(so); got != "📣 Source: Instagram ad · campaign «Spring»" {
		t.Fatalf("top-up source line %q (%+v)", got, so.Attribution)
	}
	// A ticket order sold by a sales link: no line rather than a wrong one.
	link := id(`INSERT INTO sales_links (org_id, code, target_kind, event_id, label) VALUES ($1, $2, 'event', $3, 'Poster')`,
		org, "kk"+strings.NewReplacer("0", "2", "1", "3").Replace(nonce[:5]), event)
	if _, err := pool.Exec(ctx, `UPDATE orders SET sales_link_id = $2 WHERE id = $1`, tickets, link); err != nil {
		t.Fatal(err)
	}
	if so, err = st.ShopOrder(ctx, org, topup); err != nil || shopSourceLine(so) != "" {
		t.Fatalf("sales link top-up: %q %v", shopSourceLine(so), err)
	}
	chat := "-" + nonce
	sub := id(`INSERT INTO sales_notification_subscriptions (org_id, name, chat_id, kinds)
		VALUES ($1, 'both', $2, '{shop_sale,shop_delivery}')`, org, chat)
	if err := st.SaveCard(ctx, order, sub, chat, 5); err != nil {
		t.Fatal(err)
	}
	refs, err := st.Cards(ctx, order)
	if err != nil || len(refs) != 1 || !refs[0].HearsSale {
		t.Fatalf("cards %+v %v", refs, err)
	}
}
