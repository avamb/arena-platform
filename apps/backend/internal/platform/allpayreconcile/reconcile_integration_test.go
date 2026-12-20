//go:build integration

package allpayreconcile_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/allpayreconcile"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/clock"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opswatchdog"
)

// stubAllPay serves gettransactions from a per-login list, filtered by the
// asked period, and counts every method it is asked for.
type stubAllPay struct {
	mu      sync.Mutex
	rows    map[string][]map[string]any // login → rows
	methods map[string]int
	nextID  int64
	server  *httptest.Server
	// testMode is the test_mode checkkeys answers; refuse makes every answer
	// "Login incorrect".
	testMode int
	refuse   bool
}

const (
	buyerName  = "Dana Private"
	buyerEmail = "dana.private@example.test"
	buyerPhone = "0509876543"
	cardMask   = "458045******4580"
)

func newStub(t *testing.T) *stubAllPay {
	t.Helper()
	// A per-run base keeps the transaction ids of two runs apart: an alert's
	// fingerprint lives in the shared ops_alerts table.
	s := &stubAllPay{rows: map[string][]map[string]any{}, methods: map[string]int{}, nextID: time.Now().UnixMicro()}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Login    string `json:"login"`
			DateFrom string `json:"date_from"`
			DateTo   string `json:"date_to"`
		}
		_ = json.Unmarshal(raw, &body)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.methods[r.URL.Query().Get("show")]++
		w.Header().Set("Content-Type", "application/json")
		if s.refuse {
			_, _ = w.Write([]byte(`{"error_code":5,"error_msg":"Login incorrect"}`))
			return
		}
		if r.URL.Query().Get("show") == "checkkeys" {
			_ = json.NewEncoder(w).Encode(map[string]any{"last_paid_order_id": "-1", "test_mode": s.testMode})
			return
		}
		list := []any{}
		for _, row := range s.rows[body.Login] {
			day := allpay.IsraelDay(time.Unix(row["ts"].(int64), 0)).Format("2006-01-02")
			if day >= body.DateFrom && day <= body.DateTo {
				list = append(list, row)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"date_from": body.DateFrom, "date_to": body.DateTo,
			"total_n": len(list), "page": 1, "next_page": 0, "transactions": list})
	}))
	t.Cleanup(s.server.Close)
	return s
}

// add lists one movement; amount is in minor units, signed.
func (s *stubAllPay) add(login, typ, order string, amount int64, age time.Duration, over map[string]any) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	row := map[string]any{
		"transaction_id": s.nextID, "type": typ, "order_id": order, "ts": time.Now().Add(-age).Unix(),
		"amount": json.Number(allpay.MinorToMajor(amount)), "currency_display": "ILS", "currency_payment": "ILS",
		"currency_course": 1, "method": "card", "inst": 1, "foreign_card": 0, "card_brand": "VISA", "test_mode": 0,
		"client_name": buyerName, "client_email": buyerEmail, "client_phone": buyerPhone, "card_mask": cardMask,
	}
	for k, v := range over {
		row[k] = v
	}
	s.rows[login] = append(s.rows[login], row)
	return strconv.FormatInt(s.nextID, 10)
}

// notifier is the ops chat.
type notifier struct {
	mu   sync.Mutex
	down bool
	sent []string
}

func (n *notifier) Send(ctx context.Context, text string) error { return n.SendConfirmed(ctx, text) }

func (n *notifier) SendConfirmed(_ context.Context, text string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.down {
		return errors.New("telegram is down")
	}
	n.sent = append(n.sent, text)
	return nil
}

// with lists the messages that contain text.
func (n *notifier) with(text string) (out []string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, m := range n.sent {
		if strings.Contains(m, text) {
			out = append(out, m)
		}
	}
	return out
}

// about lists the messages that name a transaction.
func (n *notifier) about(tx string) []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []string
	for _, m := range n.sent {
		if strings.Contains(m, "allpay_transaction_id: "+tx) {
			out = append(out, m)
		}
	}
	return out
}

type fixture struct {
	t     *testing.T
	pool  *pgxpool.Pool
	stub  *stubAllPay
	chat  *notifier
	org   uuid.UUID
	cfg   uuid.UUID
	login string

	venue, event, session, channel uuid.UUID
}

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set — skipping live DB integration test")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func newFixture(t *testing.T, pool *pgxpool.Pool, stub *stubAllPay) *fixture {
	t.Helper()
	f := &fixture{t: t, pool: pool, stub: stub, chat: &notifier{}, org: uuid.New(), cfg: uuid.New(),
		venue: uuid.New(), event: uuid.New(), session: uuid.New(), channel: uuid.New()}
	f.login = "pp" + f.org.String()[:8]
	t.Cleanup(f.cleanup)
	secrets, _ := json.Marshal(map[string]string{allpay.SecretMerchantID: f.login, allpay.SecretKey: "key-" + f.login})
	f.exec(`INSERT INTO organizations (id, name, slug) VALUES ($1::uuid, 'Reconcile ' || $1::text, 'reconcile-' || $1::text)`, f.org)
	f.exec(`INSERT INTO venues (id, org_id, name, timezone) VALUES ($1, $2, 'Reconcile venue', 'Asia/Jerusalem')`, f.venue, f.org)
	f.exec(`INSERT INTO events (id, org_id, name, status, visibility) VALUES ($1, $2, 'Reconcile event', 'draft', 'private')`, f.event, f.org)
	f.exec(`INSERT INTO sessions (id, event_id, venue_id, start_at, end_at, capacity_total, status, admission_mode, currency, currency_source)
		VALUES ($1, $2, $3, now() + interval '20 days', now() + interval '20 days 2 hours', 100, 'scheduled', 'general_admission', 'ILS', 'override')`,
		f.session, f.event, f.venue)
	f.exec(`INSERT INTO sales_channels (id, org_id, name, provider, payment_mode) VALUES ($1, $2, 'Reconcile channel', 'allpay', 'direct_merchant')`,
		f.channel, f.org)
	f.exec(`INSERT INTO payment_provider_configs (id, org_id, provider, mode, secrets, status, is_active)
		VALUES ($1, $2, 'allpay', 'live', $3::jsonb, 'configured', true)`, f.cfg, f.org, string(secrets))
	return f
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatalf("%v\n%s", err, sql)
	}
}

func (f *fixture) cleanup() {
	ctx := context.Background()
	for _, sql := range []string{
		`DELETE FROM ops_alerts WHERE fingerprint LIKE 'allpay\_%:' || $1::uuid::text || ':%'`,
		`DELETE FROM payment_disputes WHERE org_id = $1`,
		`UPDATE tickets SET refund_id = NULL WHERE order_id IN (SELECT id FROM orders WHERE org_id = $1)`,
		`DELETE FROM refunds WHERE org_id = $1`,
		`DELETE FROM tickets WHERE order_id IN (SELECT id FROM orders WHERE org_id = $1)`,
		`DELETE FROM payment_intents WHERE org_id = $1`,
		`DELETE FROM payment_provider_configs WHERE org_id = $1`,
		`DELETE FROM orders WHERE org_id = $1`,
		`DELETE FROM checkout_sessions WHERE org_id = $1`,
		`DELETE FROM reservations WHERE org_id = $1`,
		`DELETE FROM sales_channels WHERE org_id = $1`,
		`DELETE FROM sessions WHERE event_id IN (SELECT id FROM events WHERE org_id = $1)`,
		`DELETE FROM events WHERE org_id = $1`,
		`DELETE FROM venues WHERE org_id = $1`,
		`DELETE FROM organizations WHERE id = $1`,
	} {
		if _, err := f.pool.Exec(ctx, sql, f.org); err != nil {
			f.t.Logf("cleanup: %v (%s)", err, sql)
		}
	}
}

// sale is one order of 100.00 ILS with a ticket and its AllPay payment.
type sale struct {
	ref                string
	order, pay, ticket uuid.UUID
	number             int64
}

func (f *fixture) sale(state string) sale {
	f.t.Helper()
	ctx := f.t.Context()
	res, err := gen.New(f.pool).InsertReservation(ctx, f.org, f.channel, f.session, nil, nil, 1, time.Now().UTC().Add(time.Hour))
	if err != nil {
		f.t.Fatal(err)
	}
	cs := uuid.New()
	s := sale{ref: cs.String(), order: uuid.New(), pay: uuid.New(), ticket: uuid.New()}
	orderStatus, paidAt := "paid", any(time.Now())
	if state != "succeeded" {
		orderStatus, paidAt = "pending_payment", nil
	}
	f.exec(`INSERT INTO checkout_sessions (id, org_id, channel_id, reservation_id, state) VALUES ($1, $2, $3, $4, 'pricing_confirmed')`,
		cs, f.org, f.channel, res.ID)
	if err := f.pool.QueryRow(ctx, `INSERT INTO orders (id, org_id, channel_id, event_id, session_id, checkout_session_id,
			reservation_id, source, status, currency, subtotal, discount, charge, total, paid_at, buyer_name, buyer_email)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'public_feed', $8, 'ILS', 10000, 0, 0, 10000, $9, $10, $11) RETURNING system_id`,
		s.order, f.org, f.channel, f.event, f.session, cs, res.ID, orderStatus, paidAt, buyerName, buyerEmail).Scan(&s.number); err != nil {
		f.t.Fatal(err)
	}
	f.exec(`INSERT INTO tickets (id, checkout_session_id, session_id, status, order_id) VALUES ($1, $2, $3, 'active', $4)`,
		s.ticket, cs, f.session, s.order)
	f.exec(`INSERT INTO payment_intents (id, checkout_session_id, org_id, provider, provider_payment_id, provider_charge_ref, amount, currency, state)
		VALUES ($1, $2, $3, 'allpay', $4, $4, 10000, 'ILS', $5)`, s.pay, cs, f.org, s.ref, state)
	return s
}

// refund inserts an arena refund of a sale as the engine leaves it.
func (f *fixture) refund(s sale, amount int64, state string, providerRefundID any, attempts int, origin string) uuid.UUID {
	f.t.Helper()
	id := uuid.New()
	f.exec(`INSERT INTO refunds (id, payment_intent_id, org_id, order_id, amount, currency, state, provider, provider_refund_id,
			provider_attempts, provider_attempted_at, origin)
		VALUES ($1, $2, $3, $4, $5, 'ILS', $6, 'allpay', $7, $8, now(), $9)`,
		id, s.pay, f.org, s.order, amount, state, providerRefundID, attempts, origin)
	return id
}

// reconciler is the production wiring with the stub and the fake ops chat.
func (f *fixture) reconciler() *allpayreconcile.Reconciler {
	return allpayreconcile.New(allpayreconcile.Options{
		Store: onlyOrgs{allpayreconcile.NewPGStore(f.pool), map[uuid.UUID]bool{f.org: true}},
		Lister: func(c allpayreconcile.Config) allpayreconcile.Lister {
			return allpay.New(allpay.Config{Login: c.Secrets[allpay.SecretMerchantID], APIKey: c.Secrets[allpay.SecretKey],
				BaseURL: f.stub.server.URL})
		},
		Alerts: allpayreconcile.EngineAlerts{Engine: &opswatchdog.AlertEngine{
			Store: opswatchdog.NewPGAlertStore(f.pool), Notifier: f.chat, Clock: clock.New(),
			RenotifyInterval: allpayreconcile.AlertRenotify, Logger: slog.New(slog.DiscardHandler)}},
		Standing: &opswatchdog.AlertEngine{
			Store: opswatchdog.NewPGAlertStore(f.pool), Notifier: f.chat, Clock: clock.New(),
			RenotifyInterval: allpayreconcile.StandingRenotify, Logger: slog.New(slog.DiscardHandler)},
		Logger: slog.New(slog.DiscardHandler),
	})
}

// onlyOrgs keeps a pass away from the configurations other packages' tests
// leave in a shared database.
type onlyOrgs struct {
	*allpayreconcile.PGStore
	orgs map[uuid.UUID]bool
}

func (s onlyOrgs) Configs(ctx context.Context) ([]allpayreconcile.Config, error) {
	all, err := s.PGStore.Configs(ctx)
	var out []allpayreconcile.Config
	for _, c := range all {
		if s.orgs[c.OrgID] {
			out = append(out, c)
		}
	}
	return out, err
}

func (f *fixture) run() allpayreconcile.Report {
	f.t.Helper()
	rep, err := f.reconciler().Run(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	if rep.Failed != 0 {
		var lastErr *string
		_ = f.pool.QueryRow(f.t.Context(), `SELECT last_error FROM provider_transaction_cursors WHERE config_id = $1`, f.cfg).Scan(&lastErr)
		f.t.Fatalf("report %+v, last error %v", rep, lastErr)
	}
	return rep
}

// finding reads the stored row of a transaction; "" when there is none.
func (f *fixture) finding(tx string) (finding, reason string, alerted bool) {
	f.t.Helper()
	_ = f.pool.QueryRow(f.t.Context(), `SELECT finding, COALESCE(finding_reason, ''), alerted_at IS NOT NULL
		FROM provider_transactions WHERE provider_transaction_id = $1 AND config_id = $2`, tx, f.cfg).Scan(&finding, &reason, &alerted)
	return
}

func (f *fixture) want(tx, finding, reason string, messages int) {
	f.t.Helper()
	gotF, gotR, alerted := f.finding(tx)
	if gotF != finding || gotR != reason || alerted != (messages > 0) {
		f.t.Errorf("transaction %s = %q %q alerted=%v; want %q %q alerted=%v", tx, gotF, gotR, alerted, finding, reason, messages > 0)
	}
	if got := f.chat.about(tx); len(got) != messages {
		f.t.Errorf("transaction %s: %d messages, want %d: %q", tx, len(got), messages, got)
	}
}

// books is every row of the tables the job must never touch.
func (f *fixture) books() string {
	f.t.Helper()
	var out string
	if err := f.pool.QueryRow(f.t.Context(), `SELECT concat_ws(E'\n',
		(SELECT string_agg(to_jsonb(x)::text, ';' ORDER BY x.id) FROM refunds x WHERE x.org_id = $1),
		(SELECT string_agg(to_jsonb(x)::text, ';' ORDER BY x.id) FROM orders x WHERE x.org_id = $1),
		(SELECT string_agg(to_jsonb(x)::text, ';' ORDER BY x.id) FROM payment_intents x WHERE x.org_id = $1),
		(SELECT string_agg(to_jsonb(x)::text, ';' ORDER BY x.id) FROM payment_disputes x WHERE x.org_id = $1),
		(SELECT string_agg(to_jsonb(x)::text, ';' ORDER BY x.id) FROM tickets x WHERE x.order_id IN (SELECT id FROM orders WHERE org_id = $1)))`,
		f.org).Scan(&out); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func TestReconcile_WholePass(t *testing.T) {
	pool := testPool(t)
	stub := newStub(t)
	f := newFixture(t, pool, stub)
	foreign := newFixture(t, pool, stub)
	const hour = time.Hour

	own := f.sale("succeeded")
	f.refund(own, 4000, "succeeded", own.ref+"/own", 1, "arena")
	txOwnPay := stub.add(f.login, "payment", own.ref, 10000, 50*hour, nil)
	txOwnRefund := stub.add(f.login, "refund", own.ref, -4000, hour, nil)

	// The selling site said it returned the money itself.
	external := f.sale("succeeded")
	f.exec(`INSERT INTO refunds (org_id, order_id, ticket_id, amount, currency, state, settlement, succeeded_at)
		VALUES ($1, $2, $3, 10000, 'ILS', 'succeeded', 'external', now())`, f.org, external.order, external.ticket)
	txExternal := stub.add(f.login, "refund", external.ref, -10000, hour, nil)

	dash := f.sale("succeeded")
	txDash := stub.add(f.login, "refund", dash.ref, -2500, hour, nil)
	dashSwept := f.sale("succeeded")
	f.refund(dashSwept, 3000, "succeeded", "allpay-dash:"+dashSwept.ref+":0-3000", 0, "provider_dashboard")
	txDashSwept := stub.add(f.login, "refund", dashSwept.ref, -3000, hour, nil)

	// A refund call without an answer, parked or still retried.
	open := f.sale("succeeded")
	openRefund := f.refund(open, 5000, "provider_pending", nil, 1, "arena")
	f.refund(open, 2000, "manual_review", nil, 3, "arena")
	txOpen := stub.add(f.login, "refund", open.ref, -5000, hour, nil)
	txOpenParked := stub.add(f.login, "refund", open.ref, -2000, hour, nil)
	// A refund AllPay's module refused before sending explains nothing.
	refused := f.sale("succeeded")
	refusedID := f.refund(refused, 1000, "manual_review", nil, 1, "arena")
	f.exec(`UPDATE refunds SET provider_status = 'declined', failure_code = $2 WHERE id = $1`, refusedID, allpay.NotSentRefundCodes()[0])
	txRefused := stub.add(f.login, "refund", refused.ref, -1000, hour, nil)

	cbKnown, cbLost := f.sale("succeeded"), f.sale("succeeded")
	f.exec(`INSERT INTO payment_disputes (org_id, provider, provider_dispute_id, channel, payment_intent_id, amount_minor, currency, provider_status)
		VALUES ($1, 'allpay', $2, 'email', $3, 10000, 'ILS', 'chargeback')`, f.org, cbKnown.ref, cbKnown.pay)
	txCbKnown := stub.add(f.login, "chargeback", cbKnown.ref, -10000, hour, nil)
	txCbLost := stub.add(f.login, "chargeback", cbLost.ref, -10000, hour, nil)
	txRevert := stub.add(f.login, "chargeback_revert", cbLost.ref, 10000, 40*time.Minute, nil)

	unpaid, fresh, odd, test := f.sale("created"), f.sale("created"), f.sale("succeeded"), f.sale("succeeded")
	txUnpaid := stub.add(f.login, "payment", unpaid.ref, 10000, 31*time.Minute, nil)
	txFresh := stub.add(f.login, "payment", fresh.ref, 10000, 10*time.Minute, nil)
	txOdd := stub.add(f.login, "payment", odd.ref, 9000, hour, nil)
	txTest := stub.add(f.login, "payment", test.ref, 10000, hour, map[string]any{"test_mode": 1})

	// The same login lists another organization's sale and the organizer's
	// other site.
	theirs := foreign.sale("created")
	txTheirs := stub.add(f.login, "payment", theirs.ref, 10000, hour, nil)
	txSite := stub.add(f.login, "refund", "WC-1042 "+buyerEmail, -700, hour, nil)
	txNoOrder := stub.add(f.login, "payment", "", 700, hour, nil)
	// Rows of the other site that cannot be read do not stop arena's.
	stub.add(f.login, "payment", "WC-1043", 700, hour, map[string]any{"amount": "seven"})
	stub.add(f.login, "payment", theirs.ref, 700, hour, map[string]any{"currency_payment": "shekel"})
	// A field arena neither stores nor compares cannot be read.
	stub.add(f.login, "payment", external.ref, 10000, 60*hour, map[string]any{"order_amount": "ten", "refunded": "x",
		"currency_display": "shekel", "currency_course": "x", "parent_transaction_id": "x"})

	before, theirsBefore := f.books(), foreign.books()
	rep := f.run()
	if rep.Foreign != 3 || rep.Stored != 16 || rep.Unreadable != 2 || rep.Pending != 3 || rep.Found != 9 || rep.Alerted != 9 || rep.Requests != 1 {
		t.Errorf("report %+v", rep)
	}
	check := func(pass string) {
		t.Helper()
		t.Log(pass)
		f.want(txOwnPay, "ok", "payment_matches", 0)
		f.want(txOwnRefund, "ok", "refund_known_in_arena", 0)
		f.want(txExternal, "ok", "refund_known_in_arena", 0)
		f.want(txDash, "unexplained", "refund_made_in_dashboard", 1)
		f.want(txDashSwept, "unexplained", "refund_made_in_dashboard", 1)
		f.want(txRefused, "unexplained", "refund_made_in_dashboard", 1)
		f.want(txOpenParked, "pending", "arena_refund_unsettled", 0)
		f.want(txCbKnown, "chargeback", "dispute_recorded", 1)
		f.want(txCbLost, "chargeback", "no_dispute_in_arena", 1)
		f.want(txRevert, "chargeback", "no_dispute_in_arena", 1)
		f.want(txUnpaid, "unexplained", "not_paid_in_arena", 1)
		f.want(txFresh, "pending", "waiting_for_arena", 0)
		f.want(txOdd, "unexplained", "amount_differs", 1)
		f.want(txTest, "unexplained", "test_payment_on_live_config", 1)
		for _, tx := range []string{txTheirs, txSite, txNoOrder} {
			f.want(tx, "", "", 0)
		}
	}
	check("first pass")
	f.want(txOpen, "pending", "arena_refund_unsettled", 0)

	if f.books() != before || foreign.books() != theirsBefore {
		t.Error("the pass changed arena's books")
	}
	// Nothing of another site or organization is in the table.
	var strangers int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM provider_transactions t JOIN payment_intents pi ON pi.id = t.payment_intent_id
		WHERE t.config_id = $1 AND (t.org_id <> $2 OR pi.org_id <> $2)`, f.cfg, f.org).Scan(&strangers); err != nil || strangers != 0 {
		t.Errorf("%d rows of another organization (%v)", strangers, err)
	}

	// Messages: what arena knows, and no buyer.
	for tx, want := range map[string][]string{
		txDash:      {"Refund made in the AllPay dashboard", "recorded_in_arena: no", "amount: -25.00 ILS", "arena_order: " + strconv.FormatInt(dash.number, 10)},
		txDashSwept: {"recorded_in_arena: yes"},
		txCbKnown:   {"AllPay chargeback", "dispute_in_arena: yes"},
		txCbLost:    {"dispute_in_arena: no, the chargeback webhook did not arrive"},
		txRevert:    {"AllPay chargeback reversed"},
		txUnpaid:    {"Paid at AllPay, not paid in arena", "arena_payment: created, 100.00 ILS", unpaid.ref},
	} {
		msg := strings.Join(f.chat.about(tx), "\n")
		for _, w := range want {
			if !strings.Contains(msg, w) {
				t.Errorf("message about %s lacks %q: %s", tx, w, msg)
			}
		}
	}
	var stored string
	if err := pool.QueryRow(t.Context(), `SELECT string_agg(to_jsonb(t)::text, ' ') FROM provider_transactions t WHERE config_id = $1`, f.cfg).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{buyerName, buyerEmail, buyerPhone, "4580"} {
		if strings.Contains(strings.Join(f.chat.sent, "\n"), private) {
			t.Errorf("a message carries buyer data: %q", private)
		}
		if private != "4580" && strings.Contains(stored, private) || strings.Contains(stored, cardMask) {
			t.Errorf("a stored row carries buyer data: %q", private)
		}
	}

	// A second pass says nothing new.
	if rep := f.run(); rep.Alerted != 0 || rep.Found != 0 {
		t.Errorf("second pass %+v", rep)
	}
	check("second pass")
	if f.books() != before {
		t.Error("the second pass changed arena's books")
	}

	// The open refund settles and is recognised, silently.
	f.exec(`UPDATE refunds SET state = 'succeeded', provider_refund_id = $2, succeeded_at = now() WHERE id = $1`, openRefund, open.ref+"/open")
	f.run()
	check("third pass")
	f.want(txOpen, "ok", "refund_known_in_arena", 0)

	stub.mu.Lock()
	defer stub.mu.Unlock()
	if len(stub.methods) != 2 || stub.methods["gettransactions"] != 3 || stub.methods["checkkeys"] != 3 {
		t.Errorf("AllPay was asked for %v; only gettransactions and one checkkeys a pass are allowed", stub.methods)
	}
}

func TestReconcile_UndeliveredAlertIsSentAgainOnce(t *testing.T) {
	f := newFixture(t, testPool(t), newStub(t))
	s := f.sale("succeeded")
	first := f.stub.add(f.login, "refund", s.ref, -100, time.Hour, nil)
	second := f.stub.add(f.login, "refund", s.ref, -200, time.Hour, nil)
	f.chat.down = true
	if rep := f.run(); rep.AlertFailed != 2 || rep.Alerted != 0 {
		t.Fatalf("with the chat down: %+v", rep)
	}
	for _, tx := range []string{first, second} {
		f.want(tx, "unexplained", "refund_made_in_dashboard", 0)
	}
	f.chat.down = false
	for range 3 {
		f.run()
	}
	for _, tx := range []string{first, second} {
		f.want(tx, "unexplained", "refund_made_in_dashboard", 1)
	}
}

// A row of arena's own payment whose amount cannot be read: the window stays
// open and nothing is stored in its place.
func TestReconcile_UnreadableOwnAmountStopsTheWindow(t *testing.T) {
	f := newFixture(t, testPool(t), newStub(t))
	s := f.sale("succeeded")
	tx := f.stub.add(f.login, "refund", s.ref, -100, time.Hour, map[string]any{"amount": "-1 shekel"})
	rep, err := f.reconciler().Run(t.Context())
	if err != nil || rep.Failed != 1 || rep.Stored != 0 {
		t.Fatalf("report %+v, %v", rep, err)
	}
	f.want(tx, "", "", 0)
	var lastErr string
	var complete bool
	if err := f.pool.QueryRow(t.Context(), `SELECT last_error, completed_at IS NOT NULL FROM provider_transaction_cursors WHERE config_id = $1`,
		f.cfg).Scan(&lastErr, &complete); err != nil || complete || !strings.Contains(lastErr, tx) || strings.Contains(lastErr, "shekel") {
		t.Errorf("complete %v, last error %q, %v", complete, lastErr, err)
	}
}

// A configuration filed as test: its movements are stored with their finding,
// nobody is told, and they are not judged for ever.
func TestReconcile_TestConfigurationIsSilent(t *testing.T) {
	f := newFixture(t, testPool(t), newStub(t))
	f.exec(`UPDATE payment_provider_configs SET mode = 'test' WHERE id = $1`, f.cfg)
	f.stub.testMode = 1
	paid := f.sale("succeeded")
	f.stub.add(f.login, "payment", paid.ref, 10000, time.Hour, map[string]any{"test_mode": 1})
	refund := f.stub.add(f.login, "refund", paid.ref, -100, time.Hour, map[string]any{"test_mode": 1})
	lost := f.stub.add(f.login, "chargeback", paid.ref, -10000, time.Hour, nil)
	f.run()
	f.want(refund, "unexplained", "refund_made_in_dashboard", 0)
	f.want(lost, "chargeback", "no_dispute_in_arena", 0)
	if len(f.chat.sent) != 0 {
		t.Errorf("messages %q", f.chat.sent)
	}
	if ids, err := allpayreconcile.NewPGStore(f.pool).OpenPayments(t.Context(), f.cfg, uuid.Nil, 10); err != nil || len(ids) != 0 {
		t.Errorf("still judged every pass: %v, %v", ids, err)
	}
}

// The live login is in test mode: one message however many passes, and one
// more when it is over.
func TestReconcile_LiveLoginInTestMode(t *testing.T) {
	f := newFixture(t, testPool(t), newStub(t))
	f.stub.testMode = 1
	f.run()
	f.run()
	const title = "Live AllPay configuration is in test mode, sales are blocked"
	if got := f.chat.with(title); len(got) != 1 || !strings.Contains(got[0], f.cfg.String()) || !strings.Contains(got[0], f.org.String()) {
		t.Fatalf("messages %q", f.chat.sent)
	}
	f.exec(`UPDATE ops_alerts SET last_notified_at = now() - interval '25 hours' WHERE fingerprint LIKE '%' || $1::uuid::text`, f.cfg)
	f.run() // a day later it is still so
	if got := f.chat.with(title); len(got) != 2 {
		t.Errorf("after a day: %q", f.chat.sent)
	}
	f.stub.testMode = 0
	f.run()
	f.run()
	if len(f.chat.sent) != 3 || !strings.Contains(f.chat.sent[2], "resolved") {
		t.Errorf("messages %q", f.chat.sent)
	}
}

// Refused credentials: after a day without a complete window one message with
// the reason, and one when the reading works again.
func TestReconcile_StalledConfiguration(t *testing.T) {
	f := newFixture(t, testPool(t), newStub(t))
	pass := func() {
		t.Helper()
		if _, err := f.reconciler().Run(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	f.stub.refuse = true
	pass()
	if len(f.chat.sent) != 0 {
		t.Fatalf("told on the first failure: %q", f.chat.sent)
	}
	f.exec(`UPDATE provider_transaction_cursors SET first_run_at = now() - interval '25 hours' WHERE config_id = $1`, f.cfg)
	pass()
	pass()
	if len(f.chat.sent) != 1 || !strings.Contains(f.chat.sent[0], "not read for more than a day") ||
		!strings.Contains(f.chat.sent[0], "Login incorrect") || !strings.Contains(f.chat.sent[0], f.cfg.String()) {
		t.Fatalf("messages %q", f.chat.sent)
	}
	f.stub.refuse = false
	pass()
	pass()
	if len(f.chat.sent) != 2 || !strings.Contains(f.chat.sent[1], "resolved") {
		t.Errorf("messages %q", f.chat.sent)
	}
	var fresh bool
	if err := f.pool.QueryRow(t.Context(), `SELECT completed_at > now() - interval '1 minute' AND first_run_at < now() - interval '1 day'
		FROM provider_transaction_cursors WHERE config_id = $1`, f.cfg).Scan(&fresh); err != nil || !fresh {
		t.Errorf("completed now, first read a day ago: %v, %v", fresh, err)
	}
}

// An organization's test and live configurations may share one login: both
// list the movement, the operator hears of it once.
func TestReconcile_SharedLoginIsOneMessage(t *testing.T) {
	f := newFixture(t, testPool(t), newStub(t))
	f.exec(`INSERT INTO payment_provider_configs (org_id, provider, mode, secrets, status, is_active)
		SELECT org_id, provider, 'test', secrets, status, true FROM payment_provider_configs WHERE id = $1`, f.cfg)
	tx := f.stub.add(f.login, "refund", f.sale("succeeded").ref, -100, time.Hour, nil)
	f.run()
	f.run()
	f.want(tx, "unexplained", "refund_made_in_dashboard", 1)
}

func TestStore_ConfigsAndCursor(t *testing.T) {
	f := newFixture(t, testPool(t), newStub(t))
	ctx := t.Context()
	store := onlyOrgs{allpayreconcile.NewPGStore(f.pool), map[uuid.UUID]bool{f.org: true}}
	count := func() int {
		list, err := store.Configs(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return len(list)
	}
	if n := count(); n != 1 {
		t.Fatalf("%d configs", n)
	}
	for _, c := range []struct{ off, on string }{
		{"is_active = false", "is_active = true"},
		{"status = 'missing_required_fields'", "status = 'configured'"},
		{"deleted_at = now()", "deleted_at = NULL"},
		{"provider = 'stripe'", "provider = 'allpay'"},
	} {
		f.exec(`UPDATE payment_provider_configs SET `+c.off+` WHERE id = $1`, f.cfg)
		if n := count(); n != 0 {
			t.Errorf("%s: the config is still read", c.off)
		}
		f.exec(`UPDATE payment_provider_configs SET `+c.on+` WHERE id = $1`, f.cfg)
	}
	day := func(d int) time.Time { return time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC) }
	want := allpayreconcile.Cursor{SyncedThrough: day(10), WindowFrom: day(7), WindowTo: day(20), NextPage: 4, WindowRows: 300}
	if err := store.SaveCursor(ctx, f.cfg, want, time.Now(), false, strings.Repeat("e", 480)); err != nil {
		t.Fatal(err)
	}
	list, err := store.Configs(ctx)
	if err != nil || len(list) != 1 || list[0].Cursor != want {
		t.Errorf("cursor %+v, want %+v (%v)", list, want, err)
	}
	if err := store.SaveCursor(ctx, f.cfg, allpayreconcile.Cursor{}, time.Now(), true, ""); err != nil {
		t.Errorf("an empty cursor: %v", err)
	}
}

func TestSchedule_OneChainOnly(t *testing.T) {
	pool := testPool(t)
	ctx := t.Context()
	clear := func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM worker_jobs WHERE job_type = $1`, allpayreconcile.JobType)
	}
	clear()
	t.Cleanup(clear)
	count := func() (n int) {
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM worker_jobs WHERE job_type = $1 AND status = 'pending'`, allpayreconcile.JobType).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	var wg sync.WaitGroup
	for range 8 { // workers that start together
		wg.Go(func() {
			if err := allpayreconcile.ScheduleInitialJob(ctx, pool); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := count(); n != 1 {
		t.Fatalf("%d first passes", n)
	}
	s := allpayreconcile.NewPGScheduler(pool)
	if _, err := pool.Exec(ctx, `UPDATE worker_jobs SET status = 'claimed' WHERE job_type = $1`, allpayreconcile.JobType); err != nil {
		t.Fatal(err)
	}
	if err := allpayreconcile.ScheduleInitialJob(ctx, pool); err != nil || count() != 0 {
		t.Errorf("a restart beside a running pass: %v, %d pending", err, count())
	}
	for range 2 { // the running pass, then the same pass run again
		if err := s.ScheduleNext(ctx, time.Now().Add(time.Hour)); err != nil || count() != 1 {
			t.Errorf("next pass: %v, %d pending", err, count())
		}
	}
}
