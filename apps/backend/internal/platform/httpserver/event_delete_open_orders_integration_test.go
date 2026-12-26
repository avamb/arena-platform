//go:build integration

// event_delete_open_orders_integration_test.go — an event or a session is not
// deleted while buyers hold places or are paying, and a hold that waits for
// the delete is refused.
package httpserver

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/apikeys"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
)

// evPayment writes a payment of the session whose order ended, so only the
// payment itself can stop a delete. pageLeft is what is left of the payment
// page, nil when its expiry is unknown.
func (f *evStatusFixture) evPayment(sessionID uuid.UUID, state string, age time.Duration, pageLeft *time.Duration) {
	f.t.Helper()
	res, cs := uuid.New(), uuid.New()
	f.exec(`INSERT INTO reservations (id, org_id, channel_id, session_id, quantity, state, expires_at)
	        VALUES ($1, $2, $3, $4, 1, 'expired', now() - interval '1 hour')`, res, f.orgID, f.channel, sessionID)
	f.exec(`INSERT INTO checkout_sessions (id, org_id, channel_id, reservation_id, state) VALUES ($1, $2, $3, $4, 'expired')`,
		cs, f.orgID, f.channel, res)
	var page *time.Time
	if pageLeft != nil {
		at := time.Now().Add(*pageLeft)
		page = &at
	}
	f.exec(`INSERT INTO payment_intents (org_id, checkout_session_id, provider, amount, currency, state, created_at, page_expires_at)
	        VALUES ($1, $2, 'stripe', 2500, 'EUR', $3, $4, $5)`, f.orgID, cs, state, time.Now().Add(-age), page)
	f.t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM payment_intents WHERE checkout_session_id = $1`, cs)
	})
}

func (f *evStatusFixture) evHold(sessionID uuid.UUID, state string, left time.Duration) uuid.UUID {
	f.t.Helper()
	id := uuid.New()
	f.exec(`INSERT INTO reservations (id, org_id, channel_id, session_id, quantity, state, expires_at)
	        VALUES ($1, $2, $3, $4, 1, $5, $6)`, id, f.orgID, f.channel, sessionID, state, time.Now().Add(left))
	return id
}

// evPlaces gives the session's category places, so a real hold can be taken.
func (f *evStatusFixture) evPlaces(sessionID uuid.UUID) hcheckout.GAHoldInput {
	f.t.Helper()
	f.exec(`INSERT INTO session_seats (session_id, seat_key, sector_name, row_name, seat_number, kind, tier_id, status)
	        SELECT $1, 'ga|t1|' || lpad(g::text, 6, '0'), '', '', '', 'ga_unit', (SELECT id FROM ticket_tiers WHERE session_id = $1), 'available'
	        FROM generate_series(1, 5) g`, sessionID)
	f.exec(`INSERT INTO inventory_ledger (session_id, capacity_total) VALUES ($1, 5)`, sessionID)
	f.t.Cleanup(func() {
		c := context.Background()
		_, _ = f.pool.Exec(c, `DELETE FROM reservation_seats WHERE session_seat_id IN (SELECT id FROM session_seats WHERE session_id = $1)`, sessionID)
		_, _ = f.pool.Exec(c, `DELETE FROM session_seats WHERE session_id = $1`, sessionID)
		_, _ = f.pool.Exec(c, `DELETE FROM inventory_ledger WHERE session_id = $1`, sessionID)
	})
	var tier uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT id FROM ticket_tiers WHERE session_id = $1`, sessionID).Scan(&tier); err != nil {
		f.t.Fatal(err)
	}
	return hcheckout.GAHoldInput{
		OrgID: f.orgID, ChannelID: f.channel, SessionID: sessionID,
		Items: []hcheckout.GAHoldItem{{TierID: tier, Quantity: 1}}, ExpiresAt: time.Now().Add(20 * time.Minute),
	}
}

func TestEventDeleteHTTP_PurchasesUnderWay(t *testing.T) {
	f := newEvStatusFixture(t)
	hour, past := time.Hour, -time.Minute
	for _, c := range []struct {
		name  string
		seed  func(ev, sess uuid.UUID)
		count string // the counter the refusal must carry, "" when the delete is allowed
	}{
		{"live hold", func(_, s uuid.UUID) { f.evHold(s, "active", hour) }, "live_holds"},
		{"draft hold", func(_, s uuid.UUID) { f.evHold(s, "draft", hour) }, "live_holds"},
		{"hold past its time", func(_, s uuid.UUID) { f.evHold(s, "active", past) }, ""},
		{"order waiting for payment", func(e, s uuid.UUID) { f.sell(e, s, "pending_payment", false) }, "open_orders"},
		{"order waiting for a decision", func(e, s uuid.UUID) { f.sell(e, s, "manual_review", false) }, "open_orders"},
		{"payment processing", func(_, s uuid.UUID) { f.evPayment(s, "processing", 48*hour, nil) }, "open_payments"},
		{"payment authorized", func(_, s uuid.UUID) { f.evPayment(s, "authorized", 48*hour, nil) }, "open_payments"},
		{"payment in review", func(_, s uuid.UUID) { f.evPayment(s, "manual_review", 48*hour, nil) }, "open_payments"},
		{"open page", func(_, s uuid.UUID) { f.evPayment(s, "requires_action", 48*hour, &hour) }, "open_payments"},
		{"closed page", func(_, s uuid.UUID) { f.evPayment(s, "requires_action", 0, &past) }, ""},
		{"fresh page of unknown expiry", func(_, s uuid.UUID) { f.evPayment(s, "created", hour, nil) }, "open_payments"},
		{"old page of unknown expiry", func(_, s uuid.UUID) { f.evPayment(s, "created", 25*hour, nil) }, ""},
		{"failed payment", func(_, s uuid.UUID) { f.evPayment(s, "failed", 0, nil) }, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			ev, sess := f.event("published")
			c.seed(ev, sess)
			st, body := f.do(f.key, http.MethodGet, f.base(ev)+"/delete-impact", "")
			blocked := ""
			if c.count != "" {
				blocked = "has_open_orders"
				if body[c.count] != float64(1) {
					t.Errorf("%s = %v, want 1", c.count, body[c.count])
				}
			}
			if st != http.StatusOK || body["blocked"] != blocked || body["can_delete"] != (blocked == "") {
				t.Errorf("impact: %d %v, want blocked %q", st, body, blocked)
			}
			st, body = f.do(f.key, http.MethodDelete, f.base(ev), "")
			if blocked == "" {
				if st != http.StatusOK || !f.deleted(ev) {
					t.Errorf("delete must pass: %d %v", st, body)
				}
				return
			}
			if st != http.StatusConflict || evCode(body) != "event.has_open_orders" || evDetail(body, c.count) != 1 || f.deleted(ev) {
				t.Errorf("delete must be refused: %d %v", st, body)
			}
		})
	}
}

// lockSession holds the session row in a transaction of its own; the returned
// function commits it.
func (f *evStatusFixture) lockSession(sessionID uuid.UUID) (release func()) {
	f.t.Helper()
	tx, err := f.pool.Begin(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `SELECT 1 FROM sessions WHERE id = $1 FOR UPDATE`, sessionID); err != nil {
		f.t.Fatal(err)
	}
	return func() { _ = tx.Commit(context.Background()) }
}

// waitLocks waits until n statements of this database wait for a lock, or
// done is closed. It reports whether they do.
func (f *evStatusFixture) waitLocks(n int, done <-chan struct{}) bool {
	f.t.Helper()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		select {
		case <-done:
			return false
		case <-time.After(20 * time.Millisecond):
		}
		var waiting int
		if err := f.pool.QueryRow(context.Background(),
			`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			f.t.Fatal(err)
		}
		if waiting >= n {
			return true
		}
	}
	return false
}

// A delete and a hold meet on the session row: whoever takes it first wins,
// and never both.
func TestEventDeleteHTTP_RacesWithHold(t *testing.T) {
	f := newEvStatusFixture(t)
	for _, first := range []string{"delete", "hold"} {
		t.Run(first+" first", func(t *testing.T) {
			ev, sess := f.event("published")
			in := f.evPlaces(sess)
			release := f.lockSession(sess)
			var (
				holdErr              error
				code                 int
				body                 map[string]any
				holdDone, deleteDone = make(chan struct{}), make(chan struct{})
			)
			hold := func() {
				defer close(holdDone)
				_, holdErr = hcheckout.CreateGAHold(context.Background(), f.pool, f.q, in)
			}
			del := func() {
				defer close(deleteDone)
				code, body = f.do(f.key, http.MethodDelete, f.base(ev), "")
			}
			if first == "delete" {
				go del()
				if !f.waitLocks(1, deleteDone) {
					t.Error("the delete must wait for the session row")
				}
				go hold()
				f.waitLocks(2, holdDone)
			} else {
				go hold()
				f.waitLocks(1, holdDone)
				go del()
				f.waitLocks(2, deleteDone)
			}
			release()
			<-holdDone
			<-deleteDone
			if first == "delete" {
				if code != http.StatusOK || hcheckout.CategoryGateErrorCode(holdErr) != "tier.not_found" {
					t.Errorf("delete = %d %v, hold err = %v; want a deleted event and a refused hold", code, body, holdErr)
				}
			} else if holdErr != nil || code != http.StatusConflict || evCode(body) != "event.has_open_orders" {
				t.Errorf("hold err = %v, delete = %d %v; want a hold and 409", holdErr, code, body)
			}
			if f.deleted(ev) == (holdErr == nil) {
				t.Errorf("deleted = %v while hold err = %v", f.deleted(ev), holdErr)
			}
		})
	}
}

// The same guard for one session; paid orders do not stop it.
func TestSessionDeleteHTTP_PurchasesUnderWay(t *testing.T) {
	f := newEvStatusFixture(t)
	user, err := f.q.InsertUser(context.Background(), "ev-sess-"+uuid.NewString()+"@example.test", "x", "en")
	if err != nil {
		t.Fatal(err)
	}
	_, key, err := apikeys.Issue(context.Background(), apikeys.NewStoreFromQueries(f.q), apikeys.IssueInput{
		OrgID: f.orgID, Name: "ev-sess", Scopes: []string{"session.delete"}, CreatedBy: user.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	del := func(ev, sess uuid.UUID) (int, string) {
		st, body := f.do(key, http.MethodDelete, f.base(ev)+"/sessions/"+sess.String(), "")
		return st, evCode(body)
	}

	ev, sess := f.event("published")
	in := f.evPlaces(sess)
	hold := f.evHold(sess, "active", time.Hour)
	if st, code := del(ev, sess); st != http.StatusConflict || code != "session.has_open_orders" {
		t.Errorf("live hold: %d %s", st, code)
	}
	f.exec(`UPDATE reservations SET state = 'cancelled' WHERE id = $1`, hold)
	f.sell(ev, sess, "pending_payment", false)
	if st, code := del(ev, sess); st != http.StatusConflict || code != "session.has_open_orders" {
		t.Errorf("open order: %d %s", st, code)
	}
	f.exec(`UPDATE orders SET status = 'paid' WHERE session_id = $1`, sess)
	// Its tickets are not issued yet, but the buyer has paid and gets a letter:
	// somebody must be there to answer it.
	if st, code := del(ev, sess); st != http.StatusUnprocessableEntity || code != "organization.contact_missing" {
		t.Errorf("a paid order and no contact of the organizer: %d %s", st, code)
	}
	f.exec(`UPDATE organizations SET contact_email = 'organizer@example.test' WHERE id = $1`, f.orgID)
	if st, code := del(ev, sess); st != http.StatusOK {
		t.Errorf("a paid order must not stop the delete: %d %s", st, code)
	}
	if _, err := hcheckout.CreateGAHold(context.Background(), f.pool, f.q, in); err == nil {
		t.Error("a deleted session took a hold")
	}
}

// A publish and a delete of one event take the sessions and the event in the
// same order, so they wait for each other and neither ends in a deadlock.
func TestEventDeleteHTTP_RacesWithPublish(t *testing.T) {
	f := newEvStatusFixture(t)
	ev, first := f.event("draft")
	second := uuid.New()
	f.exec(`INSERT INTO sessions (id, event_id, venue_id, start_at, end_at, capacity_total, status, currency, currency_source)
	        VALUES ($1, $2, $3, now() + interval '40 days', now() + interval '40 days 2 hours', 5, 'draft', 'EUR', 'override')`,
		second, ev, f.venueID)
	f.exec(`INSERT INTO ticket_tiers (session_id, name, pricing_mode, price_amount, currency) VALUES ($1, 'Standing', 'fixed', 2500, 'EUR')`, second)
	f.exec(`UPDATE sessions SET status = 'draft' WHERE event_id = $1`, ev)
	last := second
	if first.String() > second.String() {
		last = first
	}
	// The delete gets the first session and waits for the last one.
	release := f.lockSession(last)
	var (
		delCode, pubCode int
		delBody, pubBody map[string]any
		delDone, pubDone = make(chan struct{}), make(chan struct{})
	)
	go func() {
		defer close(delDone)
		delCode, delBody = f.do(f.key, http.MethodDelete, f.base(ev), "")
	}()
	if !f.waitLocks(1, delDone) {
		t.Error("the delete must wait for the session row")
	}
	go func() {
		defer close(pubDone)
		pubCode, pubBody = f.do(f.key, http.MethodPost, f.base(ev)+"/status", `{"status":"published"}`)
	}()
	if !f.waitLocks(2, pubDone) {
		t.Error("the publish must wait for the session row")
	}
	release()
	<-delDone
	<-pubDone
	if delCode != http.StatusOK || !f.deleted(ev) {
		t.Errorf("delete = %d %v", delCode, delBody)
	}
	if pubCode != http.StatusNotFound || evCode(pubBody) != "event.not_found" {
		t.Errorf("publish of the deleted event = %d %v, want 404", pubCode, pubBody)
	}
}
