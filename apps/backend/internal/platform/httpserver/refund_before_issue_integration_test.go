//go:build integration

// refund_before_issue_integration_test.go: money that goes back before, or
// while, the tickets of its order are issued never leaves valid tickets, and
// a refund of a payment that did not complete the checkout changes nothing of
// the order.
//
//	DATABASE_URL=... go test -tags integration -count=1 -p 1 \
//	    ./apps/backend/internal/platform/httpserver/ -run 'TestRefundBeforeIssue_|TestRefundOfExtraPayment_'
package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
)

// rbiEnv is one organizer selling through AllPay, on a server that serves the
// refund routes too.
type rbiEnv struct {
	srv     *Server
	pool    *pgxpool.Pool
	stub    *stubAllPayServer
	f       *allpayFixture
	variant uuid.UUID
	token   string
}

type rbiServer struct {
	srv    *Server
	stub   *stubAllPayServer
	secret string
}

func newRBIServer(t *testing.T) rbiServer {
	t.Helper()
	stub := newStubAllPayServer(t)
	srv, secret := productionIntegrationServerCfg(t, func(c *config.Config) {
		c.AllPayAPIBaseURL = stub.baseURL()
		c.PublicTicketsBaseURL = hostedTicketsBaseURL
		c.CORSAllowedOrigins = []string{hostedTicketsBaseURL}
		c.WidgetPaymentWindowSeconds, c.WidgetPaymentGraceSeconds = 1860, 120
		c.PublicFeedTokenRateLimit, c.PublicCheckoutTokenRateLimit, c.PublicAPIIPRateLimit = 1000000, 1000000, 1000000
	})
	srv.allpayAPIBaseURL = stub.baseURL()
	srv.cfg.AppPublicURL = "https://api.arena-integration.test"
	return rbiServer{srv: srv, stub: stub, secret: secret}
}

func (s rbiServer) env(t *testing.T) *rbiEnv {
	t.Helper()
	ctx := context.Background()
	e := &rbiEnv{srv: s.srv, pool: s.srv.pgxPool, stub: s.stub}
	e.f = newAllPayFixture(t, ctx, e.pool, "rbi")
	t.Cleanup(e.f.cleanup)
	s.stub.account(e.f.login, e.f.apiKey)
	e.variant = installCheckoutShopFixture(t, e.pool, e.f.hostedOrgFixture)
	q := gen.New(e.pool)
	u, err := q.InsertUser(ctx, "rbi-"+uuid.NewString()+"@example.test", "x", "en")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.InsertMembership(ctx, u.ID, e.f.orgID, "org_admin"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		moneyChecksCleanup(e.pool, e.f.orgID)()
		for _, sql := range []string{
			`DELETE FROM outbox_events WHERE aggregate_id IN (SELECT id::text FROM tickets WHERE session_id = $1)`,
			`DELETE FROM memberships WHERE org_id = (SELECT ev.org_id FROM sessions s JOIN events ev ON ev.id = s.event_id WHERE s.id = $1)`,
		} {
			if _, err := e.pool.Exec(context.Background(), sql, e.f.sessionID); err != nil {
				t.Logf("cleanup %.50s: %v", sql, err)
			}
		}
	})
	if e.token, _, err = auth.IssueJWT(s.secret, u.ID, nil, nil, "arena-api", "arena-api", time.Hour); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *rbiEnv) n(t *testing.T, sql string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := e.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%.100s: %v", sql, err)
	}
	return n
}

func (e *rbiEnv) str(t *testing.T, sql string, args ...any) string {
	t.Helper()
	var s string
	if err := e.pool.QueryRow(context.Background(), sql, args...).Scan(&s); err != nil {
		t.Fatalf("%.100s: %v", sql, err)
	}
	return s
}

// call sends a request of the organization's owner. Safe in goroutines.
func (e *rbiEnv) call(method, path string, body any) (int, map[string]any) {
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(method, path, strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+e.token)
	req.Header.Set("Idempotency-Key", uuid.NewString())
	rec := httptest.NewRecorder()
	e.srv.router.ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

type rbiSale struct {
	cs, order, pay, reservation uuid.UUID
	paid, tickets               int64 // the whole payment, its ticket part
}

// sale starts a checkout of two tickets (and one product) and pays it. The
// payment webhook converts the hold itself; unconverted puts it back into the
// state in which that step failed and only the queued job is left.
func (e *rbiEnv) sale(t *testing.T, goods, unconverted bool) rbiSale {
	t.Helper()
	ctx := context.Background()
	extra := map[string]any{}
	if goods {
		extra["shop_items"], extra["age_confirmed"] = []any{checkoutShopItem(e.f.sessionID, e.variant, 1)}, true
	}
	start := lateStartCheckout(t, e.srv, e.f, extra)
	s := rbiSale{cs: uuid.MustParse(start.CheckoutSession.ID)}
	if err := e.pool.QueryRow(ctx, `SELECT o.id, p.id, o.reservation_id, p.amount, p.amount - p.shop_amount
		FROM orders o JOIN payment_intents p ON p.checkout_session_id = o.checkout_session_id
		WHERE o.checkout_session_id = $1`, s.cs).Scan(&s.order, &s.pay, &s.reservation, &s.paid, &s.tickets); err != nil {
		t.Fatal(err)
	}
	e.stub.markPaid(t, s.cs.String())
	if code, body := postAllPayWebhook(t, e.srv, e.f.configWebhookPath(), e.f.webhook(t, s.cs.String(), 1, s.paid, e.f.apiKey)); code != http.StatusOK {
		t.Fatalf("payment webhook = %d %s", code, body)
	}
	if st := e.str(t, `SELECT status || '/' || (SELECT state FROM reservations WHERE id = reservation_id) FROM orders WHERE id = $1`, s.order); st != "paid/converted" {
		t.Fatalf("after the payment the order is %s", st)
	}
	if unconverted {
		for _, sql := range []string{
			`UPDATE session_seats SET status = 'held' WHERE reservation_id = $1 AND status = 'sold'`,
			`UPDATE inventory_ledger SET capacity_sold = capacity_sold - 2, capacity_held = capacity_held + 2
			  WHERE session_id = (SELECT session_id FROM reservations WHERE id = $1)`,
			`UPDATE reservations SET state = 'active', converted_at = NULL WHERE id = $1`,
		} {
			if _, err := e.pool.Exec(ctx, sql, s.reservation); err != nil {
				t.Fatal(err)
			}
		}
	}
	return s
}

func (e *rbiEnv) convert(t *testing.T, s rbiSale) {
	t.Helper()
	if err := e.srv.checkoutHandler().ConvertReservationTx(context.Background(), s.reservation); err != nil {
		t.Fatalf("convert job: %v", err)
	}
}

// issue runs the queued issue job, retrying an error as the worker does.
func (e *rbiEnv) issue(s rbiSale) error {
	var err error
	for range 4 {
		if err = issueJobHandler(e.srv)(context.Background(), []byte(fmt.Sprintf(`{"checkout_session_id":%q}`, s.cs))); err == nil {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return err
}

func (e *rbiEnv) mustIssue(t *testing.T, s rbiSale) {
	t.Helper()
	if err := e.issue(s); err != nil {
		t.Fatalf("issue job: %v", err)
	}
}

func (e *rbiEnv) requestRefund(s rbiSale, amount int64) (string, error) {
	code, out := e.call(http.MethodPost, "/v1/refunds", map[string]any{"payment_intent_id": s.pay, "amount": amount, "currency": "ILS", "reason": "rbi"})
	if code != http.StatusCreated {
		return "", fmt.Errorf("refund request = %d %v", code, out)
	}
	return out["refund"].(map[string]any)["id"].(string), nil
}

func (e *rbiEnv) approveRefund(id string) error {
	if code, out := e.call(http.MethodPost, "/v1/refunds/"+id+"/approve", map[string]any{}); code != http.StatusOK {
		return fmt.Errorf("refund approval = %d %v", code, out)
	}
	return nil
}

func (e *rbiEnv) refund(s rbiSale, amount int64) error {
	id, err := e.requestRefund(s, amount)
	if err != nil {
		return err
	}
	return e.approveRefund(id)
}

func (e *rbiEnv) mustRefund(t *testing.T, s rbiSale, amount int64) {
	t.Helper()
	if err := e.refund(s, amount); err != nil {
		t.Fatal(err)
	}
}

func (e *rbiEnv) refundSweep(t *testing.T) {
	t.Helper()
	if _, err := e.srv.refundEngine().Sweep(context.Background(), time.Now().Add(5*time.Minute), &embeddedRecordingNotifier{}); err != nil {
		t.Fatalf("refund sweep: %v", err)
	}
}

// ledgerAgrees: the counters say exactly what the places say.
func (e *rbiEnv) ledgerAgrees(t *testing.T) {
	t.Helper()
	got := e.str(t, `SELECT l.capacity_held || '/' || l.capacity_sold || ' places ' ||
		(SELECT count(*) FROM session_seats WHERE session_id = $1 AND status = 'held') || '/' ||
		(SELECT count(*) FROM session_seats WHERE session_id = $1 AND status = 'sold')
		FROM inventory_ledger l WHERE l.session_id = $1`, e.f.sessionID)
	var lh, ls, h, s int
	if _, err := fmt.Sscanf(got, "%d/%d places %d/%d", &lh, &ls, &h, &s); err != nil || lh != h || ls != s {
		t.Errorf("ledger held/sold %s", got)
	}
}

// voided: nothing was issued for the refunded order and its places are free.
func (e *rbiEnv) voided(t *testing.T, s rbiSale) {
	t.Helper()
	e.ledgerAgrees(t)
	if n := e.n(t, `SELECT count(*) FROM tickets WHERE checkout_session_id = $1`, s.cs); n != 0 {
		t.Errorf("%d tickets were issued after the money went back", n)
	}
	if n := e.n(t, `SELECT count(*) FROM worker_jobs WHERE job_type LIKE 'ticket.%' AND payload::text LIKE '%' || $1 || '%'`, s.cs.String()) +
		e.n(t, `SELECT count(*) FROM delivery_jobs d JOIN tickets t ON t.id = d.ticket_id WHERE t.checkout_session_id = $1`, s.cs); n != 0 {
		t.Errorf("%d letters were queued", n)
	}
	if st := e.str(t, `SELECT status FROM orders WHERE id = $1`, s.order); st != "refunded" {
		t.Errorf("order is %s, want refunded", st)
	}
	if n := e.n(t, `SELECT count(*) FROM audit_events WHERE resource_type = 'checkout_session' AND resource_id = $1 AND action = 'v1.ticket.issuance_voided'`, s.cs.String()); n != 1 {
		t.Errorf("%d audit rows about the voided issuance, want 1", n)
	}
	if n := e.n(t, `SELECT count(*) FROM session_seats WHERE session_id = $1 AND status = 'available'`, e.f.sessionID); n != 5 {
		t.Errorf("%d of 5 places are on sale again", n)
	}
	if st := e.str(t, `SELECT state FROM reservations WHERE id = $1`, s.reservation); st != "cancelled" {
		t.Errorf("reservation is %s", st)
	}
}

// onHold: the tickets were issued and wait for a person.
func (e *rbiEnv) onHold(t *testing.T, s rbiSale) {
	t.Helper()
	e.ledgerAgrees(t)
	if n := e.n(t, `SELECT count(*) FROM tickets WHERE checkout_session_id = $1 AND status = 'active' AND review_hold AND review_hold_reason <> ''`, s.cs); n != 2 {
		t.Errorf("%d active tickets on review hold, want 2", n)
	}
	if n := e.n(t, `SELECT count(*) FROM delivery_jobs d JOIN tickets t ON t.id = d.ticket_id WHERE t.checkout_session_id = $1`, s.cs); n != 2 {
		t.Errorf("%d delivery jobs, want 2", n)
	}
	if st := e.str(t, `SELECT status FROM orders WHERE id = $1`, s.order); st != "partially_refunded" {
		t.Errorf("order is %s, want partially_refunded", st)
	}
}

func TestRefundBeforeIssue_Full(t *testing.T) {
	s := newRBIServer(t)
	for _, tc := range []struct {
		name                   string
		unconverted, convFirst bool
	}{{"converted_by_the_webhook", false, false}, {"convert_job_before_issue", true, true}, {"issue_before_convert_job", true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			e := s.env(t)
			sale := e.sale(t, false, tc.unconverted)
			e.mustRefund(t, sale, sale.paid)
			if tc.convFirst {
				e.convert(t, sale)
			}
			e.mustIssue(t, sale)
			e.mustIssue(t, sale)
			e.convert(t, sale)
			e.voided(t, sale)

			// The freed places are sold to the next buyer; a repeated issue
			// job of the refunded order takes nothing away from them.
			next := e.sale(t, false, false)
			e.mustIssue(t, next)
			e.mustIssue(t, sale)
			e.ledgerAgrees(t)
			if n := e.n(t, `SELECT count(*) FROM tickets WHERE checkout_session_id = $1 AND status = 'active' AND NOT review_hold`, next.cs); n != 2 {
				t.Errorf("the next buyer has %d tickets, want 2", n)
			}
			if n := e.n(t, `SELECT count(*) FROM session_seats WHERE session_id = $1 AND status = 'sold'`, e.f.sessionID); n != 2 {
				t.Errorf("%d places sold, want 2", n)
			}
		})
	}
}

func TestRefundBeforeIssue_Partial(t *testing.T) {
	s := newRBIServer(t)
	for _, unconverted := range []bool{false, true} {
		t.Run(fmt.Sprintf("unconverted=%v", unconverted), func(t *testing.T) {
			e := s.env(t)
			sale := e.sale(t, false, unconverted)
			e.mustRefund(t, sale, 1000)
			if st := e.str(t, `SELECT status FROM orders WHERE id = $1`, sale.order); st != "partially_refunded" {
				t.Errorf("before the issue job the order is %s, want partially_refunded", st)
			}
			e.mustIssue(t, sale)
			e.convert(t, sale)
			e.onHold(t, sale)
		})
	}
}

// The refund is only requested when the tickets are issued: they are valid
// until the provider takes the refund, which then cancels them.
func TestRefundBeforeIssue_RequestedThenApproved(t *testing.T) {
	e := newRBIServer(t).env(t)
	sale := e.sale(t, false, false)
	id, err := e.requestRefund(sale, sale.paid)
	if err != nil {
		t.Fatal(err)
	}
	e.mustIssue(t, sale)
	if n := e.n(t, `SELECT count(*) FROM tickets WHERE checkout_session_id = $1 AND status = 'active' AND NOT review_hold`, sale.cs); n != 2 {
		t.Fatalf("%d tickets issued while the refund is only requested, want 2", n)
	}
	if err := e.approveRefund(id); err != nil {
		t.Fatal(err)
	}
	e.ledgerAgrees(t)
	if got := e.str(t, `SELECT status || ' ' || (SELECT count(*) FROM tickets t WHERE t.checkout_session_id = o.checkout_session_id AND t.status = 'active')
		FROM orders o WHERE id = $1`, sale.order); got != "refunded 0" {
		t.Errorf("order and active tickets = %s, want refunded 0", got)
	}
}

// The process stops between the provider's acceptance and the steps after it;
// the issue job runs before the sweep repairs the refund.
func TestRefundBeforeIssue_SettledByTheSweep(t *testing.T) {
	e := newRBIServer(t).env(t)
	sale := e.sale(t, false, false)
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO refunds (payment_intent_id, org_id, amount, currency, reason, state,
		settlement, provider, provider_refund_id, provider_status, provider_attempts, provider_attempted_at, succeeded_at)
		VALUES ($1, $2, $3, 'ILS', 'rbi', 'succeeded', 'provider', 'allpay', $4, 'succeeded', 1, now(), now())`,
		sale.pay, e.f.orgID, sale.paid, "rbi-"+uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	e.mustIssue(t, sale)
	e.refundSweep(t)
	e.mustIssue(t, sale)
	e.voided(t, sale)
}

// Only the goods of a shared cart are refunded: the tickets are not touched.
// The rest is refunded next: then nothing is issued.
func TestRefundBeforeIssue_CartWithGoods(t *testing.T) {
	s := newRBIServer(t)
	for _, ticketsToo := range []bool{false, true} {
		t.Run(fmt.Sprintf("tickets_too=%v", ticketsToo), func(t *testing.T) {
			e := s.env(t)
			sale := e.sale(t, true, false)
			shopOrder := e.str(t, `SELECT id::text FROM shop_orders WHERE checkout_session_id = $1`, sale.cs)
			if code, out := e.call(http.MethodPost, "/v1/organizations/"+e.f.orgID.String()+"/shop/orders/"+shopOrder+"/refund", map[string]any{}); code != http.StatusOK {
				t.Fatalf("goods refund = %d %v", code, out)
			}
			if n := e.n(t, `SELECT count(*) FROM refunds WHERE payment_intent_id = $1 AND state = 'succeeded' AND shop_order_id IS NOT NULL`, sale.pay); n != 1 {
				t.Fatalf("%d goods refunds done", n)
			}
			if ticketsToo {
				if _, err := e.pool.Exec(context.Background(), `INSERT INTO refunds (payment_intent_id, org_id, order_id, amount, currency, reason, state,
					settlement, provider, provider_refund_id, provider_status, provider_attempts, provider_attempted_at, succeeded_at)
					VALUES ($1, $2, $3, $4, 'ILS', 'rbi', 'succeeded', 'provider', 'allpay', $5, 'succeeded', 1, now(), now())`,
					sale.pay, e.f.orgID, sale.order, sale.tickets, "rbi-"+uuid.NewString()); err != nil {
					t.Fatal(err)
				}
				e.mustIssue(t, sale)
				e.refundSweep(t)
				e.voided(t, sale)
				return
			}
			e.mustIssue(t, sale)
			e.ledgerAgrees(t)
			if got := e.str(t, `SELECT status || ' ' || (SELECT count(*) FROM tickets t WHERE t.checkout_session_id = o.checkout_session_id AND t.status = 'active' AND NOT t.review_hold)
				FROM orders o WHERE id = $1`, sale.order); got != "paid 2" {
				t.Errorf("order and good tickets = %s, want paid 2", got)
			}
		})
	}
}

// An order without money keeps being issued, and only once.
func TestRefundBeforeIssue_FreeOrder(t *testing.T) {
	e := newRBIServer(t).env(t)
	for _, sql := range []string{
		`UPDATE ticket_tiers SET price_amount = 0 WHERE session_id = $1`,
		`UPDATE sales_channels SET fee_percent = 0 WHERE org_id = (SELECT ev.org_id FROM sessions s JOIN events ev ON ev.id = s.event_id WHERE s.id = $1)`,
	} {
		if _, err := e.pool.Exec(context.Background(), sql, e.f.sessionID); err != nil {
			t.Fatal(err)
		}
	}
	start := lateStartCheckout(t, e.srv, e.f, nil)
	sale := rbiSale{cs: uuid.MustParse(start.CheckoutSession.ID)}
	e.mustIssue(t, sale)
	e.mustIssue(t, sale)
	if n := e.n(t, `SELECT count(*) FROM tickets WHERE checkout_session_id = $1 AND status = 'active' AND NOT review_hold`, sale.cs); n != 2 {
		t.Errorf("%d tickets of a free order, want 2", n)
	}
}

// An order cancelled before its tickets gives its places back.
func TestRefundBeforeIssue_CancelledOrder(t *testing.T) {
	e := newRBIServer(t).env(t)
	sale := e.sale(t, false, false)
	if _, err := e.pool.Exec(context.Background(), `UPDATE orders SET status = 'cancelled' WHERE id = $1`, sale.order); err != nil {
		t.Fatal(err)
	}
	e.mustIssue(t, sale)
	e.mustIssue(t, sale)
	e.ledgerAgrees(t)
	if got := e.str(t, `SELECT (SELECT count(*) FROM tickets WHERE checkout_session_id = $1) || ' ' ||
		(SELECT count(*) FROM session_seats WHERE session_id = $2 AND status = 'available')`, sale.cs, e.f.sessionID); got != "0 5" {
		t.Errorf("tickets and free places = %s, want 0 5", got)
	}
}

// Three issue jobs against one refund, whole or a part, in every order.
func TestRefundBeforeIssue_Race(t *testing.T) {
	s := newRBIServer(t)
	var issuedFirst, refundedFirst, bySweep int
	for i := range 30 {
		full, unconverted := i%3 != 2, i%2 == 1
		if !t.Run(fmt.Sprintf("%02d_full=%v_unconverted=%v", i, full, unconverted), func(t *testing.T) {
			e := s.env(t)
			sale := e.sale(t, false, unconverted)
			amount := sale.paid
			if !full {
				amount = 1000
			}
			// Requested beforehand, so the race is with the approval, which calls
			// the provider: an issue job is much shorter than that, and is
			// moved over its whole length and past its end.
			id, err := e.requestRefund(sale, amount)
			if err != nil {
				t.Fatal(err)
			}
			// One start for all the jobs of a round, or the earliest of them
			// would nearly always win against the approval.
			start := time.Duration(rand.IntN(200_000)) * time.Microsecond
			nap := func() { time.Sleep(start + time.Duration(rand.IntN(20_000))*time.Microsecond) }
			errs := make([]error, 5)
			var wg sync.WaitGroup
			for k := range 3 {
				wg.Add(1)
				go func() { defer wg.Done(); nap(); errs[k] = e.issue(sale) }()
			}
			wg.Add(2)
			go func() { defer wg.Done(); errs[3] = e.approveRefund(id) }()
			go func() {
				defer wg.Done()
				nap()
				errs[4] = e.srv.checkoutHandler().ConvertReservationTx(context.Background(), sale.reservation)
			}()
			wg.Wait()
			for _, err := range errs {
				if err != nil {
					t.Error(err)
				}
			}
			if !full {
				e.onHold(t, sale)
				return
			}
			if e.n(t, `SELECT count(*) FROM tickets WHERE checkout_session_id = $1`, sale.cs) == 0 {
				refundedFirst++
			} else {
				issuedFirst++
			}
			// Settled between the tickets and the conversion of their hold: the
			// sweep finishes it (TestRefundBeforeIssue_SettledBeforeTheConversion).
			if e.n(t, `SELECT count(*) FROM refunds WHERE id = $1 AND settled_at IS NULL`, id) == 1 {
				bySweep++
				if !unconverted {
					t.Error("the refund is unsettled although the hold was converted before it")
				}
				e.refundSweep(t)
			}
			e.ledgerAgrees(t)
			e.cancelled(t, sale)
		}) {
			return
		}
	}
	t.Logf("full refunds: %d after the tickets, %d before them, %d finished by the sweep", issuedFirst, refundedFirst, bySweep)
}

// cancelled: the order is refunded, no ticket is valid, every place is on sale.
func (e *rbiEnv) cancelled(t *testing.T, s rbiSale) {
	t.Helper()
	if got := e.str(t, `SELECT status || ' ' || (SELECT count(*) FROM tickets t WHERE t.checkout_session_id = o.checkout_session_id AND t.status = 'active')
		FROM orders o WHERE id = $1`, s.order); got != "refunded 0" {
		t.Errorf("order and active tickets = %s, want refunded 0", got)
	}
	if n := e.n(t, `SELECT count(*) FROM session_seats WHERE session_id = $1 AND status = 'available'`, e.f.sessionID); n != 5 {
		t.Errorf("%d of 5 places on sale", n)
	}
}

// The tickets are issued, their hold is not converted yet, and the whole
// payment goes back: the places are not sold, so they cannot be released. The
// refund stays unsettled, and the sweep cancels the tickets after the
// conversion.
func TestRefundBeforeIssue_SettledBeforeTheConversion(t *testing.T) {
	e := newRBIServer(t).env(t)
	sale := e.sale(t, false, true)
	e.mustIssue(t, sale)
	e.mustRefund(t, sale, sale.paid)
	unsettled := func() int64 {
		return e.n(t, `SELECT count(*) FROM refunds WHERE payment_intent_id = $1 AND state = 'succeeded' AND settled_at IS NULL`, sale.pay)
	}
	if n := unsettled(); n != 1 {
		t.Fatalf("%d unsettled refunds before the conversion, want 1", n)
	}
	// A repair that comes too early does no harm.
	e.refundSweep(t)
	e.ledgerAgrees(t)
	if n := e.n(t, `SELECT count(*) FROM tickets WHERE checkout_session_id = $1 AND status = 'active'`, sale.cs); n != 2 {
		t.Errorf("%d active tickets before the conversion, want both", n)
	}
	e.convert(t, sale)
	e.refundSweep(t)
	e.ledgerAgrees(t)
	e.cancelled(t, sale)
	if n := unsettled(); n != 0 {
		t.Errorf("%d refunds are still unsettled after the sweep", n)
	}
	if n := e.n(t, `SELECT count(*) FROM refunds WHERE payment_intent_id = $1`, sale.pay); n != 1 {
		t.Errorf("%d refunds, want one", n)
	}
}

func rbiStripeRefundEvent(refundID, charge string, amount int64) []byte {
	return []byte(fmt.Sprintf(`{"id":"evt_%s","type":"refund.updated","data":{"object":{"id":%q,"object":"refund","status":"succeeded","amount":%d,"currency":"eur","payment_intent":%q}}}`,
		refundID, refundID, amount, charge))
}

// The organizer refunds in the provider's dashboard before the issue job, in
// one piece, in two, or only a part; every event is delivered twice.
func TestRefundBeforeIssue_ProviderDashboard(t *testing.T) {
	for _, name := range []string{"full", "two_parts", "partial"} {
		t.Run(name, func(t *testing.T) {
			pool := integrationPool(t)
			ctx := t.Context()
			f := newHostedOrgFixture(t, ctx, pool, "rbid")
			defer f.cleanup()
			defer moneyChecksCleanup(pool, f.orgID)()
			stub := newStubStripe(t)
			srv := buildHostedCheckoutServer(t, pool, stub.baseURL())
			csID, total, pid := startHostedCheckout(t, ctx, srv, f)
			ref := "pi_rbi_" + uuid.NewString()[:8]
			stub.sessionPI = ref
			if code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(), stripeSessionCompletedWithAmount(pid, ref, total, "eur"), f.webhookSecret); code != http.StatusOK {
				t.Fatalf("payment = %d %s", code, body)
			}
			parts := map[string][]int64{"full": {total}, "two_parts": {1000, total - 1000}, "partial": {1000}}[name]
			for _, amount := range parts {
				re := "re_rbi_" + uuid.NewString()[:8]
				stub.setRefund(re, "succeeded", int(amount), "eur", ref)
				for range 2 {
					if code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(), rbiStripeRefundEvent(re, ref, amount), f.webhookSecret); code != http.StatusOK {
						t.Fatalf("refund event = %d %s", code, body)
					}
				}
			}
			runIssueJobs(t, ctx, srv, csID)
			e := &rbiEnv{pool: pool, f: &allpayFixture{hostedOrgFixture: f}}
			s := rbiSale{cs: csID}
			if err := pool.QueryRow(ctx, `SELECT id, reservation_id FROM orders WHERE checkout_session_id = $1`, csID).Scan(&s.order, &s.reservation); err != nil {
				t.Fatal(err)
			}
			if name == "partial" {
				e.onHold(t, s)
			} else {
				e.voided(t, s)
			}
		})
	}
}

// A second payment of a paid order is parked for an operator, who returns it
// at the provider: the tickets and the order belong to the first payment.
func TestRefundOfExtraPayment_LeavesTheOrderAlone(t *testing.T) {
	for _, amount := range []int64{5000, 2000} {
		t.Run(fmt.Sprint(amount), func(t *testing.T) {
			ctx := context.Background()
			stub := newStubStripe(t)
			srv, _ := productionIntegrationServerCfg(t, func(c *config.Config) { c.StripeAPIBaseURL = stub.baseURL() })
			pf := &prom0113Fixture{q: gen.New(srv.pgxPool)}
			user, err := pf.q.InsertUser(ctx, "rbix-"+uuid.NewString()+"@example.test", "x", "en")
			if err != nil {
				t.Fatal(err)
			}
			pf.userID = user.ID
			org := pf.org(t, "RBIX")
			f := newPay03Order(t, srv.pgxPool, org, "stripe")
			exec := func(sql string, args ...any) {
				t.Helper()
				if _, err := srv.pgxPool.Exec(ctx, sql, args...); err != nil {
					t.Fatalf("%.60s: %v", sql, err)
				}
			}
			charge, session := "pi_x_"+uuid.NewString()[:8], "cs_x_"+uuid.NewString()[:8]
			exec(`UPDATE checkout_sessions SET payment_intent_id = $2 WHERE id = $1`, f.cs, f.pay.String())
			exec(`UPDATE payment_intents SET provider_charge_ref = $2 WHERE id = $1`, f.pay, "pi_first_"+uuid.NewString()[:8])
			extra, err := gen.New(srv.pgxPool).InsertPaymentIntent(ctx, &f.cs, org, "stripe", &session, 5000, "EUR", "manual_review", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			exec(`UPDATE payment_intents SET provider_charge_ref = $2, failure_code = 'double_payment' WHERE id = $1`, extra.ID, charge)
			t.Cleanup(func() {
				_, _ = srv.pgxPool.Exec(ctx, `UPDATE tickets SET refund_id = NULL WHERE order_id = $1`, f.order)
				_, _ = srv.pgxPool.Exec(ctx, `DELETE FROM refunds WHERE payment_intent_id = $1`, extra.ID)
			})
			var config uuid.UUID
			if err := srv.pgxPool.QueryRow(ctx, `SELECT id FROM payment_provider_configs WHERE org_id = $1`, org).Scan(&config); err != nil {
				t.Fatal(err)
			}
			re := "re_x_" + uuid.NewString()[:8]
			stub.setRefund(re, "succeeded", int(amount), "eur", charge)
			for range 2 {
				if code, body := postSignedWebhookTo(t, srv, "/v1/payment-intents/webhook/"+config.String(), rbiStripeRefundEvent(re, charge, amount), "whsec_pay03"); code != http.StatusOK {
					t.Fatalf("refund event = %d %s", code, body)
				}
			}
			var got string
			if err := srv.pgxPool.QueryRow(ctx, `SELECT o.status || ' good tickets ' ||
				(SELECT count(*) FROM tickets t WHERE t.checkout_session_id = o.checkout_session_id AND t.status = 'active' AND NOT t.review_hold) ||
				' refund ' || r.state || ' ' || r.amount || ' order ' || COALESCE(r.order_id::text, 'none') || ' code ' || COALESCE(r.failure_code, 'none')
				FROM orders o, refunds r WHERE o.id = $1 AND r.payment_intent_id = $2`, f.order, extra.ID).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if want := fmt.Sprintf("paid good tickets 2 refund succeeded %d order none code none", amount); got != want {
				t.Errorf("got  %s\nwant %s", got, want)
			}
		})
	}
}

// acceptedRefund writes a refund of the payment the provider took.
func (e *rbiEnv) acceptedRefund(t *testing.T, pay uuid.UUID, amount int64) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := e.pool.QueryRow(context.Background(), `INSERT INTO refunds (payment_intent_id, org_id, amount, currency, reason, state,
		settlement, provider, provider_refund_id, provider_status, provider_attempts, provider_attempted_at, succeeded_at)
		VALUES ($1, $2, $3, 'ILS', 'rbi', 'succeeded', 'provider', 'allpay', $4, 'succeeded', 1, now(), now()) RETURNING id`,
		pay, e.f.orgID, amount, "rbi-"+uuid.NewString()).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (e *rbiEnv) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%.80s: %v", sql, err)
	}
}

// goodTickets: "<order status> <active tickets without a hold>".
func (e *rbiEnv) goodTickets(t *testing.T, s rbiSale) string {
	t.Helper()
	return e.str(t, `SELECT status || ' ' || (SELECT count(*) FROM tickets t WHERE t.checkout_session_id = o.checkout_session_id AND t.status = 'active' AND NOT t.review_hold)
		FROM orders o WHERE id = $1`, s.order)
}

// The provider took the refund, the order became refunded, and then the
// refund failed or was reversed: the money is still here, so the buyer gets
// the tickets and the order is paid again.
func TestRefundBeforeIssue_AcceptedRefundThatFailed(t *testing.T) {
	s := newRBIServer(t)
	for _, code := range []string{"failed_after_acceptance", "reversed_after_success"} {
		t.Run(code, func(t *testing.T) {
			e := s.env(t)
			sale := e.sale(t, false, false)
			e.mustRefund(t, sale, sale.paid)
			if got := e.goodTickets(t, sale); got != "refunded 0" {
				t.Fatalf("after the refund: %s", got)
			}
			e.exec(t, `UPDATE refunds SET state = 'manual_review', provider_status = 'failed', failure_code = $2 WHERE payment_intent_id = $1`, sale.pay, code)
			e.mustIssue(t, sale)
			e.mustIssue(t, sale)
			e.ledgerAgrees(t)
			if got := e.goodTickets(t, sale); got != "paid 2" {
				t.Errorf("order and good tickets = %s, want paid 2", got)
			}
		})
	}
	t.Run("one_of_two_parts", func(t *testing.T) {
		e := s.env(t)
		sale := e.sale(t, false, false)
		e.mustRefund(t, sale, 1000)
		e.mustRefund(t, sale, sale.paid-1000)
		e.exec(t, `UPDATE refunds SET state = 'manual_review', provider_status = 'failed', failure_code = 'reversed_after_success' WHERE payment_intent_id = $1 AND amount <> 1000`, sale.pay)
		e.mustIssue(t, sale)
		e.onHold(t, sale)
	})
}

// An old checkout that does not say which of its two succeeded payments
// bought the tickets: one untouched payment is enough to issue them, two
// returned ones are not.
func TestRefundBeforeIssue_CheckoutNamesNoPayment(t *testing.T) {
	s := newRBIServer(t)
	setup := func(t *testing.T) (*rbiEnv, rbiSale, uuid.UUID) {
		e := s.env(t)
		sale := e.sale(t, false, false)
		ref := "rbi-extra-" + uuid.NewString()
		extra, err := gen.New(e.pool).InsertPaymentIntent(context.Background(), &sale.cs, e.f.orgID, "allpay", &ref, sale.paid, "ILS", "succeeded", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		e.exec(t, `UPDATE checkout_sessions SET payment_intent_id = NULL WHERE id = $1`, sale.cs)
		return e, sale, extra.ID
	}
	t.Run("one_returned", func(t *testing.T) {
		e, sale, extra := setup(t)
		e.acceptedRefund(t, extra, sale.paid)
		e.refundSweep(t) // the order becomes refunded: no ticket exists yet
		e.mustIssue(t, sale)
		e.ledgerAgrees(t)
		if got := e.goodTickets(t, sale); got != "paid 2" {
			t.Errorf("order and good tickets = %s, want paid 2", got)
		}
	})
	t.Run("both_returned", func(t *testing.T) {
		e, sale, extra := setup(t)
		e.acceptedRefund(t, extra, sale.paid)
		e.acceptedRefund(t, sale.pay, sale.paid)
		e.mustIssue(t, sale)
		e.refundSweep(t)
		e.voided(t, sale)
	})
}

// The same old checkout, refunded before and after the tickets were issued:
// both give the same answer. While one payment is not returned in full it
// pays for the tickets; an untouched one leaves them alone, one that lost a
// part puts them on hold.
func TestRefundBeforeIssue_SeveralPaymentsBeforeAndAfter(t *testing.T) {
	s := newRBIServer(t)
	for _, issuedFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("issued_first=%v", issuedFirst), func(t *testing.T) {
			setup := func(t *testing.T) (*rbiEnv, rbiSale, uuid.UUID) {
				e := s.env(t)
				sale := e.sale(t, false, false)
				ref := "rbi-extra-" + uuid.NewString()
				extra, err := gen.New(e.pool).InsertPaymentIntent(context.Background(), &sale.cs, e.f.orgID, "allpay", &ref, sale.paid, "ILS", "succeeded", nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				e.exec(t, `UPDATE checkout_sessions SET payment_intent_id = NULL WHERE id = $1`, sale.cs)
				if issuedFirst {
					e.mustIssue(t, sale)
				}
				return e, sale, extra.ID
			}
			t.Run("one_then_both", func(t *testing.T) {
				e, sale, extra := setup(t)
				e.mustRefund(t, sale, sale.paid)
				if issuedFirst {
					if got := e.goodTickets(t, sale); got != "paid 2" {
						t.Fatalf("one of two payments returned: %s, want paid 2", got)
					}
				}
				e.acceptedRefund(t, extra, sale.paid)
				e.refundSweep(t)
				e.mustIssue(t, sale)
				e.ledgerAgrees(t)
				if got := e.str(t, `SELECT status || ' ' || (SELECT count(*) FROM tickets t WHERE t.checkout_session_id = o.checkout_session_id AND t.status = 'active')
					FROM orders o WHERE id = $1`, sale.order); got != "refunded 0" {
					t.Errorf("both returned: %s, want refunded 0", got)
				}
			})
			t.Run("one_only", func(t *testing.T) {
				e, sale, _ := setup(t)
				e.mustRefund(t, sale, sale.paid)
				e.mustIssue(t, sale)
				e.ledgerAgrees(t)
				if got := e.goodTickets(t, sale); got != "paid 2" {
					t.Errorf("order and good tickets = %s, want paid 2", got)
				}
			})
			t.Run("a_part_of_the_other", func(t *testing.T) {
				e, sale, extra := setup(t)
				e.acceptedRefund(t, extra, 1000)
				e.mustRefund(t, sale, sale.paid)
				e.mustIssue(t, sale)
				e.onHold(t, sale)
			})
		})
	}
}

// An order cancelled before its issuance, nothing paid through arena: the
// goods of the same cart do not wait for a payment for ever.
func TestRefundBeforeIssue_CancelledOrderClosesItsGoods(t *testing.T) {
	e := newRBIServer(t).env(t)
	sale := e.sale(t, true, false)
	e.exec(t, `UPDATE checkout_sessions SET payment_intent_id = NULL WHERE id = $1`, sale.cs)
	e.exec(t, `UPDATE payment_intents SET state = 'failed' WHERE id = $1`, sale.pay)
	e.exec(t, `UPDATE orders SET status = 'cancelled' WHERE id = $1`, sale.order)
	e.exec(t, `UPDATE shop_orders SET status = 'pending_payment', paid_at = NULL WHERE checkout_session_id = $1`, sale.cs)
	e.mustIssue(t, sale)
	e.ledgerAgrees(t)
	if n := e.n(t, `SELECT count(*) FROM tickets WHERE checkout_session_id = $1`, sale.cs); n != 0 {
		t.Errorf("%d tickets were issued for a cancelled order", n)
	}
	if st := e.str(t, `SELECT status FROM shop_orders WHERE checkout_session_id = $1`, sale.cs); st != "cancelled" {
		t.Errorf("the goods order is %s, want cancelled", st)
	}
}
