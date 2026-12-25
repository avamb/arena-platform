//go:build integration

// dispute_refund_integration_test.go — a refund of a payment with a dispute
// (chargeback) at the buyer's bank (refunds/disputed.go). While a dispute is
// open, no path sends money to the provider and no path books a refund to be
// sent; a lost dispute counts as money already returned; won and withdrawn
// lift the block; a refundable inquiry stays allowed.
//
// Disputes are opened the way production opens them:
//
//   - Stripe: a signed charge.dispute.created on the per-config webhook route
//     (the dispute is read back from a stub Stripe). Two stub variants: one
//     that would accept the refund, one that answers 400 charge_disputed as
//     real Stripe does.
//   - AllPay: a signed chargeback webhook on the per-config route.
//   - PayPlus: a manual dispute (POST /v1/organizations/{org}/disputes).
//   - Flitt: a manual dispute; Flitt has no refund capability.
//   - Shop (Stripe): the dispute row is inserted directly (the shop fixture's
//     stub Stripe has no dispute API).
//
// Paths: the organizer's refund route (refund engine), the flat
// POST /v1/refunds and its approve, POST /v1/tickets/{id}/cancel with
// refund_mode=automatic and manual, the refund options, the claim before the
// provider call, the queue's retry, and the shop order refund.
//
// Run against a FRESH migrated and seeded database:
//
//	go test -tags integration -run DisputeRefund -v ./apps/backend/internal/platform/httpserver/
package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// drStripe is a stub Stripe with a dispute API and a refund endpoint.
type drStripe struct {
	server *httptest.Server

	mu          sync.Mutex
	disputes    map[string]string // dispute id → payment intent (pi_…)
	refundCalls int
	// chargeDisputed makes POST /v1/refunds answer as real Stripe does for a
	// charge with an open dispute; decline answers a plain card refusal.
	chargeDisputed, decline bool

	// The dispute API: down answers 500; status, when set, is what the
	// provider says of every dispute, whose deadline is then over.
	down   bool
	status string
	reads  int
}

func (s *drStripe) disputeAPI(down bool, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down, s.status = down, status
}

func (s *drStripe) disputeReads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads
}

func newDRStripe(t *testing.T) *drStripe {
	t.Helper()
	s := &drStripe{disputes: map[string]string{}}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/refunds"):
			s.refundCalls++
			switch {
			case s.chargeDisputed:
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprint(w, `{"error":{"type":"invalid_request_error","code":"charge_disputed","message":"Charge ch_x has been charged back; cannot issue a refund."}}`)
			case s.decline:
				w.WriteHeader(http.StatusPaymentRequired)
				_, _ = fmt.Fprint(w, `{"error":{"type":"card_error","code":"expired_card","message":"The card has expired."}}`)
			default:
				_, _ = fmt.Fprintf(w, `{"id":"re_dr_%s","object":"refund","status":"succeeded"}`, uuid.NewString()[:8])
			}
		case r.Method == http.MethodGet && strings.Contains(p, "/disputes/"):
			s.reads++
			if s.down {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = fmt.Fprint(w, `{"error":{"type":"api_error","message":"down"}}`)
				return
			}
			id := p[strings.LastIndex(p, "/")+1:]
			pi, ok := s.disputes[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = fmt.Fprint(w, `{"error":{"type":"invalid_request_error","message":"no such dispute"}}`)
				return
			}
			obj := drDisputeObject(id, pi)
			if s.status != "" {
				obj = strings.Replace(obj, `"status":"needs_response"`, `"status":"`+s.status+`"`, 1)
				obj = regexp.MustCompile(`"due_by":\d+`).ReplaceAllString(obj, fmt.Sprintf(`"due_by":%d`, time.Now().Add(-time.Hour).Unix()))
			}
			_, _ = fmt.Fprint(w, obj)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprint(w, `{"error":{"type":"invalid_request_error","message":"no such object"}}`)
		}
	}))
	t.Cleanup(s.server.Close)
	return s
}

func drDisputeObject(id, pi string) string {
	return fmt.Sprintf(`{"id":%q,"object":"dispute","amount":5000,"currency":"eur","charge":"ch_dr","payment_intent":%q,"reason":"fraudulent","status":"needs_response","is_charge_refundable":false,"created":%d,"evidence_details":{"due_by":%d,"has_evidence":false,"submission_count":0}}`,
		id, pi, time.Now().Add(-time.Hour).Unix(), time.Now().Add(9*24*time.Hour).Unix())
}

func (s *drStripe) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refundCalls
}

func (s *drStripe) set(chargeDisputed, decline bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.chargeDisputed, s.decline = chargeDisputed, decline
}

// drWorld is one server with every provider stubbed.
type drWorld struct {
	t                *testing.T
	srv              *Server
	ts               *httptest.Server
	q                *gen.Queries
	secret           string
	stripe           *drStripe
	allpay           *stubAllPayServer
	pp               *stubPayPlusServer
	ppKey, ppSecret  string
	keyUser          uuid.UUID
	superadmin       string
	superadminUserID uuid.UUID
}

func newDRWorld(t *testing.T) *drWorld {
	t.Helper()
	ctx := context.Background()
	w := &drWorld{t: t, stripe: newDRStripe(t), allpay: newStubAllPayServer(t)}
	w.ppKey, w.ppSecret = uuid.NewString(), "pp_dr_"+uuid.NewString()[:8]
	w.pp = newStubPayPlusServer(t, w.ppKey, w.ppSecret)
	w.srv, w.secret = productionIntegrationServerCfg(t, func(c *config.Config) {
		c.StripeAPIBaseURL = w.stripe.server.URL + "/v1"
		c.AllPayAPIBaseURL = w.allpay.baseURL()
		c.PayPlusAPIBaseURL = w.pp.baseURL()
	})
	w.ts = httptest.NewServer(w.srv.Router())
	t.Cleanup(w.ts.Close)
	w.q = gen.New(w.srv.pgxPool)
	ku, err := w.q.InsertUser(ctx, "dr-key-"+uuid.NewString()+"@example.test", "x", "en")
	if err != nil {
		t.Fatal(err)
	}
	w.keyUser = ku.ID
	su, err := w.q.InsertUser(ctx, "dr-super-"+uuid.NewString()+"@example.test", "x", "en")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.srv.pgxPool.Exec(ctx, `INSERT INTO user_roles (user_id, role_id, org_id)
		SELECT $1, id, NULL FROM roles WHERE name = 'platform_superadmin' AND org_id IS NULL`, su.ID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = w.srv.pgxPool.Exec(context.Background(), `DELETE FROM user_roles WHERE user_id = $1`, su.ID)
	})
	w.superadminUserID = su.ID
	w.superadmin = w.jwt(su.ID)
	return w
}

func (w *drWorld) jwt(user uuid.UUID) string {
	w.t.Helper()
	tok, _, err := auth.IssueJWT(w.secret, user, nil, nil, "arena-api", "arena-api", time.Hour)
	if err != nil {
		w.t.Fatal(err)
	}
	return tok
}

// drResult is one row of the report.
type drResult struct {
	provider, path string
	status         int
	code           string
	reason         string
	refundState    string
	failureCode    string
	sentToProvider int
	ticket         string
}

func (r drResult) String() string {
	return fmt.Sprintf("%-24s %-17s -> HTTP %d %s %s | refund=%s %s | sent_to_provider=%d | ticket=%s",
		r.provider, r.path, r.status, r.code, r.reason, r.refundState, r.failureCode, r.sentToProvider, r.ticket)
}

// drEnv is one organization paid through one provider.
type drEnv struct {
	w        *drWorld
	t        *testing.T
	pf       *prom0113Fixture
	org      uuid.UUID
	key      string
	owner    string
	provider string // stripe, allpay, payplus, flitt
	label    string
	// chargeDisputed: the Stripe stub answers 400 charge_disputed.
	chargeDisputed bool
	// sent is the number of refund calls the provider stub received so far.
	sent func() int
	// seed seeds a paid order of two 2500 EUR tickets, no dispute.
	seed func() *pay03Fixture
	// openDispute opens a dispute of the order's payment the provider's way.
	openDispute func(f *pay03Fixture)
}

func (w *drWorld) env(label, provider string, chargeDisputed bool) *drEnv {
	t := w.t
	ctx := context.Background()
	pool := w.srv.pgxPool
	pf := &prom0113Fixture{ts: w.ts, client: w.ts.Client(), q: w.q, userID: w.keyUser}
	org := pf.org(t, "DR"+strings.ToUpper(strings.ReplaceAll(label, "_", "")))
	owner, err := w.q.InsertUser(ctx, "dr-owner-"+uuid.NewString()+"@example.test", "x", "en")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.q.InsertMembership(ctx, owner.ID, org, "org_admin"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM memberships WHERE org_id = $1`, org) })
	e := &drEnv{w: w, t: t, pf: pf, org: org, owner: w.jwt(owner.ID), provider: provider, label: label, chargeDisputed: chargeDisputed,
		key: pf.key(t, org, "refund.read", "refund.create", "refund.approve", "ticket.cancel")}
	base := func() *pay03Fixture {
		f := newPay03Order(t, pool, org, provider)
		// Registered after the fixture, so it runs before the fixture's
		// clean-up (the dispute rows point at the order and the payment).
		t.Cleanup(func() { cleanupDisputes(pool, org) })
		return f
	}
	switch provider {
	case "stripe":
		e.sent = w.stripe.calls
		e.seed = func() *pay03Fixture {
			w.stripe.set(chargeDisputed, false)
			f := base()
			pi := "pi_dr_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
			if _, err := pool.Exec(ctx, `UPDATE payment_intents SET provider_charge_ref = $2 WHERE id = $1`, f.pay, pi); err != nil {
				t.Fatal(err)
			}
			return f
		}
		e.openDispute = func(f *pay03Fixture) {
			var pi string
			if err := pool.QueryRow(ctx, `SELECT provider_charge_ref FROM payment_intents WHERE id = $1`, f.pay).Scan(&pi); err != nil {
				t.Fatal(err)
			}
			dp := "dp_dr_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
			w.stripe.mu.Lock()
			w.stripe.disputes[dp] = pi
			w.stripe.mu.Unlock()
			body := []byte(fmt.Sprintf(`{"id":"evt_dr_%s","type":"charge.dispute.created","data":{"object":%s}}`,
				uuid.NewString()[:8], drDisputeObject(dp, pi)))
			code, raw := postSignedWebhookTo(t, w.srv, "/v1/payment-intents/webhook/"+e.configID().String(), body, "whsec_pay03")
			if code != http.StatusOK || !strings.Contains(string(raw), `"processed":true`) {
				t.Fatalf("stripe dispute webhook = %d %s", code, raw)
			}
		}
	case "allpay":
		login, apiKey := "dr"+uuid.NewString()[:8], "allpay_dr_"+uuid.NewString()[:8]
		w.allpay.account(login, apiKey)
		secrets, _ := json.Marshal(map[string]string{"merchant_id": login, "secret_key": apiKey})
		e.sent = func() int {
			w.allpay.mu.Lock()
			defer w.allpay.mu.Unlock()
			return w.allpay.refundCalls
		}
		e.seed = func() *pay03Fixture {
			f := base()
			e.switchConfig("allpay", string(secrets))
			w.allpay.paidOrder(login, e.paymentRef(f), 5000, "EUR")
			return f
		}
		e.openDispute = func(f *pay03Fixture) {
			m := map[string]any{
				"order_id": e.paymentRef(f), "type": "chargeback", "status": json.Number("1"),
				"amount": json.Number("50"), "currency": "EUR", "currency_display": "EUR",
			}
			m["sign"] = allpay.Sign(apiKey, m)
			body, _ := json.Marshal(m)
			code, raw := postAllPayWebhook(t, w.srv, "/v1/payment-intents/webhook/"+e.configID().String(), body)
			if code != http.StatusOK || !strings.Contains(string(raw), `"processed":true`) {
				t.Fatalf("allpay chargeback webhook = %d %s", code, raw)
			}
		}
	case "payplus":
		secrets, _ := json.Marshal(map[string]string{"api_key": w.ppKey, "secret_key": w.ppSecret, "payment_page_uid": uuid.NewString()})
		e.sent = func() int {
			w.pp.mu.Lock()
			defer w.pp.mu.Unlock()
			return len(w.pp.refunds)
		}
		e.seed = func() *pay03Fixture {
			f := base()
			e.switchConfig("payplus", string(secrets))
			w.pp.charge("pp-charge-"+uuid.NewString()[:8], e.paymentRef(f), 5000, "EUR")
			return f
		}
		e.openDispute = func(f *pay03Fixture) { e.manualDispute(f, 0) }
	case "flitt":
		e.sent = func() int { return 0 } // arena has no Flitt refund call
		e.seed = base
		e.openDispute = func(f *pay03Fixture) { e.manualDispute(f, 0) }
	default:
		t.Fatalf("unknown provider %s", provider)
	}
	return e
}

// order seeds an order whose payment has an OPEN dispute.
func (e *drEnv) order() *pay03Fixture {
	f := e.seed()
	e.openDispute(f)
	e.assertOpenDispute(f)
	return f
}

func (e *drEnv) paymentRef(f *pay03Fixture) string {
	e.t.Helper()
	var ref string
	if err := e.w.srv.pgxPool.QueryRow(context.Background(), `SELECT provider_payment_id FROM payment_intents WHERE id = $1`, f.pay).Scan(&ref); err != nil {
		e.t.Fatal(err)
	}
	return ref
}

func (e *drEnv) refundRow(f *pay03Fixture) (state, failure string) {
	err := e.w.srv.pgxPool.QueryRow(context.Background(), `SELECT state, COALESCE(failure_code, '') FROM refunds
		WHERE payment_intent_id = $1 ORDER BY created_at DESC LIMIT 1`, f.pay).Scan(&state, &failure)
	if err != nil {
		return "none", ""
	}
	return state, failure
}

func (e *drEnv) refundByID(id string) (state, failure string) {
	e.t.Helper()
	if err := e.w.srv.pgxPool.QueryRow(context.Background(), `SELECT state, COALESCE(failure_code, '') FROM refunds WHERE id = $1`, id).
		Scan(&state, &failure); err != nil {
		e.t.Fatal(err)
	}
	return state, failure
}

func (e *drEnv) disputeOf(f *pay03Fixture) uuid.UUID {
	e.t.Helper()
	var id uuid.UUID
	if err := e.w.srv.pgxPool.QueryRow(context.Background(), `SELECT id FROM payment_disputes
		WHERE org_id = $1 AND (payment_intent_id = $2 OR order_id = $3) ORDER BY created_at DESC LIMIT 1`, e.org, f.pay, f.order).Scan(&id); err != nil {
		e.t.Fatalf("%s: no dispute: %v", e.label, err)
	}
	return id
}

func (e *drEnv) assertOpenDispute(f *pay03Fixture) {
	e.t.Helper()
	var closed *time.Time
	if err := e.w.srv.pgxPool.QueryRow(context.Background(), `SELECT closed_at FROM payment_disputes WHERE id = $1`, e.disputeOf(f)).Scan(&closed); err != nil || closed != nil {
		e.t.Fatalf("%s: dispute is not open (%v, %v)", e.label, closed, err)
	}
}

// switchConfig makes the org's only payment config the provider's one.
func (e *drEnv) switchConfig(provider, secrets string) {
	e.t.Helper()
	ctx := context.Background()
	pool := e.w.srv.pgxPool
	if _, err := pool.Exec(ctx, `DELETE FROM payment_provider_configs WHERE org_id = $1 AND provider = 'stripe'
	    AND EXISTS (SELECT 1 FROM payment_provider_configs WHERE org_id = $1 AND provider = $2)`, e.org, provider); err != nil {
		e.t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE payment_provider_configs SET provider = $2, secrets = $3::jsonb
	    WHERE org_id = $1 AND provider = 'stripe'`, e.org, provider, secrets); err != nil {
		e.t.Fatal(err)
	}
}

func (e *drEnv) configID() uuid.UUID {
	e.t.Helper()
	var id uuid.UUID
	if err := e.w.srv.pgxPool.QueryRow(context.Background(), `SELECT id FROM payment_provider_configs WHERE org_id = $1`, e.org).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *drEnv) manualDispute(f *pay03Fixture, amount int64) {
	e.t.Helper()
	body := fmt.Sprintf(`{"order_id":%q,"reason":"fraudulent","respond_to":"disputes@provider.test","provider_dispute_id":%q,"amount":%d}`,
		f.order, "CB-"+uuid.NewString()[:8], amount)
	st, out := e.pf.do(e.t, http.MethodPost, "/v1/organizations/"+e.org.String()+"/disputes", e.owner, body)
	if st != http.StatusCreated {
		e.t.Fatalf("%s: manual dispute = %d %v", e.label, st, out)
	}
}

// setOutcome records the bank's decision as a platform superadmin.
func (e *drEnv) setOutcome(dispute uuid.UUID, outcome, token, reason string) (int, map[string]any) {
	e.t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.w.ts.URL+"/v1/organizations/"+e.org.String()+"/disputes/"+dispute.String()+"/outcome",
		strings.NewReader(fmt.Sprintf(`{"outcome":%q,"note":"provider letter of 2026-12-14"}`, outcome)))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	if reason != "" {
		req.Header.Set("X-Admin-Reason", reason)
	}
	resp, err := e.w.ts.Client().Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	out := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (e *drEnv) refundTicket(f *pay03Fixture, i int) (int, map[string]any) {
	body := fmt.Sprintf(`{"items":[{"ticket_id":%q}],"reason":"dispute refund probe"}`, f.tickets[i])
	return refundOrgPost(e.t, e.pf, "/v1/organizations/"+e.org.String()+"/orders/"+f.order.String()+"/refunds",
		e.key, "dr-"+uuid.NewString(), body)
}

func drDetail(out map[string]any, key string) any {
	if er, ok := out["error"].(map[string]any); ok {
		if d, ok := er["details"].(map[string]any); ok {
			return d[key]
		}
	}
	return nil
}

func (e *drEnv) run(path string) drResult {
	t := e.t
	t.Helper()
	r := drResult{provider: e.label, path: path}
	var f *pay03Fixture
	var st int
	var out map[string]any
	if path == "flat_approve" {
		// A refund requested BEFORE the dispute opened, approved after.
		f = e.seed()
		cst, cout := e.pf.do(t, http.MethodPost, "/v1/refunds", e.key,
			fmt.Sprintf(`{"payment_intent_id":%q,"amount":2500,"currency":"EUR","reason":"dispute refund probe"}`, f.pay))
		if cst != http.StatusCreated {
			r.status, r.code = cst, prom0113Code(cout)
			r.refundState, r.failureCode = e.refundRow(f)
			r.ticket, _ = f.ticket(t, 0)
			return r
		}
		e.openDispute(f)
		before := e.sent()
		st, out = e.pf.do(t, http.MethodPost, "/v1/refunds/"+cout["refund"].(map[string]any)["id"].(string)+"/approve", e.key, "{}")
		r.status, r.code, r.reason = st, prom0113Code(out), fmt.Sprint(drDetail(out, "reason"))
		r.refundState, r.failureCode = e.refundRow(f)
		r.sentToProvider = e.sent() - before
		r.ticket, _ = f.ticket(t, 0)
		return r
	}
	f = e.order()
	before := e.sent()
	switch path {
	case "org_route":
		st, out = e.refundTicket(f, 0)
	case "flat_create":
		st, out = e.pf.do(t, http.MethodPost, "/v1/refunds", e.key,
			fmt.Sprintf(`{"payment_intent_id":%q,"amount":2500,"currency":"EUR","reason":"dispute refund probe"}`, f.pay))
	case "cancel_automatic":
		st, out = e.pf.do(t, http.MethodPost, "/v1/tickets/"+f.tickets[0].String()+"/cancel", e.key,
			`{"reason":"dispute refund probe","refund_mode":"automatic","refund_amount":2500}`)
	case "cancel_manual":
		st, out = e.pf.do(t, http.MethodPost, "/v1/tickets/"+f.tickets[0].String()+"/cancel", e.key,
			`{"reason":"dispute refund probe","refund_mode":"manual"}`)
	case "cancel_none":
		st, out = e.pf.do(t, http.MethodPost, "/v1/tickets/"+f.tickets[0].String()+"/cancel", e.key,
			`{"reason":"dispute refund probe","refund_mode":"none"}`)
	default:
		t.Fatalf("unknown path %s", path)
	}
	r.status, r.code = st, prom0113Code(out)
	if v := drDetail(out, "reason"); v != nil {
		r.reason = fmt.Sprint(v)
	}
	r.refundState, r.failureCode = e.refundRow(f)
	r.sentToProvider = e.sent() - before
	r.ticket, _ = f.ticket(t, 0)
	return r
}

// TestDisputeRefund_EveryPathRefused: with an open dispute no path sends
// money or books a refund, on every provider. Flitt is refused earlier, for
// having no refund module; the cancel route reaches the dispute rule there
// too. refund_mode=none still cancels (no money moves).
func TestDisputeRefund_EveryPathRefused(t *testing.T) {
	w := newDRWorld(t)
	envs := []*drEnv{
		w.env("stripe_accepts", "stripe", false),
		w.env("stripe_charge_disputed", "stripe", true),
		w.env("allpay", "allpay", false),
		w.env("payplus", "payplus", false),
		w.env("flitt", "flitt", false),
	}
	paths := []string{"org_route", "flat_create", "flat_approve", "cancel_automatic", "cancel_manual", "cancel_none"}
	var report strings.Builder
	for _, e := range envs {
		for _, p := range paths {
			r := e.run(p)
			t.Log(r.String())
			report.WriteString(r.String() + "\n")
			if r.sentToProvider != 0 {
				t.Errorf("%s/%s: %d refund call(s) reached the provider; want none", e.label, p, r.sentToProvider)
			}
			switch {
			case p == "cancel_none":
				if r.status != http.StatusOK || r.ticket != "cancelled" || r.refundState != "none" {
					t.Errorf("%s/%s: %s; want 200, ticket cancelled, no refund", e.label, p, r)
				}
			case e.provider == "flitt" && (p == "org_route" || p == "flat_create" || p == "flat_approve"):
				if r.status != http.StatusUnprocessableEntity || r.code != refunds.CodeProviderNotSupported || r.refundState != "none" || r.ticket != "active" {
					t.Errorf("%s/%s: %s; want 422 %s, nothing written", e.label, p, r, refunds.CodeProviderNotSupported)
				}
			case p == "flat_approve":
				if r.status != http.StatusConflict || r.code != refunds.CodePaymentDisputed || r.reason != refunds.DisputeReasonOpen ||
					r.refundState != refunds.StateRequested || r.ticket != "active" {
					t.Errorf("%s/%s: %s; want 409 %s open, the refund still requested", e.label, p, r, refunds.CodePaymentDisputed)
				}
			default:
				if r.status != http.StatusConflict || r.code != refunds.CodePaymentDisputed || r.reason != refunds.DisputeReasonOpen ||
					r.refundState != "none" || r.ticket != "active" {
					t.Errorf("%s/%s: %s; want 409 %s open, nothing written, ticket active", e.label, p, r, refunds.CodePaymentDisputed)
				}
			}
		}
		// The refund options say why nothing can be refunded.
		if e.provider != "flitt" {
			f := e.order()
			st, out := e.pf.do(t, http.MethodGet, "/v1/organizations/"+e.org.String()+"/orders/"+f.order.String()+"/refund-options", e.key, "")
			if st != http.StatusOK {
				t.Fatalf("%s options = %d %v", e.label, st, out)
			}
			for _, raw := range out["tickets"].([]any) {
				tk := raw.(map[string]any)
				if tk["refundable"] != float64(0) || tk["not_refundable_reason"] != refunds.FailurePaymentDisputed {
					t.Errorf("%s options ticket = %v; want refundable 0, not_refundable_reason payment_disputed", e.label, tk)
				}
			}
		}
	}
	t.Log("report:\n" + report.String())
}

// TestDisputeRefund_OutcomeWonLostAndInquiry: won lifts the block, a lost
// partial dispute leaves the rest refundable and refuses more, a refundable
// inquiry never blocks.
func TestDisputeRefund_OutcomeWonLostAndInquiry(t *testing.T) {
	w := newDRWorld(t)
	ctx := context.Background()
	pp := w.env("payplus_outcome", "payplus", false)

	// Won: the refund goes out.
	f := pp.order()
	if st, out := pp.refundTicket(f, 0); st != http.StatusConflict || prom0113Code(out) != refunds.CodePaymentDisputed {
		t.Fatalf("before the outcome: %d %v; want 409 %s", st, out, refunds.CodePaymentDisputed)
	}
	if st, out := pp.setOutcome(pp.disputeOf(f), "won", w.superadmin, "provider letter"); st != http.StatusOK {
		t.Fatalf("outcome won = %d %v", st, out)
	}
	before := pp.sent()
	st, out := pp.refundTicket(f, 0)
	if st != http.StatusAccepted {
		t.Fatalf("refund after a won dispute = %d %v; want 202", st, out)
	}
	if s, _ := pp.refundRow(f); s != refunds.StateSucceeded || pp.sent()-before != 1 {
		t.Fatalf("refund after a won dispute = %s, %d call(s); want succeeded, one call", s, pp.sent()-before)
	}

	// Lost, for half of the payment: the other half can still go back, no more.
	f2 := pp.seed()
	pp.manualDispute(f2, 2500)
	if st, out := pp.setOutcome(pp.disputeOf(f2), "lost", w.superadmin, "provider letter"); st != http.StatusOK {
		t.Fatalf("outcome lost = %d %v", st, out)
	}
	st, opts := pp.pf.do(t, http.MethodGet, "/v1/organizations/"+pp.org.String()+"/orders/"+f2.order.String()+"/refund-options", pp.key, "")
	if st != http.StatusOK || opts["payment_left"] != float64(2500) {
		t.Fatalf("options after a lost 2500 = %d payment_left %v; want 2500", st, opts["payment_left"])
	}
	before = pp.sent()
	if st, out := pp.refundTicket(f2, 0); st != http.StatusAccepted {
		t.Fatalf("refund of the rest = %d %v; want 202", st, out)
	}
	st, out = pp.refundTicket(f2, 1)
	if st != http.StatusConflict || prom0113Code(out) != refunds.CodePaymentDisputed ||
		drDetail(out, "reason") != refunds.DisputeReasonLost || drDetail(out, "remaining") != float64(0) {
		t.Fatalf("refund past a lost dispute = %d %v; want 409 lost remaining 0", st, out)
	}
	if got := pp.sent() - before; got != 1 {
		t.Fatalf("provider calls = %d; want 1 (the rest only)", got)
	}
	st, opts = pp.pf.do(t, http.MethodGet, "/v1/organizations/"+pp.org.String()+"/orders/"+f2.order.String()+"/refund-options", pp.key, "")
	if st != http.StatusOK {
		t.Fatalf("options = %d", st)
	}
	for _, raw := range opts["tickets"].([]any) {
		tk := raw.(map[string]any)
		if tk["status"] == "active" && tk["not_refundable_reason"] != refunds.FailurePaymentDisputed {
			t.Errorf("options ticket after the lost dispute = %v; want not_refundable_reason payment_disputed", tk)
		}
	}

	// A refundable inquiry: allowed.
	st1 := w.env("stripe_inquiry", "stripe", false)
	f3 := st1.seed()
	if _, err := w.srv.pgxPool.Exec(ctx, `INSERT INTO payment_disputes (org_id, provider, provider_dispute_id, channel, payment_intent_id, order_id,
		amount_minor, currency, reason, provider_status, state, is_inquiry, is_charge_refundable)
		VALUES ($1, 'stripe', $2, 'api', $3, $4, 5000, 'EUR', 'fraudulent', 'warning_needs_response', 'needs_response', true, true)`,
		st1.org, "dp_inq_"+uuid.NewString()[:8], f3.pay, f3.order); err != nil {
		t.Fatal(err)
	}
	before = st1.sent()
	if st, out := st1.refundTicket(f3, 0); st != http.StatusAccepted {
		t.Fatalf("refund with a refundable inquiry = %d %v; want 202", st, out)
	}
	if s, _ := st1.refundRow(f3); s != refunds.StateSucceeded || st1.sent()-before != 1 {
		t.Fatalf("refund with a refundable inquiry = %s; want succeeded, one call", s)
	}
}

// TestDisputeRefund_ClaimStopsARefundApprovedBeforeTheDispute: the claim
// before the provider call is the last line. A refund never sent that cannot
// be retried (flat, automatic cancel) is parked in manual_review under an open
// dispute, out of the budget, resolvable; a retryable ticket refund, or any
// refund past a lost dispute, is failed with payment_disputed; one whose
// earlier call ended without an answer goes to manual_review. Nothing reaches the provider. A refund the provider
// refused before the dispute is no longer offered for retry, and the retry
// is refused.
func TestDisputeRefund_ClaimStopsARefundApprovedBeforeTheDispute(t *testing.T) {
	w := newDRWorld(t)
	ctx := context.Background()
	pool := w.srv.pgxPool
	e := w.env("stripe_claim", "stripe", false)

	approved := func() (*pay03Fixture, uuid.UUID) {
		f := e.seed()
		st, out := e.pf.do(t, http.MethodPost, "/v1/refunds", e.key,
			fmt.Sprintf(`{"payment_intent_id":%q,"amount":5000,"currency":"EUR","reason":"dispute claim probe"}`, f.pay))
		if st != http.StatusCreated {
			t.Fatalf("create = %d %v", st, out)
		}
		id := uuid.MustParse(out["refund"].(map[string]any)["id"].(string))
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := refunds.LockPayment(ctx, tx, f.pay); err != nil {
			t.Fatal(err)
		}
		if _, err := refunds.MarkApprovedTx(ctx, tx, id, "stripe"); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		e.openDispute(f)
		return f, id
	}

	parked := func(id uuid.UUID, what string) {
		t.Helper()
		var state, code, reason string
		var cancel bool
		var alertDue *time.Time
		if err := pool.QueryRow(ctx, `SELECT state, COALESCE(failure_code, ''), COALESCE(failure_reason, ''), cancel_ticket, alert_due_at
			FROM refunds WHERE id = $1`, id).Scan(&state, &code, &reason, &cancel, &alertDue); err != nil {
			t.Fatal(err)
		}
		if state != refunds.StateManualReview || code != refunds.FailurePaymentDisputed || cancel || alertDue == nil ||
			!strings.Contains(reason, "nothing was sent") || !strings.Contains(reason, "resolve") {
			t.Fatalf("%s: %s %s cancel_ticket=%v alert=%v reason %q; want manual_review payment_disputed, no cancel, an alert",
				what, state, code, cancel, alertDue, reason)
		}
	}

	// Never sent and not retryable (a flat refund names no ticket) under an
	// OPEN dispute: parked for a person, never failed, nothing sent.
	f, id := approved()
	before := e.sent()
	if _, err := w.srv.refundEngine().Drive(ctx, id); err != nil {
		t.Fatalf("Drive: %v", err)
	}
	parked(id, "flat refund approved before the dispute")
	// It does not count against the budget: the whole payment is still left.
	st, opts := e.pf.do(t, http.MethodGet, "/v1/organizations/"+e.org.String()+"/orders/"+f.order.String()+"/refund-options", e.key, "")
	if st != http.StatusOK || opts["payment_left"] != float64(5000) {
		t.Fatalf("options with the parked refund = %d payment_left %v; want 5000", st, opts["payment_left"])
	}
	// It shows in the refunds queue and an operator closes it through resolve.
	if st, out := e.pf.do(t, http.MethodGet, "/v1/organizations/"+e.org.String()+"/refunds/"+id.String(), e.key, ""); st != http.StatusOK ||
		out["refund"].(map[string]any)["state"] != refunds.StateManualReview {
		t.Fatalf("queue detail of the parked refund = %d %v", st, out)
	}
	req, _ := http.NewRequest(http.MethodPost, w.ts.URL+"/v1/organizations/"+e.org.String()+"/refunds/"+id.String()+"/resolve",
		strings.NewReader(`{"outcome":"not_refunded","note":"dispute open, refund again after it ends"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+w.superadmin)
	req.Header.Set("X-Admin-Reason", "dispute open")
	resp, err := w.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if s, _ := e.refundByID(id.String()); resp.StatusCode != http.StatusOK || s != refunds.StateFailed {
		t.Fatalf("resolve of the parked refund = %d, state %s; want 200 failed", resp.StatusCode, s)
	}

	// The refund an automatic cancel booked (no ticket_id of its own): parked too.
	fa := e.seed()
	st, out := e.pf.do(t, http.MethodPost, "/v1/tickets/"+fa.tickets[0].String()+"/cancel", e.key,
		`{"reason":"dispute claim probe","refund_mode":"automatic","refund_amount":2500}`)
	if st != http.StatusOK {
		t.Fatalf("automatic cancel = %d %v", st, out)
	}
	autoID := uuid.MustParse(out["refund"].(map[string]any)["id"].(string))
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := refunds.LockPayment(ctx, tx, fa.pay); err != nil {
		t.Fatal(err)
	}
	if _, err := refunds.MarkApprovedTx(ctx, tx, autoID, "stripe"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	e.openDispute(fa)
	if _, err := w.srv.refundEngine().Drive(ctx, autoID); err != nil {
		t.Fatalf("Drive: %v", err)
	}
	parked(autoID, "automatic-cancel refund")

	// A ticket refund (retryable) never sent under an open dispute stays failed.
	ft := e.seed()
	short, cancelShort := context.WithTimeout(ctx, 3*time.Second) // too short for a call: left to the sweep
	res, err := w.srv.refundEngine().CreateBatch(short, refunds.BatchInput{OrgID: e.org, OrderID: ft.order,
		Items: []refunds.Item{{TicketID: ft.tickets[0]}}, Reason: "dispute claim probe", CancelTickets: true, NotifyBuyer: false,
		IdempotencyKey: "dr-claim-" + uuid.NewString(), Actor: refunds.Actor{Type: "system"}, Approved: true})
	cancelShort()
	if err != nil || len(res.Refunds) != 1 || res.Refunds[0].State != refunds.StateProviderPending {
		t.Fatalf("batch left to the sweep = %+v %v", res, err)
	}
	e.openDispute(ft)
	if _, err := w.srv.refundEngine().Drive(ctx, res.Refunds[0].ID); err != nil {
		t.Fatalf("Drive: %v", err)
	}
	if s, code := e.refundByID(res.Refunds[0].ID.String()); s != refunds.StateFailed || code != refunds.FailurePaymentDisputed {
		t.Fatalf("retryable ticket refund = %s %s; want failed %s", s, code, refunds.FailurePaymentDisputed)
	}

	// A LOST dispute fails even a refund that names no ticket.
	fl := e.seed()
	st, out = e.pf.do(t, http.MethodPost, "/v1/refunds", e.key,
		fmt.Sprintf(`{"payment_intent_id":%q,"amount":5000,"currency":"EUR","reason":"dispute claim probe"}`, fl.pay))
	if st != http.StatusCreated {
		t.Fatalf("create = %d %v", st, out)
	}
	lostID := uuid.MustParse(out["refund"].(map[string]any)["id"].(string))
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := refunds.LockPayment(ctx, tx, fl.pay); err != nil {
		t.Fatal(err)
	}
	if _, err := refunds.MarkApprovedTx(ctx, tx, lostID, "stripe"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO payment_disputes (org_id, provider, provider_dispute_id, channel, payment_intent_id, order_id,
		amount_minor, currency, reason, provider_status, state, outcome, closed_at)
		VALUES ($1, 'stripe', $2, 'api', $3, $4, 5000, 'EUR', 'fraudulent', 'lost', 'closed', 'lost', now())`,
		e.org, "dp_lost_"+uuid.NewString()[:8], fl.pay, fl.order); err != nil {
		t.Fatal(err)
	}
	if _, err := w.srv.refundEngine().Drive(ctx, lostID); err != nil {
		t.Fatalf("Drive: %v", err)
	}
	if s, code := e.refundByID(lostID.String()); s != refunds.StateFailed || code != refunds.FailurePaymentDisputed {
		t.Fatalf("refund past a lost dispute = %s %s; want failed %s", s, code, refunds.FailurePaymentDisputed)
	}
	// An earlier call without an answer: manual_review, still nothing sent.
	_, id2 := approved()
	if _, err := pool.Exec(ctx, `UPDATE refunds SET provider_attempts = 1, provider_attempted_at = now() - interval '10 minutes',
		first_attempted_at = now() - interval '10 minutes', provider_status = 'unknown_outcome' WHERE id = $1`, id2); err != nil {
		t.Fatal(err)
	}
	if _, err := w.srv.refundEngine().Drive(ctx, id2); err != nil {
		t.Fatalf("Drive: %v", err)
	}
	if s, code := e.refundByID(id2.String()); s != refunds.StateManualReview || code != refunds.FailurePaymentDisputed {
		t.Fatalf("refund with an unknown earlier outcome = %s %s; want manual_review %s", s, code, refunds.FailurePaymentDisputed)
	}
	if got := e.sent() - before; got != 0 {
		t.Fatalf("provider calls = %d; want none", got)
	}

	// Refused by the provider before the dispute: no longer retryable.
	f = e.seed()
	w.stripe.set(false, true)
	st, out = e.refundTicket(f, 0)
	if st != http.StatusAccepted {
		t.Fatalf("declined refund = %d %v", st, out)
	}
	refundID := out["refunds"].([]any)[0].(map[string]any)["id"].(string)
	if s, _ := e.refundByID(refundID); s != refunds.StateFailed {
		t.Fatalf("declined refund = %s; want failed", s)
	}
	w.stripe.set(false, false)
	retryable := func() any {
		st, out := e.pf.do(t, http.MethodGet, "/v1/organizations/"+e.org.String()+"/refunds/"+refundID, e.key, "")
		if st != http.StatusOK {
			t.Fatalf("queue detail = %d %v", st, out)
		}
		return out["refund"].(map[string]any)["retryable"]
	}
	if v := retryable(); v != true {
		t.Fatalf("retryable before the dispute = %v; want true", v)
	}
	e.openDispute(f)
	if v := retryable(); v != false {
		t.Fatalf("retryable with an open dispute = %v; want false", v)
	}
	before = e.sent()
	st, out = refundOrgPost(t, e.pf, "/v1/organizations/"+e.org.String()+"/refunds/"+refundID+"/retry", e.key, "dr-retry-"+uuid.NewString(), `{}`)
	if st != http.StatusConflict || prom0113Code(out) != refunds.CodePaymentDisputed || e.sent() != before {
		t.Fatalf("retry with an open dispute = %d %v, %d call(s); want 409 %s, none", st, out, e.sent()-before, refunds.CodePaymentDisputed)
	}
}

// TestDisputeRefund_OutcomeRoute: only a platform superadmin with
// X-Admin-Reason records an outcome, only for an e-mail or manual dispute,
// inside the path organization.
func TestDisputeRefund_OutcomeRoute(t *testing.T) {
	w := newDRWorld(t)
	ctx := context.Background()
	pp := w.env("payplus_route", "payplus", false)
	other := w.env("payplus_other", "payplus", false)
	stripe := w.env("stripe_route", "stripe", false)
	f := pp.order()
	d := pp.disputeOf(f)

	if st, out := pp.setOutcome(d, "won", pp.owner, "reason"); st != http.StatusForbidden || prom0113Code(out) != "dispute.superadmin_only" {
		t.Fatalf("owner = %d %v; want 403 dispute.superadmin_only", st, out)
	}
	if st, out := pp.setOutcome(d, "won", w.superadmin, ""); st != http.StatusBadRequest || prom0113Code(out) != "superadmin.missing_reason" {
		t.Fatalf("no reason = %d %v; want 400 superadmin.missing_reason", st, out)
	}
	if st, out := pp.setOutcome(d, "maybe", w.superadmin, "reason"); st != http.StatusBadRequest || prom0113Code(out) != "dispute.invalid_outcome" {
		t.Fatalf("bad outcome = %d %v; want 400 dispute.invalid_outcome", st, out)
	}
	// Another organization's path does not reach the dispute.
	if st, out := other.setOutcome(d, "won", w.superadmin, "reason"); st != http.StatusNotFound {
		t.Fatalf("foreign path = %d %v; want 404", st, out)
	}
	// An API dispute's outcome comes from the provider.
	sf := stripe.order()
	if st, out := stripe.setOutcome(stripe.disputeOf(sf), "won", w.superadmin, "reason"); st != http.StatusConflict || prom0113Code(out) != "dispute.wrong_channel" {
		t.Fatalf("api dispute = %d %v; want 409 dispute.wrong_channel", st, out)
	}
	st, out := pp.setOutcome(d, "withdrawn", w.superadmin, "provider letter")
	if st != http.StatusOK {
		t.Fatalf("superadmin = %d %v", st, out)
	}
	var state, outcome string
	var closed *time.Time
	if err := w.srv.pgxPool.QueryRow(ctx, `SELECT state, COALESCE(outcome, ''), closed_at FROM payment_disputes WHERE id = $1`, d).
		Scan(&state, &outcome, &closed); err != nil || state != "closed" || outcome != "withdrawn" || closed == nil {
		t.Fatalf("after the outcome: %s %s %v %v", state, outcome, closed, err)
	}
	var notes, audits int
	_ = w.srv.pgxPool.QueryRow(ctx, `SELECT count(*) FROM payment_dispute_events WHERE dispute_id = $1 AND kind = 'note'`, d).Scan(&notes)
	_ = w.srv.pgxPool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE action = 'v1.dispute.outcome_set' AND resource_id = $1`, d.String()).Scan(&audits)
	if notes != 1 || audits != 1 {
		t.Fatalf("note events %d, audit rows %d; want 1 and 1", notes, audits)
	}
	t.Cleanup(func() {
		_, _ = w.srv.pgxPool.Exec(context.Background(), `DELETE FROM audit_events WHERE action = 'v1.dispute.outcome_set' AND resource_id = $1`, d.String())
	})
	// The withdrawn dispute no longer blocks.
	before := pp.sent()
	if st, out := pp.refundTicket(f, 0); st != http.StatusAccepted || pp.sent()-before != 1 {
		t.Fatalf("refund after withdrawn = %d %v; want 202 and one call", st, out)
	}
}

// TestDisputeRefund_ShopRefundApprovedBeforeTheDispute: a shop refund (no
// ticket, so it cannot be retried) approved before the dispute opened is
// parked for a person at the claim, never failed, and Stripe gets nothing.
func TestDisputeRefund_ShopRefundApprovedBeforeTheDispute(t *testing.T) {
	f := newShopFixture(t)
	t.Cleanup(func() { cleanupDisputes(f.pool, f.orgA) })
	ctx := context.Background()
	var mu sync.Mutex
	calls := 0
	f.stripe.refundHandler = func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":"re_shopdr_%s","status":"succeeded"}`, uuid.NewString()[:8])
	}
	_, v := f.openShop(4500, 5)
	o := f.paidOrder(v, 1)
	if o.PaymentIntentID == nil {
		t.Fatal("shop order has no payment intent")
	}
	// The refund as Service.Refund writes it, approved, not yet driven.
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := refunds.LockPayment(ctx, tx, *o.PaymentIntentID); err != nil {
		t.Fatal(err)
	}
	reason, by := "dispute claim probe", "shop-test"
	row, err := f.q.WithTx(tx).InsertRefund(ctx, *o.PaymentIntentID, f.orgA, 4500, o.Currency, &reason, &by)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := refunds.MarkApprovedTx(ctx, tx, row.ID, "stripe"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO payment_disputes (org_id, provider, provider_dispute_id, channel, payment_intent_id, config_id,
	            amount_minor, currency, reason, provider_status, state)
	        VALUES ($1, 'stripe', $2, 'api', $3, $4, $5, $6, 'fraudulent', 'needs_response', 'needs_response')`,
		f.orgA, "dp_shopclaim_"+uuid.NewString()[:8], *o.PaymentIntentID, f.configA, o.Total, o.Currency)
	if _, err := f.srv.refundEngine().Drive(ctx, row.ID); err != nil {
		t.Fatalf("Drive: %v", err)
	}
	var state, code string
	var cancel bool
	if err := f.pool.QueryRow(ctx, `SELECT state, COALESCE(failure_code, ''), cancel_ticket FROM refunds WHERE id = $1`, row.ID).
		Scan(&state, &code, &cancel); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	sent := calls
	mu.Unlock()
	if state != refunds.StateManualReview || code != refunds.FailurePaymentDisputed || cancel || sent != 0 {
		t.Fatalf("shop refund approved before the dispute = %s %s cancel=%v, %d call(s); want manual_review payment_disputed, none sent",
			state, code, cancel, sent)
	}
}

// TestDisputeRefund_Shop: a shop order paid through Stripe whose payment has
// an open dispute is not refunded and nothing reaches Stripe.
func TestDisputeRefund_Shop(t *testing.T) {
	f := newShopFixture(t)
	t.Cleanup(func() { cleanupDisputes(f.pool, f.orgA) })
	var mu sync.Mutex
	calls := 0
	f.stripe.refundHandler = func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":"re_shopdr_%s","status":"succeeded"}`, uuid.NewString()[:8])
	}
	_, v := f.openShop(4500, 5)
	o := f.paidOrder(v, 1) // 4500 + 5000 shipping
	if o.PaymentIntentID == nil {
		t.Fatal("shop order has no payment intent")
	}
	f.exec(`INSERT INTO payment_disputes (org_id, provider, provider_dispute_id, channel, payment_intent_id, config_id,
	            amount_minor, currency, reason, provider_status, state)
	        VALUES ($1, 'stripe', $2, 'api', $3, $4, $5, $6, 'fraudulent', 'needs_response', 'needs_response')`,
		f.orgA, "dp_shopdr_"+uuid.NewString()[:8], *o.PaymentIntentID, f.configA, o.Total, o.Currency)

	code, body, _ := f.doKeyed(http.MethodPost, f.orgPath(f.orgA, "/orders/"+o.ID.String()+"/refund"), f.ownerA,
		fmt.Sprintf(`{"amount_minor":%d,"reason":"dispute refund probe"}`, o.Total), uuid.NewString())
	got, _ := f.q.GetShopOrder(context.Background(), o.ID, f.orgA)
	n, _ := f.refundRows(*o.PaymentIntentID)
	mu.Lock()
	sent := calls
	mu.Unlock()
	t.Logf("shop refund -> HTTP %d %s | refund rows=%d | sent_to_provider=%d | shop order=%s refunded_minor=%d",
		code, shopErrCode(body), n, sent, got.Status, got.RefundedMinor)
	if code != http.StatusConflict || shopErrCode(body) != refunds.CodePaymentDisputed || n != 0 || sent != 0 ||
		got.Status != "paid" || got.RefundedMinor != 0 {
		t.Fatalf("shop refund with an open dispute = %d %v; want 409 %s, nothing written or sent", code, body, refunds.CodePaymentDisputed)
	}
}
