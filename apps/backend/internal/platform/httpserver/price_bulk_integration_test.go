//go:build integration

// price_bulk_integration_test.go — the bulk price of several sessions: the
// planned steps stay unless windows are sent, a price of 0 changes nothing,
// and a session whose transaction failed lists no applied category.
package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/apikeys"
)

type bulkPriceFixture struct {
	*evStatusFixture
	priceKey string
	eventID  uuid.UUID
	sessions []uuid.UUID
	tiers    []uuid.UUID
}

func newBulkPriceFixture(t *testing.T) *bulkPriceFixture {
	t.Helper()
	b := &bulkPriceFixture{evStatusFixture: newEvStatusFixture(t)}
	user, err := b.q.InsertUser(context.Background(), "bulk-"+uuid.NewString()+"@example.test", "x", "en")
	if err != nil {
		t.Fatal(err)
	}
	if _, b.priceKey, err = apikeys.Issue(context.Background(), apikeys.NewStoreFromQueries(b.q), apikeys.IssueInput{
		OrgID: b.orgID, Name: "bulk", Scopes: []string{"tier.read", "tier.update"}, CreatedBy: user.ID,
	}); err != nil {
		t.Fatal(err)
	}
	var first uuid.UUID
	b.eventID, first = b.event("published")
	second := uuid.New()
	b.exec(`INSERT INTO sessions (id, event_id, venue_id, start_at, end_at, capacity_total, status, currency, currency_source)
	        VALUES ($1, $2, $3, now() + interval '40 days', now() + interval '40 days 2 hours', 5, 'scheduled', 'EUR', 'override')`,
		second, b.eventID, b.venueID)
	b.exec(`INSERT INTO ticket_tiers (session_id, name, pricing_mode, price_amount, currency, capacity, unit_seq, is_open)
	        VALUES ($1, 'Standing', 'fixed', 2500, 'EUR', 5, 1, true)`, second)
	b.sessions = []uuid.UUID{first, second}
	for _, s := range b.sessions {
		var tier uuid.UUID
		if err := b.pool.QueryRow(context.Background(), `SELECT id FROM ticket_tiers WHERE session_id = $1`, s).Scan(&tier); err != nil {
			t.Fatal(err)
		}
		b.tiers = append(b.tiers, tier)
		b.exec(`INSERT INTO ticket_tier_prices (tier_id, valid_from, valid_to, price_amount)
		        VALUES ($1, now() + interval '1 day', now() + interval '2 days', 3000), ($1, now() + interval '2 days', NULL, 3500)`, tier)
	}
	return b
}

type bulkPriceResult struct {
	Applied []string `json:"applied"`
	Error   *string  `json:"error"`
}

// post sends the grid (the JSON of one price row) to every session.
func (b *bulkPriceFixture) post(row string) (int, map[string]any, []bulkPriceResult) {
	b.t.Helper()
	st, body := b.do(b.priceKey, http.MethodPost, b.base(b.eventID)+"/sessions/pricing-bulk",
		fmt.Sprintf(`{"session_ids":[%q,%q],"prices":[%s]}`, b.sessions[0], b.sessions[1], row))
	raw, _ := json.Marshal(body["results"])
	var out []bulkPriceResult
	_ = json.Unmarshal(raw, &out)
	return st, body, out
}

func (b *bulkPriceFixture) want(step string, session int, price int64, windows int) {
	b.t.Helper()
	var gotPrice int64
	var gotWindows int
	if err := b.pool.QueryRow(context.Background(), `SELECT t.price_amount, (SELECT count(*) FROM ticket_tier_prices p WHERE p.tier_id = t.id)
	                              FROM ticket_tiers t WHERE t.id = $1`, b.tiers[session]).Scan(&gotPrice, &gotWindows); err != nil {
		b.t.Fatal(err)
	}
	if gotPrice != price || gotWindows != windows {
		b.t.Errorf("%s: session %d has price %d and %d steps, want %d and %d", step, session, gotPrice, gotWindows, price, windows)
	}
}

func TestPriceScheduleBulk_WindowsKeptClearedReplaced(t *testing.T) {
	b := newBulkPriceFixture(t)
	for _, c := range []struct {
		name, row string
		price     int64
		windows   int
	}{
		{"windows absent", `{"tier_name":"Standing","price_amount":2600}`, 2600, 2},
		{"windows null", `{"tier_name":"Standing","price_amount":2700,"windows":null}`, 2700, 2},
		{"windows replaced", fmt.Sprintf(`{"tier_name":"Standing","price_amount":2700,"windows":[{"valid_from":%q,"valid_to":null,"price_amount":4000}]}`,
			time.Now().Add(72*time.Hour).UTC().Format(time.RFC3339)), 2700, 1},
		{"windows empty", `{"tier_name":"Standing","price_amount":2800,"windows":[]}`, 2800, 0},
	} {
		st, body, res := b.post(c.row)
		if st != http.StatusOK || len(res) != 2 {
			t.Fatalf("%s: %d %v", c.name, st, body)
		}
		for i := range b.sessions {
			if res[i].Error != nil || len(res[i].Applied) != 1 {
				t.Errorf("%s: result %d = %v", c.name, i, body)
			}
			b.want(c.name, i, c.price, c.windows)
		}
	}
}

func TestPriceScheduleBulk_ZeroPriceOfPaidCategoryChangesNothing(t *testing.T) {
	b := newBulkPriceFixture(t)
	// The first session's category is free, so only the second one refuses 0.
	b.exec(`UPDATE ticket_tiers SET pricing_mode = 'free', price_amount = 0 WHERE id = $1`, b.tiers[0])
	b.exec(`INSERT INTO ticket_tiers (session_id, name, pricing_mode, price_amount, currency) VALUES ($1, 'Balcony', 'fixed', 5000, 'EUR')`, b.sessions[0])
	st, body, _ := b.post(`{"tier_name":"Balcony","price_amount":6000},{"tier_name":"Standing","price_amount":0}`)
	if st != http.StatusBadRequest || evCode(body) != "tier.invalid_fixed_price" {
		t.Fatalf("price 0: %d %v", st, body)
	}
	b.want("price 0", 1, 2500, 2)
	var balcony int64
	if err := b.pool.QueryRow(context.Background(), `SELECT price_amount FROM ticket_tiers WHERE session_id = $1 AND name = 'Balcony'`, b.sessions[0]).Scan(&balcony); err != nil || balcony != 5000 {
		t.Errorf("an earlier session was written before the refusal: %d %v", balcony, err)
	}
	// A free category still skips its row.
	b.exec(`UPDATE ticket_tiers SET pricing_mode = 'free', price_amount = 0 WHERE id = $1`, b.tiers[1])
	if st, body, _ = b.post(`{"tier_name":"Standing","price_amount":0}`); st != http.StatusOK {
		t.Errorf("price 0 of a free category: %d %v", st, body)
	}
}

func TestPriceScheduleBulk_FailedSessionListsNothingApplied(t *testing.T) {
	b := newBulkPriceFixture(t)
	fn := "bulk_price_fail_" + b.suffix
	b.exec(`CREATE FUNCTION ` + fn + `() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused at commit'; END $$`)
	t.Cleanup(func() { _, _ = b.pool.Exec(context.Background(), `DROP FUNCTION IF EXISTS `+fn+`() CASCADE`) })
	b.exec(`CREATE CONSTRAINT TRIGGER ` + fn + ` AFTER UPDATE ON ticket_tiers DEFERRABLE INITIALLY DEFERRED
	        FOR EACH ROW WHEN (NEW.id = '` + b.tiers[1].String() + `') EXECUTE FUNCTION ` + fn + `()`)
	st, body, res := b.post(`{"tier_name":"Standing","price_amount":2900}`)
	if st != http.StatusOK || len(res) != 2 {
		t.Fatalf("bulk: %d %v", st, body)
	}
	if res[0].Error != nil || len(res[0].Applied) != 1 {
		t.Errorf("the healthy session: %v", body)
	}
	if res[1].Error == nil || res[1].Applied == nil || len(res[1].Applied) != 0 {
		t.Errorf("the failed session must carry an error and an empty applied: %v", body)
	}
	b.want("failed session", 1, 2500, 2)
}

// A grid over a chain that rises by tickets sold ends the chain with the
// grid's own prices, in every order of the rows and also when only one step
// changed; a step the grid does not name stops rising.
func TestPriceScheduleBulk_SmartChainEndsWithGridPrices(t *testing.T) {
	const first, second, third = 2500, 3000, 3500
	row := func(name string, price int64) string {
		return fmt.Sprintf(`{"tier_name":%q,"price_amount":%d}`, name, price)
	}
	for _, c := range []struct {
		name string
		rows string
		want [3]int64
	}{
		{"both changed", row("Standing", 2600) + "," + row("Step 2", 3100), [3]int64{2600, 3100, 3100}},
		{"both changed, rows reversed", row("Step 2", 3100) + "," + row("Standing", 2600), [3]int64{2600, 3100, 3100}},
		{"only the first changed", row("Standing", 2600) + "," + row("Step 2", second), [3]int64{2600, second, second}},
		{"only the second changed", row("Step 2", 3100) + "," + row("Standing", first), [3]int64{first, 3100, 3100}},
		{"a gap in the chain", row("Step 3", 3600) + "," + row("Standing", 2600), [3]int64{2600, 2600, 3600}},
	} {
		// Several rounds: the defect showed only in some of them.
		for round := range 4 {
			t.Run(fmt.Sprintf("%s/%d", c.name, round), func(t *testing.T) {
				b := newBulkPriceFixture(t)
				s := b.sessions[0]
				b.exec(`DELETE FROM ticket_tier_prices WHERE tier_id = $1`, b.tiers[0])
				chain := []uuid.UUID{b.tiers[0], uuid.New(), uuid.New()}
				names := []string{"Standing", "Step 2", "Step 3"}
				for i, price := range []int64{second, third} {
					b.exec(`INSERT INTO ticket_tiers (id, session_id, name, pricing_mode, price_amount, currency, sort_order, unit_seq, is_open)
					        VALUES ($1, $2, $3, 'fixed', $4, 'EUR', $5, $6, false)`, chain[i+1], s, names[i+1], price, i+1, i+2)
					b.exec(`INSERT INTO ticket_tier_chain (tier_id, next_tier_id) VALUES ($1, $2)`, chain[i], chain[i+1])
				}
				b.exec(`INSERT INTO smart_price_rules (org_id, session_id, tier_id, kind, params, base_price, step_tier_ids)
				        VALUES ($1, $2, $3, 'by_sales', '{}', $4, $5)`, b.orgID, s, chain[0], int64(first), chain[1:])

				st, body, res := b.post(c.rows)
				if st != http.StatusOK || len(res) != 2 || res[0].Error != nil {
					t.Fatalf("bulk: %d %v", st, body)
				}
				ctx := context.Background()
				var got [3]int64
				for i, id := range chain {
					if err := b.pool.QueryRow(ctx, `SELECT price_amount FROM ticket_tiers WHERE id = $1`, id).Scan(&got[i]); err != nil {
						t.Fatal(err)
					}
					var audits, right int
					if err := b.pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE (metadata->>'price_amount_to')::bigint = $2)
					        FROM audit_events WHERE action = 'v1.tier.price.bulk' AND resource_id = $1`, id.String(), got[i]).Scan(&audits, &right); err != nil {
						t.Fatal(err)
					}
					if audits != right {
						t.Errorf("%s: the audit row does not carry the stored price %d", names[i], got[i])
					}
				}
				if got != c.want {
					t.Errorf("prices = %v, want %v", got, c.want)
				}
				var active int
				if err := b.pool.QueryRow(ctx, `SELECT count(*) FROM smart_price_rules WHERE session_id = $1 AND status = 'active'`, s).Scan(&active); err != nil || active != 0 {
					t.Errorf("active smart prices = %d (%v), want 0", active, err)
				}
			})
		}
	}
}
