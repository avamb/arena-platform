//go:build integration

// hosted_checkout_integration_test.go — live-DB, real-router coverage of the
// widget's Stripe-hosted payment flow, end to end:
//
//	POST /v1/public/feeds/{feed_token}/checkout/start   (→ stub Stripe)
//	  → payment_intents row keyed by the cs_… session id + a real redirect_url
//	  → POST /v1/payment-intents/webhook                (checkout.session.completed,
//	                                                     signed with the ORG's secret)
//	  → GET  /v1/public/checkout/{checkout_token}       (→ "paid", tickets enqueued)
//
// Before this flow existed, checkout/start answered a hardcoded dead
// redirect_url ("/checkout/<uuid>"), no provider was ever called, and the
// widget could not take a single payment.
//
// The second test is the one that matters for tomorrow's launch: TWO
// organizations, each with their OWN Stripe account and their OWN webhook
// signing secret. A webhook signed with org A's secret must be accepted for
// org A's payment and REJECTED for org B's. Until webhookSecretsFromOrgConfig
// learned to resolve the org from a provider event envelope, per-org secrets
// were never consulted at all and at most one organizer could have worked.
//
// Prerequisites: DATABASE_URL against a migrated database (head >= 0103).
//
// Run with:
//
//	go test -tags integration ./apps/backend/internal/platform/httpserver/ \
//	    -run TestHostedCheckout
package httpserver

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
)

const hostedTicketsBaseURL = "https://tickets.arena-integration.test"

// ─────────────────────────────────────────────────────────────────────────────
// Stub Stripe
// ─────────────────────────────────────────────────────────────────────────────

// stubStripe answers POST /v1/checkout/sessions with a fresh cs_… session per
// call and records the form it was sent, so a test can assert the wire shape
// the buyer's payment actually depended on.
//
// PAY-03 added the refund side (refund_engine_integration_test.go): POST
// /v1/refunds answers with refundHandler when set, and GET
// /v1/checkout/sessions/{id} reads a session back with the pi_… behind it.
type stubStripe struct {
	server   *httptest.Server
	sessions []url.Values

	// refundHandler answers POST /v1/refunds; nil answers 404.
	refundHandler http.HandlerFunc
	// sessionPI is the payment_intent GET /v1/checkout/sessions/{id}
	// reports; empty answers 404.
	sessionPI string
	// pages answers GET /v1/checkout/sessions/{id} of a hosted session, by
	// id (setPage); "" answers 500, an id not in the map goes on below.
	pages map[string]string

	// refundObjects answers GET /v1/refunds/{id}: refund id -> JSON body;
	// an id not in the map is 404, a body that is empty answers 500.
	refundMu      sync.Mutex
	refundObjects map[string]string
	// refundReadKeys records the bearer key each GET /v1/refunds/{id} used.
	refundReadKeys map[string]string
	// expiredSessions records every POST /v1/checkout/sessions/{id}/expire.
	expiredSessions []string

	// elements holds every ui_mode=elements session (spec 65), by id: it is
	// read back by GET /v1/checkout/sessions/{id} and refuses /expire once
	// it is no longer open, as Stripe does.
	elements map[string]*stubElementsSession
	// elementsVersions records the Stripe-Version of every elements call.
	elementsVersions []string
	// elementsReads counts GET /v1/checkout/sessions/{id} of embedded sessions.
	elementsReads int
	// failHostedCreates makes the next N hosted (non-elements) session
	// creations answer 500, as a Stripe outage would.
	failHostedCreates int
	// failElementsCreates makes the next N embedded (ui_mode=elements)
	// session creations answer 400, as a Stripe refusal would.
	failElementsCreates int
	// onHostedCreate, when set, runs after a hosted (non-elements) session
	// is created and before Stripe answers, with the new session id: a test
	// makes something happen "while the page is being created".
	onHostedCreate func(id string)
}

// failNextElementsCreates makes the next n embedded session creations fail.
func (s *stubStripe) failNextElementsCreates(n int) {
	s.refundMu.Lock()
	defer s.refundMu.Unlock()
	s.failElementsCreates = n
}

// failNextHostedCreates makes the next n hosted session creations fail.
func (s *stubStripe) failNextHostedCreates(n int) {
	s.refundMu.Lock()
	defer s.refundMu.Unlock()
	s.failHostedCreates = n
}

// embeddedReads is how many times an embedded session was read back.
func (s *stubStripe) embeddedReads() int {
	s.refundMu.Lock()
	defer s.refundMu.Unlock()
	return s.elementsReads
}

// stubElementsSession is the stub's state of one embedded session.
type stubElementsSession struct {
	status, paymentStatus, secret string
}

// markElements sets an embedded session's status ("complete" + "paid" for a
// paid one, "open" for one a payment is being processed on).
func (s *stubStripe) markElements(id, status, paymentStatus string) {
	s.refundMu.Lock()
	defer s.refundMu.Unlock()
	if e := s.elements[id]; e != nil {
		e.status, e.paymentStatus = status, paymentStatus
	}
}

// elementsSession returns a copy of the stub's state of an embedded session.
func (s *stubStripe) elementsSession(id string) (stubElementsSession, bool) {
	s.refundMu.Lock()
	defer s.refundMu.Unlock()
	e, ok := s.elements[id]
	if !ok {
		return stubElementsSession{}, false
	}
	return *e, true
}

// expired is the list of checkout sessions the server asked Stripe to close.
func (s *stubStripe) expired() []string {
	s.refundMu.Lock()
	defer s.refundMu.Unlock()
	return append([]string(nil), s.expiredSessions...)
}

// refundReadKey is the API key the last read of refund id was made with.
func (s *stubStripe) refundReadKey(id string) string {
	s.refundMu.Lock()
	defer s.refundMu.Unlock()
	return s.refundReadKeys[id]
}

// setRefund registers the refund object GET /v1/refunds/{id} reports.
func (s *stubStripe) setRefund(id, status string, amount int, currency, paymentIntent string) {
	s.refundMu.Lock()
	defer s.refundMu.Unlock()
	if s.refundObjects == nil {
		s.refundObjects = map[string]string{}
	}
	s.refundObjects[id] = fmt.Sprintf(`{"id":%q,"object":"refund","status":%q,"amount":%d,"currency":%q,"payment_intent":%q}`,
		id, status, amount, currency, paymentIntent)
}

// setPage says what a read of the hosted session id answers: "open",
// "expired", "paid", "paid_unnamed" (without its amount), "processing" or
// "down".
func (s *stubStripe) setPage(id, state string) {
	c, _ := stubSessionCharges.Load(id)
	charge, _ := c.(stubCharge)
	total := fmt.Sprintf(`,"amount_total":%d,"currency":%q`, charge.amount, charge.currency)
	body := map[string]string{
		"open":         `{"id":%q,"status":"open","payment_status":"unpaid"}`,
		"expired":      `{"id":%q,"status":"expired","payment_status":"unpaid"}`,
		"processing":   `{"id":%q,"status":"complete","payment_status":"unpaid","payment_intent":{"id":"pi_read","status":"processing"}}`,
		"paid":         `{"id":%q,"status":"complete","payment_status":"paid","payment_intent":{"id":"pi_` + id + `","status":"succeeded"}` + total + `}`,
		"paid_unnamed": `{"id":%q,"status":"complete","payment_status":"paid","payment_intent":{"id":"pi_` + id + `","status":"succeeded"}}`,
	}[state]
	if body != "" {
		body = fmt.Sprintf(body, id)
	}
	s.refundMu.Lock()
	defer s.refundMu.Unlock()
	if s.pages == nil {
		s.pages = map[string]string{}
	}
	s.pages[id] = body
}

// page is the answer set with setPage for a GET path.
func (s *stubStripe) page(path string) (string, bool) {
	s.refundMu.Lock()
	defer s.refundMu.Unlock()
	body, ok := s.pages[path[strings.LastIndex(path, "/")+1:]]
	return body, ok
}

func newStubStripe(t *testing.T) *stubStripe {
	t.Helper()
	s := &stubStripe{}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body, ok := s.page(r.URL.Path); ok && r.Method == http.MethodGet {
			if body == "" {
				w.WriteHeader(http.StatusInternalServerError)
			}
			_, _ = fmt.Fprint(w, body)
			return
		}
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/expire") && strings.Contains(r.URL.Path, "/checkout/sessions/"):
			id := strings.TrimSuffix(r.URL.Path, "/expire")
			id = id[strings.LastIndex(id, "/")+1:]
			s.refundMu.Lock()
			s.expiredSessions = append(s.expiredSessions, id)
			if e := s.elements[id]; e != nil {
				s.elementsVersions = append(s.elementsVersions, r.Header.Get("Stripe-Version"))
				if e.status != "open" {
					s.refundMu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = fmt.Fprint(w, `{"error":{"type":"invalid_request_error","message":"Only Checkout Sessions with a status in [\"open\"] can be expired."}}`)
					return
				}
				e.status = "expired"
			}
			s.refundMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"id":%q,"status":"expired"}`, id)
			return
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/refunds") && s.refundHandler != nil:
			s.refundHandler(w, r)
			return
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/refunds/"):
			id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			s.refundMu.Lock()
			body, ok := s.refundObjects[id]
			if s.refundReadKeys == nil {
				s.refundReadKeys = map[string]string{}
			}
			s.refundReadKeys[id] = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			s.refundMu.Unlock()
			switch {
			case !ok:
				w.WriteHeader(http.StatusNotFound)
			case body == "":
				w.WriteHeader(http.StatusInternalServerError)
			default:
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, body)
			}
			return
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/checkout/sessions/") && s.isElements(r.URL.Path):
			id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			s.refundMu.Lock()
			e := *s.elements[id]
			s.elementsReads++
			s.elementsVersions = append(s.elementsVersions, r.Header.Get("Stripe-Version"))
			s.refundMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"id":%q,"object":"checkout.session","ui_mode":"elements","status":%q,"payment_status":%q,"client_secret":%q}`,
				id, e.status, e.paymentStatus, e.secret)
			return
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/checkout/sessions/") && s.sessionPI != "":
			id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"id":%q,"payment_intent":%q}`, id, s.sessionPI)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/checkout/sessions") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		form, err := url.ParseQuery(string(raw))
		if err != nil {
			t.Errorf("stub stripe: body is not form-encoded: %v", err)
		}
		if form.Get("ui_mode") != "elements" {
			s.refundMu.Lock()
			fail := s.failHostedCreates > 0
			if fail {
				s.failHostedCreates--
			}
			s.refundMu.Unlock()
			if fail {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = fmt.Fprint(w, `{"error":{"type":"api_error","message":"stub outage"}}`)
				return
			}
		}
		if form.Get("ui_mode") == "elements" {
			s.refundMu.Lock()
			fail := s.failElementsCreates > 0
			if fail {
				s.failElementsCreates--
			}
			s.refundMu.Unlock()
			if fail {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprint(w, `{"error":{"type":"invalid_request_error","message":"stub refusal"}}`)
				return
			}
		}
		s.sessions = append(s.sessions, form)
		id := "cs_test_" + strings.ReplaceAll(uuid.New().String(), "-", "")[:20]
		amount, _ := strconv.ParseInt(form.Get("line_items[0][price_data][unit_amount]"), 10, 64)
		qty, _ := strconv.ParseInt(form.Get("line_items[0][quantity]"), 10, 64)
		stubSessionCharges.Store(id, stubCharge{amount: amount * qty, currency: form.Get("line_items[0][price_data][currency]")})
		w.Header().Set("Content-Type", "application/json")
		if form.Get("ui_mode") == "elements" {
			secret := id + "_secret_" + strings.ReplaceAll(uuid.New().String(), "-", "")[:12]
			s.refundMu.Lock()
			if s.elements == nil {
				s.elements = map[string]*stubElementsSession{}
			}
			s.elements[id] = &stubElementsSession{status: "open", paymentStatus: "unpaid", secret: secret}
			s.elementsVersions = append(s.elementsVersions, r.Header.Get("Stripe-Version"))
			s.refundMu.Unlock()
			_, _ = fmt.Fprintf(w, `{"id":%q,"object":"checkout.session","ui_mode":"elements","url":null,"client_secret":%q,"status":"open","payment_status":"unpaid","payment_intent":null,"expires_at":%d}`,
				id, secret, time.Now().Add(31*time.Minute).Unix())
			return
		}
		if s.onHostedCreate != nil {
			s.onHostedCreate(id)
		}
		_, _ = fmt.Fprintf(w, `{"id":%q,"url":"https://checkout.stripe.test/c/pay/%s","payment_intent":null,"expires_at":%d}`,
			id, id, time.Now().Add(31*time.Minute).Unix())
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *stubStripe) baseURL() string { return s.server.URL + "/v1" }

// isElements reports whether a GET path names an embedded session the stub created.
func (s *stubStripe) isElements(path string) bool {
	id := path[strings.LastIndex(path, "/")+1:]
	s.refundMu.Lock()
	defer s.refundMu.Unlock()
	_, ok := s.elements[id]
	return ok
}

func (s *stubStripe) lastForm(t *testing.T) url.Values {
	t.Helper()
	if len(s.sessions) == 0 {
		t.Fatal("stub stripe received no checkout-session requests")
	}
	return s.sessions[len(s.sessions)-1]
}

// buildHostedCheckoutServer wires a real Server with the stub Stripe endpoint
// and a configured tickets base URL, so checkout/start can complete without
// reaching the internet.
func buildHostedCheckoutServer(t *testing.T, pool *pgxpool.Pool, stripeBase string, tweak ...func(*config.Config)) *Server {
	t.Helper()
	cfg := &config.Config{
		AppEnv:               config.EnvDevelopment,
		AppName:              "test",
		AppVersion:           "0.0.0-dev",
		RequestTimeout:       10 * time.Second,
		BodyLimitBytes:       1 << 20,
		JWTSecretStub:        "integration-test-secret",
		DefaultLocale:        "en",
		ActiveLocales:        []string{"en"},
		CORSAllowedOrigins:   []string{hostedTicketsBaseURL},
		PublicTicketsBaseURL: hostedTicketsBaseURL,
		// Deliberately shorter than production so the assertions on the
		// hold expiry are unambiguous, but still above Stripe's own
		// 30-minute floor for a Checkout Session expiry.
		WidgetPaymentWindowSeconds: 1860,
		WidgetPaymentGraceSeconds:  120,
	}
	for _, fn := range tweak {
		fn(cfg)
	}
	return New(Options{
		Config:  cfg,
		Pool:    pool,
		PgxPool: pool,
		// Without this the ticket-delivery enqueue silently no-ops
		// (delivery_enqueue.go returns early when workerPool is nil), so a
		// test asserting on ticket.deliver jobs would pass on an empty table.
		WorkerPool:       pool,
		StripeAPIBaseURL: stripeBase,
	})
}

// signStripe builds the real Stripe-Signature header Stripe sends:
// "t=<unix>,v1=<hex HMAC-SHA256 of '<t>.<raw body>'>".
func signStripe(secret string, body []byte) string {
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "." + string(body)))
	return "t=" + ts + ",v1=" + hex.EncodeToString(mac.Sum(nil))
}

// enableStripeForChannel makes an existing fixture's sales channel able to
// take money: it points the channel at the stripe provider and gives the org
// its own (stub-backed) Stripe credentials.
//
// Since the hosted-checkout flow landed, a checkout/start for a cart with a
// total above zero is only confirmed when a real hosted payment page can be
// created for it — the endpoint no longer hands out a dead redirect_url. Any
// pre-existing integration test that drives a PAID public checkout therefore
// needs this.
//
// It returns its own teardown, which the caller must defer AFTER the
// fixture's (defers are LIFO, so it then runs BEFORE the fixture deletes the
// organization this row references):
//
//	f := newSomeFixture(...)
//	defer f.cleanup()
//	defer enableStripeForChannel(t, ctx, pool, f.orgID, f.channelID)()
func enableStripeForChannel(t *testing.T, ctx context.Context, pool *pgxpool.Pool, orgID, channelID uuid.UUID) func() {
	t.Helper()
	if _, err := pool.Exec(ctx,
		`UPDATE sales_channels SET provider = 'stripe' WHERE id = $1`, channelID); err != nil {
		t.Fatalf("enableStripeForChannel: set provider: %v", err)
	}
	secrets := fmt.Sprintf(`{"api_key":"sk_test_%s","webhook_secret":""}`, orgID.String()[:8])
	if _, err := pool.Exec(ctx,
		`INSERT INTO payment_provider_configs (org_id, provider, mode, secrets, status, is_active)
		 VALUES ($1, 'stripe', 'test', $2::jsonb, 'configured', true)`, orgID, secrets); err != nil {
		t.Fatalf("enableStripeForChannel: insert payment config: %v", err)
	}
	return func() {
		if _, err := pool.Exec(context.Background(),
			`DELETE FROM payment_provider_configs WHERE org_id = $1`, orgID); err != nil {
			t.Logf("enableStripeForChannel cleanup: %v", err)
		}
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Fixture
// ─────────────────────────────────────────────────────────────────────────────

// hostedOrgFixture is one organizer: their own org, event, GA session, sales
// channel on provider 'stripe', feed token — and critically their OWN Stripe
// api_key and webhook signing secret in payment_provider_configs.
type hostedOrgFixture struct {
	t             *testing.T
	pool          *pgxpool.Pool
	orgID         uuid.UUID
	venueID       uuid.UUID
	eventID       uuid.UUID
	sessionID     uuid.UUID
	tierID        uuid.UUID
	channelID     uuid.UUID
	tokenID       uuid.UUID
	configID      uuid.UUID
	feedToken     string
	webhookSecret string
	buyerMail     string
	buyerPhone    string
}

func newHostedOrgFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, label string) *hostedOrgFixture {
	t.Helper()
	f := &hostedOrgFixture{
		t: t, pool: pool,
		orgID:     uuid.New(),
		venueID:   uuid.New(),
		eventID:   uuid.New(),
		sessionID: uuid.New(),
		tierID:    uuid.New(),
		channelID: uuid.New(),
		tokenID:   uuid.New(),
		configID:  uuid.New(),
	}
	// Every globally-unique literal is derived from a per-run UUID:
	// customer_identities_strong_uq and payment_intents_provider_payment_id
	// are BOTH global indexes, so a fixed literal collides with leftovers
	// from an interrupted earlier run against the shared dev stand.
	suffix := f.orgID.String()[:8]
	f.feedToken = "hoco-" + label + "-" + suffix
	f.webhookSecret = "whsec_hoco_" + label + "_" + suffix
	f.buyerMail = fmt.Sprintf("hoco-%s-%s@arena-integration.test", label, suffix)
	f.buyerPhone = fmt.Sprintf("+3632%07d", time.Now().UnixNano()%10_000_000)

	secrets := fmt.Sprintf(`{"api_key":"sk_test_%s","webhook_secret":%q}`, suffix, f.webhookSecret)

	steps := []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO organizations (id, name, slug, kyb_status) VALUES ($1, $2, $3, 'verified')`,
			[]any{f.orgID, "HOCO Org " + suffix, "hoco-" + suffix}},
		{`INSERT INTO venues (id, org_id, name, timezone) VALUES ($1, $2, $3, 'Europe/Prague')`,
			[]any{f.venueID, f.orgID, "HOCO Venue " + suffix}},
		{`INSERT INTO events (id, org_id, name, status, visibility)
		  VALUES ($1, $2, $3, 'published', 'public')`,
			[]any{f.eventID, f.orgID, "HOCO Event " + suffix}},
		{`INSERT INTO sessions (id, event_id, venue_id, start_at, end_at,
		    capacity_total, status, admission_mode, currency, currency_source)
		  VALUES ($1, $2, $3, now() + interval '30 days',
		    now() + interval '30 days 2 hours', 100, 'scheduled',
		    'general_admission', 'EUR', 'override')`,
			[]any{f.sessionID, f.eventID, f.venueID}},
		{`INSERT INTO ticket_tiers
		    (id, session_id, name, pricing_mode, price_amount, currency, sort_order)
		  VALUES ($1, $2, 'HOCO Tier', 'fixed', 2500, 'EUR', 0)`,
			[]any{f.tierID, f.sessionID}},
		{`INSERT INTO inventory_ledger (session_id, tier_id, capacity_total)
		  VALUES ($1, NULL, 100)`,
			[]any{f.sessionID}},
		// provider = 'stripe' is what makes checkout/start route here.
		{`INSERT INTO sales_channels (id, org_id, name, provider, fee_percent, collect_name, collect_phone)
		  VALUES ($1, $2, $3, 'stripe', 1.25, true, true)`,
			[]any{f.channelID, f.orgID, "HOCO Channel " + suffix}},
		{`INSERT INTO agent_feed_tokens (id, token, sales_channel_id, label, is_active)
		  VALUES ($1, $2, $3, 'hoco', true)`,
			[]any{f.tokenID, f.feedToken, f.channelID}},
		{`INSERT INTO event_publications (event_id, feed_token_id) VALUES ($1, $2)`,
			[]any{f.eventID, f.tokenID}},
		// THE point of this wave: the organizer's own Stripe account.
		{`INSERT INTO payment_provider_configs
		    (id, org_id, provider, mode, secrets, status, is_active)
		  VALUES ($1, $2, 'stripe', 'test', $3::jsonb, 'configured', true)`,
			[]any{f.configID, f.orgID, secrets}},
	}
	for i, s := range steps {
		if _, err := pool.Exec(ctx, s.sql, s.args...); err != nil {
			f.cleanup()
			t.Fatalf("hostedOrgFixture(%s) step %d failed: %v", label, i, err)
		}
	}

	// Migration 0101: a GA place belongs to its CATEGORY. A NULL-tier pool
	// unit is unsellable and the session would answer "sold out".
	if _, err := gen.New(pool).InsertGAUnits(ctx, f.sessionID, "ga|t1", 0, &f.tierID, 5); err != nil {
		f.cleanup()
		t.Fatalf("hostedOrgFixture(%s) InsertGAUnits: %v", label, err)
	}
	return f
}

// cleanup sweeps every session of the fixture's event, so a test may add
// sessions of its own (the per-buyer promo race uses a second date).
func (f *hostedOrgFixture) cleanup() {
	ctx := context.Background()
	stmts := []struct {
		sql string
		arg any
	}{
		{`UPDATE order_items SET ticket_id = NULL
		   WHERE order_id IN (SELECT id FROM orders WHERE org_id = $1)`, f.orgID},
		{`UPDATE tickets SET order_id = NULL WHERE session_id IN (SELECT id FROM sessions WHERE event_id = $1)`, f.eventID},
		{`DELETE FROM barcodes WHERE ticket_id IN (SELECT id FROM tickets WHERE session_id IN (SELECT id FROM sessions WHERE event_id = $1))`, f.eventID},
		{`DELETE FROM delivery_jobs WHERE ticket_id IN (SELECT id FROM tickets WHERE session_id IN (SELECT id FROM sessions WHERE event_id = $1))`, f.eventID},
		{`DELETE FROM ticket_credentials WHERE ticket_id IN (SELECT id FROM tickets WHERE session_id IN (SELECT id FROM sessions WHERE event_id = $1))`, f.eventID},
		// ticket.deliver jobs are keyed by payload->>'ticket_id', so they must
		// go BEFORE the tickets they name or nothing can find them again.
		{`DELETE FROM worker_jobs WHERE payload->>'ticket_id' IN
		   (SELECT id::text FROM tickets WHERE session_id IN (SELECT id FROM sessions WHERE event_id = $1))`, f.eventID},
		{`DELETE FROM tickets WHERE session_id IN (SELECT id FROM sessions WHERE event_id = $1)`, f.eventID},
		{`DELETE FROM outbox_events WHERE aggregate_id IN (SELECT id::text FROM orders WHERE org_id = $1)`, f.orgID},
		{`DELETE FROM order_events WHERE order_id IN (SELECT id FROM orders WHERE org_id = $1)`, f.orgID},
		{`DELETE FROM order_items WHERE order_id IN (SELECT id FROM orders WHERE org_id = $1)`, f.orgID},
		{`DELETE FROM payment_intent_events WHERE payment_intent_id IN
		   (SELECT id FROM payment_intents WHERE org_id = $1)`, f.orgID},
		{`DELETE FROM worker_jobs WHERE job_type = 'payment.receipt_archive' AND payload->>'payment_intent_id' IN
		   (SELECT id::text FROM payment_intents WHERE org_id = $1)`, f.orgID},
		{`DELETE FROM payment_intents WHERE org_id = $1`, f.orgID},
		{`DELETE FROM media_objects WHERE org_id = $1 AND owner_type = 'payment_receipt'`, f.orgID},
		{`DELETE FROM orders WHERE org_id = $1`, f.orgID},
		// worker_jobs rows are keyed only by their JSON payload — no FK — so
		// they MUST be swept BEFORE their parents are deleted, or they leak
		// into any other integration test that drains worker_jobs generically
		// and then dies with "no handler for job type checkout.issue_tickets"
		// (AGENTS.md).
		{`DELETE FROM worker_jobs WHERE payload->>'checkout_session_id' IN
		   (SELECT id::text FROM checkout_sessions WHERE org_id = $1)`, f.orgID},
		{`DELETE FROM worker_jobs WHERE payload->>'reservation_id' IN
		   (SELECT id::text FROM reservations WHERE session_id IN (SELECT id FROM sessions WHERE event_id = $1))`, f.eventID},
		// P2: a buyer consent references its checkout session.
		{`DELETE FROM checkout_consents WHERE org_id = $1`, f.orgID},
		// P3a: the terms renderings a consent names (they reference the org).
		{`DELETE FROM legal_renderings WHERE org_id = $1`, f.orgID},
		{`DELETE FROM checkout_sessions WHERE org_id = $1`, f.orgID},
		{`DELETE FROM reservation_ga_items WHERE reservation_id IN (SELECT id FROM reservations WHERE session_id IN (SELECT id FROM sessions WHERE event_id = $1))`, f.eventID},
		{`DELETE FROM reservation_seats WHERE reservation_id IN (SELECT id FROM reservations WHERE session_id IN (SELECT id FROM sessions WHERE event_id = $1))`, f.eventID},
		{`DELETE FROM session_seats WHERE session_id IN (SELECT id FROM sessions WHERE event_id = $1)`, f.eventID},
		{`DELETE FROM reservations WHERE session_id IN (SELECT id FROM sessions WHERE event_id = $1)`, f.eventID},
		{`DELETE FROM inventory_ledger WHERE session_id IN (SELECT id FROM sessions WHERE event_id = $1)`, f.eventID},
		{`DELETE FROM ticket_tiers WHERE session_id IN (SELECT id FROM sessions WHERE event_id = $1)`, f.eventID},
		{`DELETE FROM event_publications WHERE event_id = $1`, f.eventID},
		{`DELETE FROM agent_feed_tokens WHERE id = $1`, f.tokenID},
		{`DELETE FROM sessions WHERE event_id = $1`, f.eventID},
		{`DELETE FROM payment_provider_configs WHERE org_id = $1`, f.orgID},
		{`DELETE FROM sales_channels WHERE id = $1`, f.channelID},
		{`DELETE FROM events WHERE id = $1`, f.eventID},
		{`DELETE FROM venues WHERE id = $1`, f.venueID},
		{`DELETE FROM customer_org_links WHERE org_id = $1`, f.orgID},
		{`DELETE FROM organizations WHERE id = $1`, f.orgID},
		{`DELETE FROM customers WHERE id IN
		   (SELECT customer_id FROM customer_identities WHERE value_normalized = $1)`, f.buyerMail},
	}
	for _, s := range stmts {
		if _, err := f.pool.Exec(ctx, s.sql, s.arg); err != nil {
			f.t.Logf("hostedOrgFixture cleanup (%.60s): %v", s.sql, err)
		}
	}
}

// startCheckout drives the real public checkout/start endpoint.
func (f *hostedOrgFixture) startCheckout(t *testing.T, srv *Server, returnURL string) (code int, body []byte) {
	t.Helper()
	return f.startCheckoutWithLocale(t, srv, returnURL, "")
}

// startCheckoutWithLocale is the variant that states the buyer's language,
// as the widget now does.
func (f *hostedOrgFixture) startCheckoutWithLocale(t *testing.T, srv *Server, returnURL, locale string) (code int, body []byte) {
	t.Helper()
	payload := map[string]any{
		"session_id": f.sessionID.String(),
		"tier_id":    f.tierID.String(),
		"qty":        2,
		"buyer": map[string]any{
			"email": f.buyerMail,
			"name":  "Hosted Checkout Buyer",
			"phone": f.buyerPhone,
		},
		// Every paid sale needs the tick on the sale terms (spec 68 5.1).
		"consent": map[string]any{"accepted": true},
	}
	if returnURL != "" {
		payload["return_url"] = returnURL
	}
	if locale != "" {
		payload["locale"] = locale
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal checkout/start request: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost,
		"/v1/public/feeds/"+f.feedToken+"/checkout/start", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.router.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

type hostedStartResponse struct {
	CheckoutSession struct {
		ID    string `json:"id"`
		State string `json:"state"`
	} `json:"checkout_session"`
	RedirectURL   string `json:"redirect_url"`
	CheckoutToken string `json:"checkout_token"`
	ExpiresAt     string `json:"expires_at"`
}

// sessionCompletedEvent builds a genuine Stripe checkout.session.completed
// envelope for the given cs_ id.
// stubCharge is what a stub Stripe Checkout Session was created to charge.
type stubCharge struct {
	amount   int64
	currency string
}

// stubSessionCharges maps every cs_… the stub Stripe created to its charge,
// so a test's checkout.session.completed names what Stripe would have
// charged (amount_total and currency, which the server checks, D-01).
var stubSessionCharges sync.Map

func sessionCompletedEvent(sessionID, paymentIntentID, paymentStatus string) []byte {
	object := map[string]any{
		"id":             sessionID,
		"object":         "checkout.session",
		"payment_status": paymentStatus,
		"status":         "complete",
		"payment_intent": paymentIntentID,
	}
	if c, ok := stubSessionCharges.Load(sessionID); ok {
		object["amount_total"], object["currency"] = c.(stubCharge).amount, c.(stubCharge).currency
	}
	raw, _ := json.Marshal(map[string]any{
		"id":   "evt_hoco_" + uuid.New().String()[:12],
		"type": "checkout.session.completed",
		"data": map[string]any{"object": object},
	})
	return raw
}

func postSignedWebhook(t *testing.T, srv *Server, body []byte, secret string) (int, []byte) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/payment-intents/webhook", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Stripe-Signature", signStripe(secret, body))
	rec := httptest.NewRecorder()
	srv.router.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

// ─────────────────────────────────────────────────────────────────────────────
// Tests
// ─────────────────────────────────────────────────────────────────────────────

// TestHostedCheckout_StartCreatesStripeSessionAndWebhookPaysTheOrder is the
// whole widget purchase, through the real router and real handlers, with only
// Stripe itself stubbed.
func TestHostedCheckout_StartCreatesStripeSessionAndWebhookPaysTheOrder(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()

	f := newHostedOrgFixture(t, ctx, pool, "a")
	defer f.cleanup()

	stripe := newStubStripe(t)
	srv := buildHostedCheckoutServer(t, pool, stripe.baseURL())
	q := gen.New(pool)

	// ── 1. checkout/start → a real hosted page ───────────────────────────────
	returnURL := hostedTicketsBaseURL + "/shows/summer"
	code, body := f.startCheckout(t, srv, returnURL)
	if code != http.StatusCreated {
		t.Fatalf("checkout/start = %d, want 201; body: %s", code, body)
	}
	var start hostedStartResponse
	if err := json.Unmarshal(body, &start); err != nil {
		t.Fatalf("decode checkout/start response: %v (body: %s)", err, body)
	}
	if !strings.HasPrefix(start.RedirectURL, "https://checkout.stripe.test/") {
		t.Fatalf("redirect_url = %q; want the provider-hosted page, not a dead internal path", start.RedirectURL)
	}
	csID, err := uuid.Parse(start.CheckoutSession.ID)
	if err != nil {
		t.Fatalf("checkout_session.id is not a UUID: %v", err)
	}

	// ── 2. The Stripe request carried what the buyer's payment depends on ────
	form := stripe.lastForm(t)
	cs, err := q.GetCheckoutSessionByID(ctx, csID)
	if err != nil {
		t.Fatalf("GetCheckoutSessionByID: %v", err)
	}
	if cs.Total == nil {
		t.Fatal("checkout session has no pricing snapshot")
	}
	// The fixture channel charges 1.25 %: the service charge is the
	// CHANNEL's fee_percent (channelPricingRules), floored in minor units,
	// and the total the buyer pays is the tickets plus that charge — until
	// 2026-09-29 the widget priced with the process-wide (unset) rate and
	// every channel fee was silently 0 on the hosted page.
	if cs.Subtotal == nil || cs.PlatformFee == nil {
		t.Fatalf("checkout session pricing snapshot incomplete: %+v", cs)
	}
	if wantFee := *cs.Subtotal * 125 / 10_000; *cs.PlatformFee != wantFee || *cs.Total != *cs.Subtotal+wantFee {
		t.Errorf("pricing = subtotal %d, platform_fee %d, total %d; want fee %d = 1.25 %% of the subtotal and total = subtotal + fee",
			*cs.Subtotal, *cs.PlatformFee, *cs.Total, wantFee)
	}
	if got, want := form.Get("line_items[0][price_data][unit_amount]"), strconv.FormatInt(*cs.Total, 10); got != want {
		t.Errorf("stripe unit_amount = %q; want the platform-computed total %q", got, want)
	}
	if got := form.Get("line_items[0][price_data][currency]"); got != "eur" {
		t.Errorf("stripe currency = %q; want eur", got)
	}
	if got := form.Get("client_reference_id"); got != csID.String() {
		t.Errorf("stripe client_reference_id = %q; want the arena checkout session id %q", got, csID)
	}
	if got := form.Get("customer_email"); got != f.buyerMail {
		t.Errorf("stripe customer_email = %q; want %q", got, f.buyerMail)
	}
	// Both return URLs carry arena's checkout_token on the buyer's own page,
	// so whichever way they come back the widget resumes this order.
	wantReturn := returnURL + "?checkout_token=" + start.CheckoutToken
	if got := form.Get("success_url"); got != wantReturn {
		t.Errorf("stripe success_url = %q; want %q", got, wantReturn)
	}
	if got := form.Get("cancel_url"); got != wantReturn {
		t.Errorf("stripe cancel_url = %q; want %q", got, wantReturn)
	}
	if got := form.Get("metadata[arena_checkout_session_id]"); got != csID.String() {
		t.Errorf("stripe metadata[arena_checkout_session_id] = %q; want %q", got, csID)
	}
	if got := form.Get("metadata[arena_order_id]"); got == "" {
		t.Error("stripe metadata[arena_order_id] is empty; a dispute could not be traced to an order")
	}

	// ── 3. The payment window: Stripe dies BEFORE arena releases the seats ───
	stripeExpiry, err := strconv.ParseInt(form.Get("expires_at"), 10, 64)
	if err != nil {
		t.Fatalf("stripe expires_at is not a unix timestamp: %v", err)
	}
	if stripeExpiry < time.Now().Add(30*time.Minute).Unix() {
		t.Errorf("stripe expires_at is less than 30 minutes out; Stripe refuses such a session")
	}
	holdExpiry, err := time.Parse(time.RFC3339, start.ExpiresAt)
	if err != nil {
		t.Fatalf("expires_at is not RFC3339: %v", err)
	}
	if !holdExpiry.After(time.Unix(stripeExpiry, 0)) {
		t.Errorf("hold expires_at %s is not AFTER the Stripe session expiry %s; a buyer could pay for released seats",
			holdExpiry, time.Unix(stripeExpiry, 0))
	}
	reservation, err := q.GetReservationByID(ctx, cs.ReservationID)
	if err != nil {
		t.Fatalf("GetReservationByID: %v", err)
	}
	if reservation.ExpiresAt.Unix() != holdExpiry.Unix() {
		t.Errorf("reservations.expires_at = %s; want it equal to the returned expires_at %s",
			reservation.ExpiresAt, holdExpiry)
	}
	order, err := q.GetOrderByCheckoutSession(ctx, csID)
	if err != nil {
		t.Fatalf("GetOrderByCheckoutSession: %v", err)
	}
	if order.ExpiresAt == nil || order.ExpiresAt.Unix() != reservation.ExpiresAt.Unix() {
		t.Errorf("orders.expires_at = %v; want it copied from the reservation %s", order.ExpiresAt, reservation.ExpiresAt)
	}

	// ── 4. The payment_intents row is keyed by the cs_ id ────────────────────
	intents, err := q.ListPaymentIntentsByCheckout(ctx, csID)
	if err != nil {
		t.Fatalf("ListPaymentIntentsByCheckout: %v", err)
	}
	if len(intents) != 1 {
		t.Fatalf("payment_intents for this checkout = %d, want exactly 1", len(intents))
	}
	pi := intents[0]
	if pi.ProviderPaymentID == nil || !strings.HasPrefix(*pi.ProviderPaymentID, "cs_") {
		t.Fatalf("provider_payment_id = %v; want the cs_ hosted session id, which is what the webhook is keyed by", pi.ProviderPaymentID)
	}
	if pi.State != "created" {
		t.Errorf("payment_intents.state = %q; want created", pi.State)
	}
	if pi.HostedCheckoutURL == nil || *pi.HostedCheckoutURL != start.RedirectURL {
		t.Errorf("hosted_checkout_url = %v; want the redirect url %q", pi.HostedCheckoutURL, start.RedirectURL)
	}
	if pi.Amount != *cs.Total {
		t.Errorf("payment_intents.amount = %d; want the checkout total %d", pi.Amount, *cs.Total)
	}

	// ── 5. Still pending, and the buyer can get back to the payment page ─────
	status := f.getStatus(t, srv, start.CheckoutToken)
	if status.Status != "pending" {
		t.Errorf("status before payment = %q; want pending", status.Status)
	}
	if status.PaymentURL == nil || *status.PaymentURL != start.RedirectURL {
		t.Errorf("payment_url = %v; want the hosted page %q so a buyer who bounced can return",
			status.PaymentURL, start.RedirectURL)
	}

	// ── 6. An UNPAID checkout.session.completed must change nothing ──────────
	sessionID := *pi.ProviderPaymentID
	unpaid := sessionCompletedEvent(sessionID, "pi_hoco_unpaid", "unpaid")
	code, body = postSignedWebhook(t, srv, unpaid, f.webhookSecret)
	if code != http.StatusOK {
		t.Fatalf("unpaid webhook = %d, want 200; body: %s", code, body)
	}
	var unpaidResp map[string]any
	_ = json.Unmarshal(body, &unpaidResp)
	if processed, _ := unpaidResp["processed"].(bool); processed {
		t.Fatalf("an unpaid checkout.session.completed was PROCESSED; tickets would ship for money that never settled. body: %s", body)
	}
	if after, err := q.GetPaymentIntentByProviderID(ctx, sessionID); err == nil && after.State != "created" {
		t.Errorf("payment intent advanced to %q on an unpaid session", after.State)
	}

	// ── 7. The real thing: a PAID session, signed with the ORG's secret ──────
	chargeRef := "pi_hoco_" + uuid.New().String()[:12]
	paid := sessionCompletedEvent(sessionID, chargeRef, "paid")
	code, body = postSignedWebhook(t, srv, paid, f.webhookSecret)
	if code != http.StatusOK {
		t.Fatalf("paid webhook = %d, want 200; body: %s", code, body)
	}
	var paidResp map[string]any
	if err := json.Unmarshal(body, &paidResp); err != nil {
		t.Fatalf("decode webhook response: %v (body: %s)", err, body)
	}
	if processed, _ := paidResp["processed"].(bool); !processed {
		t.Fatalf("paid webhook processed = %v, want true; body: %s", paidResp["processed"], body)
	}
	if completed, _ := paidResp["checkout_completed"].(bool); !completed {
		t.Fatalf("paid webhook checkout_completed = %v, want true; body: %s", paidResp["checkout_completed"], body)
	}

	// ── 8. The pi_ was learned and stored for refunds ────────────────────────
	piAfter, err := q.GetPaymentIntentByProviderID(ctx, sessionID)
	if err != nil {
		t.Fatalf("GetPaymentIntentByProviderID after payment: %v", err)
	}
	if piAfter.State != "succeeded" {
		t.Errorf("payment_intents.state = %q; want succeeded", piAfter.State)
	}
	if piAfter.ProviderChargeRef == nil || *piAfter.ProviderChargeRef != chargeRef {
		t.Errorf("provider_charge_ref = %v; want %q — a refund cannot be driven through the cs_ id",
			piAfter.ProviderChargeRef, chargeRef)
	}

	// ── 9. Checkout completed, order paid, tickets enqueued ──────────────────
	csAfter, err := q.GetCheckoutSessionByID(ctx, csID)
	if err != nil {
		t.Fatalf("GetCheckoutSessionByID after payment: %v", err)
	}
	if csAfter.State != "completed" {
		t.Fatalf("checkout_sessions.state = %q; want completed", csAfter.State)
	}
	orderAfter, err := q.GetOrderByCheckoutSession(ctx, csID)
	if err != nil {
		t.Fatalf("GetOrderByCheckoutSession after payment: %v", err)
	}
	if orderAfter.Status != "paid" {
		t.Errorf("orders.status = %q; want paid", orderAfter.Status)
	}

	var issueJobs int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM worker_jobs
		  WHERE job_type = 'checkout.issue_tickets'
		    AND payload->>'checkout_session_id' = $1`, csID.String()).Scan(&issueJobs); err != nil {
		t.Fatalf("count checkout.issue_tickets jobs: %v", err)
	}
	if issueJobs != 1 {
		t.Errorf("checkout.issue_tickets jobs = %d; want exactly 1", issueJobs)
	}

	// ── 10. The public status the widget polls now says paid, and stops
	//        offering a payment page for an order that is already settled ─────
	statusAfter := f.getStatus(t, srv, start.CheckoutToken)
	if statusAfter.Status != "paid" {
		t.Errorf("public status after payment = %q; want paid", statusAfter.Status)
	}
	if statusAfter.PaymentURL != nil {
		t.Errorf("payment_url = %q on a PAID order; it must be omitted", *statusAfter.PaymentURL)
	}
	// The success screen names the order by the number the ticket e-mail
	// and the PDF print, never by a piece of a UUID.
	if statusAfter.OrderNumber == nil || *statusAfter.OrderNumber != orderAfter.SystemID {
		t.Errorf("order_number = %v; want orders.system_id %d", statusAfter.OrderNumber, orderAfter.SystemID)
	}
}

// TestHostedCheckout_TwoOrgsUseTheirOwnWebhookSecrets is the launch-blocking
// case: two organizers, two separate Stripe accounts, two signing secrets.
//
// Until webhookSecretsFromOrgConfig learned to resolve the org from a real
// provider event envelope (which carries none of arena's own ids), the
// per-org secrets were never consulted for a genuine Stripe webhook at all.
func TestHostedCheckout_TwoOrgsUseTheirOwnWebhookSecrets(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()

	orgA := newHostedOrgFixture(t, ctx, pool, "x")
	defer orgA.cleanup()
	orgB := newHostedOrgFixture(t, ctx, pool, "y")
	defer orgB.cleanup()

	if orgA.webhookSecret == orgB.webhookSecret {
		t.Fatal("fixture bug: the two orgs must have different webhook secrets")
	}

	stripe := newStubStripe(t)
	srv := buildHostedCheckoutServer(t, pool, stripe.baseURL())
	q := gen.New(pool)

	sessionFor := func(f *hostedOrgFixture) (csID uuid.UUID, providerID, token string) {
		t.Helper()
		code, body := f.startCheckout(t, srv, hostedTicketsBaseURL+"/shows")
		if code != http.StatusCreated {
			t.Fatalf("checkout/start = %d, want 201; body: %s", code, body)
		}
		var start hostedStartResponse
		if err := json.Unmarshal(body, &start); err != nil {
			t.Fatalf("decode checkout/start: %v", err)
		}
		id, err := uuid.Parse(start.CheckoutSession.ID)
		if err != nil {
			t.Fatalf("checkout_session.id is not a UUID: %v", err)
		}
		intents, err := q.ListPaymentIntentsByCheckout(ctx, id)
		if err != nil || len(intents) != 1 || intents[0].ProviderPaymentID == nil {
			t.Fatalf("expected exactly one payment intent with a provider id; got %v (err %v)", intents, err)
		}
		return id, *intents[0].ProviderPaymentID, start.CheckoutToken
	}

	csA, providerA, tokenA := sessionFor(orgA)
	_, providerB, _ := sessionFor(orgB)

	if providerA == providerB {
		t.Fatal("stub stripe returned the same session id for two checkouts")
	}

	// Org A's payment signed with org B's secret must be REJECTED. If this
	// passes, any organizer could forge any other's payments.
	eventA := sessionCompletedEvent(providerA, "pi_wrong_secret", "paid")
	code, body := postSignedWebhook(t, srv, eventA, orgB.webhookSecret)
	if code != http.StatusUnauthorized {
		t.Fatalf("org A's event signed with org B's secret = %d, want 401; body: %s", code, body)
	}

	// And the same event signed with org A's OWN secret must be accepted.
	code, body = postSignedWebhook(t, srv, eventA, orgA.webhookSecret)
	if code != http.StatusOK {
		t.Fatalf("org A's event signed with org A's secret = %d, want 200; body: %s", code, body)
	}
	var resp map[string]any
	_ = json.Unmarshal(body, &resp)
	if processed, _ := resp["processed"].(bool); !processed {
		t.Fatalf("org A's own event was not processed; body: %s", body)
	}

	statusA := orgA.getStatus(t, srv, tokenA)
	if statusA.Status != "paid" {
		t.Errorf("org A public status = %q; want paid", statusA.Status)
	}

	// Org B is untouched by org A's payment.
	if piB, err := q.GetPaymentIntentByProviderID(ctx, providerB); err != nil {
		t.Fatalf("GetPaymentIntentByProviderID(org B): %v", err)
	} else if piB.State != "created" {
		t.Errorf("org B's payment intent state = %q; want created — org A's payment must not touch it", piB.State)
	}
	if csAfter, err := q.GetCheckoutSessionByID(ctx, csA); err != nil {
		t.Fatalf("GetCheckoutSessionByID: %v", err)
	} else if csAfter.State != "completed" {
		t.Errorf("org A checkout state = %q; want completed", csAfter.State)
	}
}

// TestHostedCheckout_RefusedReturnURLFallsBackToTheConfiguredBase proves the
// allow-list is applied for real, through the router — and that a refused
// origin degrades to PUBLIC_TICKETS_BASE_URL rather than failing the sale.
func TestHostedCheckout_RefusedReturnURLFallsBackToTheConfiguredBase(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()

	f := newHostedOrgFixture(t, ctx, pool, "r")
	defer f.cleanup()

	stripe := newStubStripe(t)
	srv := buildHostedCheckoutServer(t, pool, stripe.baseURL())

	code, body := f.startCheckout(t, srv, "https://evil.example.com/steal")
	if code != http.StatusCreated {
		t.Fatalf("checkout/start = %d, want 201; body: %s", code, body)
	}
	var start hostedStartResponse
	if err := json.Unmarshal(body, &start); err != nil {
		t.Fatalf("decode checkout/start: %v", err)
	}

	form := stripe.lastForm(t)
	for _, key := range []string{"success_url", "cancel_url"} {
		got := form.Get(key)
		if strings.Contains(got, "evil.example.com") {
			t.Fatalf("stripe %s = %q; a foreign origin reached the provider redirect", key, got)
		}
		if !strings.HasPrefix(got, hostedTicketsBaseURL) {
			t.Errorf("stripe %s = %q; want the configured PUBLIC_TICKETS_BASE_URL fallback", key, got)
		}
		if !strings.Contains(got, "checkout_token="+start.CheckoutToken) {
			t.Errorf("stripe %s = %q; want arena's checkout_token appended", key, got)
		}
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// A misconfigured provider must not burn inventory
// ─────────────────────────────────────────────────────────────────────────────

// holdFootprint is everything a checkout/start leaves behind when it takes
// inventory: the reservation rows, the GA places / seats moved out of
// 'available', and the session-level capacity reserved in the ledger.
//
// A request that could never have been charged must change NONE of it.
type holdFootprint struct {
	reservations int
	unavailable  int
	capacityHeld int64
}

func (f *hostedOrgFixture) footprint(t *testing.T, ctx context.Context) holdFootprint {
	t.Helper()
	var out holdFootprint
	if err := f.pool.QueryRow(ctx,
		`SELECT count(*) FROM reservations WHERE session_id = $1`, f.sessionID).Scan(&out.reservations); err != nil {
		t.Fatalf("count reservations: %v", err)
	}
	if err := f.pool.QueryRow(ctx,
		`SELECT count(*) FROM session_seats WHERE session_id = $1 AND status <> 'available'`,
		f.sessionID).Scan(&out.unavailable); err != nil {
		t.Fatalf("count non-available session_seats: %v", err)
	}
	if err := f.pool.QueryRow(ctx,
		`SELECT coalesce(sum(capacity_held), 0) FROM inventory_ledger WHERE session_id = $1`,
		f.sessionID).Scan(&out.capacityHeld); err != nil {
		t.Fatalf("sum inventory_ledger.capacity_held: %v", err)
	}
	return out
}

// assertNoInventoryTaken is the regression that matters: it proves the
// refused checkout left the session exactly as it found it.
func (f *hostedOrgFixture) assertNoInventoryTaken(t *testing.T, ctx context.Context, before holdFootprint) {
	t.Helper()
	after := f.footprint(t, ctx)
	if after.reservations != before.reservations {
		t.Errorf("reservations = %d, want %d — a refused checkout created a hold that only the TTL sweep would release",
			after.reservations, before.reservations)
	}
	if after.unavailable != before.unavailable {
		t.Errorf("non-available session_seats = %d, want %d — places were held for a cart that could never be paid for",
			after.unavailable, before.unavailable)
	}
	if after.capacityHeld != before.capacityHeld {
		t.Errorf("inventory_ledger.capacity_held = %d, want %d — capacity was reserved for a cart that could never be paid for",
			after.capacityHeld, before.capacityHeld)
	}
}

// TestHostedCheckout_UnconfiguredOrgIsRefusedLoudly proves an organizer who
// has not finished connecting Stripe gets a specific error instead of a dead
// redirect — the exact failure this wave exists to remove — AND that the
// refusal costs the session nothing.
//
// Until 2026-09-20 the configuration was only resolved AFTER the hold
// transaction had committed, so every buyer attempt left a real reservation
// behind for the ~31-minute TTL. Three failed attempts on a live 15-seat
// master class dropped its availability to 12 with nothing sold.
func TestHostedCheckout_UnconfiguredOrgIsRefusedLoudly(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()

	f := newHostedOrgFixture(t, ctx, pool, "u")
	defer f.cleanup()

	// Deactivate the org's only Stripe config.
	if _, err := pool.Exec(ctx,
		`UPDATE payment_provider_configs SET is_active = false WHERE org_id = $1`, f.orgID); err != nil {
		t.Fatalf("deactivate payment config: %v", err)
	}

	stripe := newStubStripe(t)
	srv := buildHostedCheckoutServer(t, pool, stripe.baseURL())
	before := f.footprint(t, ctx)

	code, body := f.startCheckout(t, srv, hostedTicketsBaseURL+"/shows")
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("checkout/start with an inactive payment config = %d, want 422; body: %s", code, body)
	}
	if !strings.Contains(string(body), "checkout.payment_not_configured") {
		t.Errorf("error body = %s; want the checkout.payment_not_configured code", body)
	}
	if len(stripe.sessions) != 0 {
		t.Error("a hosted session was created for an org with no usable payment config")
	}
	f.assertNoInventoryTaken(t, ctx, before)
}

// TestHostedCheckout_NoPaymentConfigTakesNoInventory covers the live shape of
// the defect: the organizer has no payment_provider_configs row at all.
//
// Repeating the attempt must be free of charge to the session — the whole
// point is that a buyer retrying a broken storefront cannot sell it out.
func TestHostedCheckout_NoPaymentConfigTakesNoInventory(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()

	f := newHostedOrgFixture(t, ctx, pool, "nocfg")
	defer f.cleanup()

	if _, err := pool.Exec(ctx,
		`DELETE FROM payment_provider_configs WHERE org_id = $1`, f.orgID); err != nil {
		t.Fatalf("delete payment config: %v", err)
	}

	stripe := newStubStripe(t)
	srv := buildHostedCheckoutServer(t, pool, stripe.baseURL())
	before := f.footprint(t, ctx)

	// Three attempts, exactly as the live buyers made.
	for attempt := 1; attempt <= 3; attempt++ {
		code, body := f.startCheckout(t, srv, hostedTicketsBaseURL+"/shows")
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("attempt %d: checkout/start with no payment config = %d, want 422; body: %s", attempt, code, body)
		}
		if !strings.Contains(string(body), "checkout.payment_not_configured") {
			t.Errorf("attempt %d: error body = %s; want the checkout.payment_not_configured code", attempt, body)
		}
	}
	if len(stripe.sessions) != 0 {
		t.Error("the provider was called for an org with no payment config at all")
	}
	f.assertNoInventoryTaken(t, ctx, before)

	// And the session is still fully sellable: nothing was consumed.
	var available int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM session_seats WHERE session_id = $1 AND status = 'available'`,
		f.sessionID).Scan(&available); err != nil {
		t.Fatalf("count available places: %v", err)
	}
	if available != 5 {
		t.Errorf("available GA places = %d, want all 5 — the failed attempts consumed inventory", available)
	}
}

// TestHostedCheckout_EmptyAPIKeyTakesNoInventory is the same regression for a
// config row that exists and looks configured but carries no usable
// credential. It is the easiest way for an organizer to half-finish setup,
// and it used to fail only after the commit.
func TestHostedCheckout_EmptyAPIKeyTakesNoInventory(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()

	f := newHostedOrgFixture(t, ctx, pool, "nokey")
	defer f.cleanup()

	if _, err := pool.Exec(ctx,
		`UPDATE payment_provider_configs
		    SET secrets = jsonb_set(secrets, '{api_key}', '""')
		  WHERE org_id = $1`, f.orgID); err != nil {
		t.Fatalf("blank the api_key: %v", err)
	}

	stripe := newStubStripe(t)
	srv := buildHostedCheckoutServer(t, pool, stripe.baseURL())
	before := f.footprint(t, ctx)

	code, body := f.startCheckout(t, srv, hostedTicketsBaseURL+"/shows")
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("checkout/start with an empty api_key = %d, want 422; body: %s", code, body)
	}
	if !strings.Contains(string(body), "checkout.payment_not_configured") {
		t.Errorf("error body = %s; want the checkout.payment_not_configured code", body)
	}
	if len(stripe.sessions) != 0 {
		t.Error("the provider was called with an empty api_key")
	}
	f.assertNoInventoryTaken(t, ctx, before)
}

// TestHostedCheckout_UnsupportedProviderTakesNoInventory covers the other
// pre-flight verdict: the channel names a provider arena cannot host a page
// with. It must be refused with its own code, and equally cost nothing.
func TestHostedCheckout_UnsupportedProviderTakesNoInventory(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()

	f := newHostedOrgFixture(t, ctx, pool, "badprov")
	defer f.cleanup()

	// yookassa is a provider arena knows by name (Declared) but has no module
	// for, so it cannot host a checkout page. (AllPay was the example until
	// PAY-14 gave it a hosted page.)
	if _, err := pool.Exec(ctx,
		`UPDATE sales_channels SET provider = 'yookassa' WHERE id = $1`, f.channelID); err != nil {
		t.Fatalf("set an unsupported provider: %v", err)
	}

	stripe := newStubStripe(t)
	srv := buildHostedCheckoutServer(t, pool, stripe.baseURL())
	before := f.footprint(t, ctx)

	code, body := f.startCheckout(t, srv, hostedTicketsBaseURL+"/shows")
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("checkout/start on an unsupported provider = %d, want 422; body: %s", code, body)
	}
	if !strings.Contains(string(body), "checkout.payment_provider_unsupported") {
		t.Errorf("error body = %s; want the checkout.payment_provider_unsupported code", body)
	}
	f.assertNoInventoryTaken(t, ctx, before)
}

// TestHostedCheckout_FreeCartNeedsNoProvider is the guard on the pre-flight's
// own blast radius: a zero-total cart has no payment to configure, so it must
// still complete for an organization that has never connected a provider.
//
// Without this, "check the payment config before the hold" would silently
// break every free event.
func TestHostedCheckout_FreeCartNeedsNoProvider(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()

	f := newHostedOrgFixture(t, ctx, pool, "free")
	defer f.cleanup()

	// A free category, and an organization with no payment provider at all.
	if _, err := pool.Exec(ctx,
		`UPDATE ticket_tiers SET pricing_mode = 'free', price_amount = 0 WHERE id = $1`, f.tierID); err != nil {
		t.Fatalf("make the tier free: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`DELETE FROM payment_provider_configs WHERE org_id = $1`, f.orgID); err != nil {
		t.Fatalf("delete payment config: %v", err)
	}

	stripe := newStubStripe(t)
	srv := buildHostedCheckoutServer(t, pool, stripe.baseURL())
	q := gen.New(pool)

	code, body := f.startCheckout(t, srv, hostedTicketsBaseURL+"/shows")
	if code != http.StatusCreated {
		t.Fatalf("free checkout/start = %d, want 201 — a free order needs no payment provider; body: %s", code, body)
	}
	var start hostedStartResponse
	if err := json.Unmarshal(body, &start); err != nil {
		t.Fatalf("decode checkout/start: %v", err)
	}
	if len(stripe.sessions) != 0 {
		t.Error("a hosted payment page was created for a zero-total cart")
	}

	csID := uuid.MustParse(start.CheckoutSession.ID)
	cs, err := q.GetCheckoutSessionByID(ctx, csID)
	if err != nil {
		t.Fatalf("GetCheckoutSessionByID: %v", err)
	}
	if cs.Total == nil || *cs.Total != 0 {
		t.Fatalf("checkout total = %v; want 0", cs.Total)
	}
	if cs.State != "completed" {
		t.Errorf("free checkout state = %q; want completed — a free order finishes inline", cs.State)
	}
	order, err := q.GetOrderByCheckoutSession(ctx, csID)
	if err != nil {
		t.Fatalf("GetOrderByCheckoutSession: %v", err)
	}
	if order.Status != "paid" {
		t.Errorf("free order status = %q; want paid", order.Status)
	}

	// The hold it legitimately DID take is still there — the pre-flight must
	// not have rolled a good checkout back.
	after := f.footprint(t, ctx)
	if after.reservations != 1 {
		t.Errorf("reservations = %d, want 1 for a successful free checkout", after.reservations)
	}
	if after.unavailable != 2 {
		t.Errorf("non-available places = %d, want 2 (the qty this checkout bought)", after.unavailable)
	}
}

// getStatus drives the real public order-status endpoint the widget polls.
func (f *hostedOrgFixture) getStatus(t *testing.T, srv *Server, checkoutToken string) hostedStatusResponse {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/public/checkout/"+checkoutToken, nil)
	rec := httptest.NewRecorder()
	srv.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET public checkout status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	var out hostedStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode public checkout status: %v (body: %s)", err, rec.Body.String())
	}
	return out
}

type hostedStatusResponse struct {
	Status            string  `json:"status"`
	PaymentURL        *string `json:"payment_url"`
	OrderNumber       *int64  `json:"order_number"`
	TicketEmailMasked string  `json:"ticket_email_masked"`
	Tickets           []struct {
		TicketID string `json:"ticket_id"`
	} `json:"tickets"`
}

// ─────────────────────────────────────────────────────────────────────────────
// Per-config webhook route
// ─────────────────────────────────────────────────────────────────────────────

// configWebhookPath is the organizer's own endpoint URL.
func (f *hostedOrgFixture) configWebhookPath() string {
	return "/v1/payment-intents/webhook/" + f.configID.String()
}

func postSignedWebhookTo(t *testing.T, srv *Server, path string, body []byte, secret string) (int, []byte) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Stripe-Signature", signStripe(secret, body))
	rec := httptest.NewRecorder()
	srv.router.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

// countPaymentIntentEvents is how these tests prove "nothing was written":
// every processed event leaves exactly one idempotency row behind.
func countPaymentIntentEvents(t *testing.T, ctx context.Context, pool *pgxpool.Pool, providerID string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM payment_intent_events WHERE provider_payment_id = $1`, providerID).Scan(&n); err != nil {
		t.Fatalf("count payment_intent_events: %v", err)
	}
	return n
}

// TestHostedCheckout_ConfigRoute_ForeignPaymentIsAcknowledged is the reason
// this route exists. The organizer's Stripe account is shared with their
// other sites, so events for payments arena never created arrive constantly.
// On the un-suffixed route they are 404s, and Stripe then retries for days
// and mails the account owner that our endpoint is broken.
func TestHostedCheckout_ConfigRoute_ForeignPaymentIsAcknowledged(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()

	f := newHostedOrgFixture(t, ctx, pool, "cfgforeign")
	defer f.cleanup()

	srv := buildHostedCheckoutServer(t, pool, newStubStripe(t).baseURL())

	// A cs_ id arena has never seen, signed with the org's REAL secret.
	foreignID := "cs_test_someone_elses_shop_" + uuid.New().String()[:8]
	event := sessionCompletedEvent(foreignID, "pi_not_ours", "paid")

	code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(), event, f.webhookSecret)
	if code != http.StatusOK {
		t.Fatalf("foreign payment on the config route = %d, want 200 so the provider stops retrying; body: %s", code, body)
	}
	var resp map[string]any
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode response: %v (body: %s)", err, body)
	}
	if processed, _ := resp["processed"].(bool); processed {
		t.Errorf("a foreign payment was PROCESSED; body: %s", body)
	}
	if acknowledged, _ := resp["acknowledged"].(bool); !acknowledged {
		t.Errorf("acknowledged = %v, want true; body: %s", resp["acknowledged"], body)
	}
	if reason, _ := resp["reason"].(string); reason != "not an arena payment" {
		t.Errorf("reason = %q; want \"not an arena payment\"", reason)
	}

	// Nothing may have been written for an id arena does not own.
	if n := countPaymentIntentEvents(t, ctx, pool, foreignID); n != 0 {
		t.Errorf("payment_intent_events rows for a foreign id = %d, want 0", n)
	}

	// The legacy route must keep its old behaviour: with no config id it has
	// no proof the delivery came from a known account at all.
	legacyCode, _ := postSignedWebhook(t, srv, event, f.webhookSecret)
	if legacyCode != http.StatusNotFound && legacyCode != http.StatusUnauthorized {
		t.Errorf("legacy route for a foreign id = %d; want it unchanged at 404/401", legacyCode)
	}
}

// TestHostedCheckout_ConfigRoute_UnmappedKindsAreAcknowledged pins the M1 rule
// of spec 36: on the per-config route a Stripe event is decided by its
// normalized KIND alone. A refund or dispute names no payment, an unpaid
// completed session is not a payment, and an event type the module does not
// know moves nothing - every one of them is a 200 acknowledgement that writes
// no idempotency row (a 400 would make Stripe retry for days).
func TestHostedCheckout_ConfigRoute_UnmappedKindsAreAcknowledged(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()

	f := newHostedOrgFixture(t, ctx, pool, "cfgkinds")
	defer f.cleanup()

	srv := buildHostedCheckoutServer(t, pool, newStubStripe(t).baseURL())

	id := "cs_test_kinds_" + uuid.New().String()[:8]
	refundID := "re_test_" + uuid.New().String()[:8]
	cases := map[string][]byte{
		"unpaid completed session": sessionCompletedEvent(id, "pi_x", "unpaid"),
		"refund created":           []byte(`{"id":"evt_r","type":"refund.created","data":{"object":{"id":"` + refundID + `","object":"refund","status":"succeeded","payment_intent":"pi_x","amount":500}}}`),
		"dispute opened":           []byte(`{"id":"evt_d","type":"charge.dispute.created","data":{"object":{"id":"dp_x","object":"dispute"}}}`),
		"unknown type":             []byte(`{"id":"evt_u","type":"customer.created","data":{"object":{"id":"cus_x"}}}`),
	}
	for name, event := range cases {
		code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(), event, f.webhookSecret)
		if code != http.StatusOK {
			t.Errorf("%s = %d, want 200; body: %s", name, code, body)
			continue
		}
		var resp map[string]any
		if err := json.Unmarshal(body, &resp); err != nil {
			t.Errorf("%s: decode: %v (body: %s)", name, err, body)
			continue
		}
		if processed, _ := resp["processed"].(bool); processed {
			t.Errorf("%s was PROCESSED; body: %s", name, body)
		}
	}
	for _, key := range []string{id, refundID, "dp_x", "cus_x"} {
		if n := countPaymentIntentEvents(t, ctx, pool, key); n != 0 {
			t.Errorf("payment_intent_events rows for %s = %d, want 0", key, n)
		}
	}
}

// TestHostedCheckout_ConfigRoute_AllPayEventsDecidedByKind drives SIGNED
// AllPay webhooks through the per-config route: the module's normalized kind
// decides. A chargeback names a payment but moves nothing, a failed attempt
// (status 0) moves nothing, a wrong signature is 401, and a paid webhook
// succeeds the intent.
func TestHostedCheckout_ConfigRoute_AllPayEventsDecidedByKind(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()

	f := newHostedOrgFixture(t, ctx, pool, "cfgallpay")
	defer f.cleanup()
	// The chargeback is recorded as a dispute (spec 51.3); its rows go first.
	defer cleanupDisputes(pool, f.orgID)

	srv := buildHostedCheckoutServer(t, pool, newStubStripe(t).baseURL())
	q := gen.New(pool)

	code, body := f.startCheckout(t, srv, hostedTicketsBaseURL+"/shows")
	if code != http.StatusCreated {
		t.Fatalf("checkout/start = %d, want 201; body: %s", code, body)
	}
	var start hostedStartResponse
	if err := json.Unmarshal(body, &start); err != nil {
		t.Fatalf("decode checkout/start: %v", err)
	}
	intents, err := q.ListPaymentIntentsByCheckout(ctx, uuid.MustParse(start.CheckoutSession.ID))
	if err != nil || len(intents) != 1 || intents[0].ProviderPaymentID == nil {
		t.Fatalf("expected one payment intent with a provider id; got %v (err %v)", intents, err)
	}
	payID := *intents[0].ProviderPaymentID

	// The organizer's config and the intent become AllPay ones (the per-config
	// route only lets an AllPay signature move an AllPay intent); the intent
	// keeps the id the webhooks will name.
	const allpayKey = "allpay_secret_cfgtest"
	if _, err := pool.Exec(ctx, `UPDATE payment_provider_configs
	    SET provider = 'allpay', secrets = $2::jsonb WHERE id = $1`,
		f.configID, `{"merchant_id":"m_test","secret_key":"`+allpayKey+`"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE payment_intents SET provider = 'allpay' WHERE id = $1`, intents[0].ID); err != nil {
		t.Fatal(err)
	}
	// A paid webhook is confirmed with AllPay before it counts: the stub
	// holds the order as paid, for the intent's own amount.
	stub := newStubAllPayServer(t)
	stub.account("m_test", allpayKey)
	stub.paidOrder("m_test", payID, intents[0].Amount, intents[0].Currency)
	srv.allpayAPIBaseURL = stub.baseURL()

	post := func(fields map[string]any, key string) (int, map[string]any) {
		fields["order_id"] = payID
		fields["amount"] = json.Number("25.31")
		fields["currency"] = "EUR"
		fields["sign"] = allpay.Sign(key, fields)
		raw, _ := json.Marshal(fields)
		req := httptest.NewRequest(http.MethodPost, f.configWebhookPath(), bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.router.ServeHTTP(rec, req)
		var resp map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		return rec.Code, resp
	}
	state := func() string {
		pi, err := q.GetPaymentIntentByProviderID(ctx, payID)
		if err != nil {
			t.Fatal(err)
		}
		return pi.State
	}

	if c, _ := post(map[string]any{"status": json.Number("1")}, "someone-elses-key"); c != http.StatusUnauthorized || state() != "created" {
		t.Fatalf("a wrong AllPay signature = %d, state %q; want 401 and no change", c, state())
	}
	c, resp := post(map[string]any{"type": "chargeback", "status": json.Number("3")}, allpayKey)
	if c != http.StatusOK || state() != "created" {
		t.Fatalf("chargeback = %d %v, state %q; want 200 and no change of the payment", c, resp, state())
	}
	// The chargeback becomes an e-mail channel dispute of the payment.
	var disputeChannel string
	if err := pool.QueryRow(ctx, `SELECT channel FROM payment_disputes WHERE org_id = $1 AND provider = 'allpay'`, f.orgID).Scan(&disputeChannel); err != nil || disputeChannel != "email" {
		t.Fatalf("chargeback dispute: channel %q, %v; want one email dispute", disputeChannel, err)
	}
	c, resp = post(map[string]any{"status": json.Number("0"), "decline_code": json.Number("20004")}, allpayKey)
	if c != http.StatusOK || resp["processed"] == true || state() != "created" {
		t.Fatalf("failed attempt = %d %v, state %q; want 200, not processed, no change", c, resp, state())
	}
	c, resp = post(map[string]any{"status": json.Number("1")}, allpayKey)
	if c != http.StatusOK || resp["processed"] != true || state() != "succeeded" {
		t.Fatalf("paid = %d %v, state %q; want 200, processed, succeeded", c, resp, state())
	}
}

// TestHostedCheckout_ConfigRoute_RejectsAnotherOrgsSignature proves the
// signature is checked against THIS config's secret and nothing else — no
// environment fallback, no other organizer's key.
func TestHostedCheckout_ConfigRoute_RejectsAnotherOrgsSignature(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()

	orgA := newHostedOrgFixture(t, ctx, pool, "cfgsiga")
	defer orgA.cleanup()
	orgB := newHostedOrgFixture(t, ctx, pool, "cfgsigb")
	defer orgB.cleanup()

	srv := buildHostedCheckoutServer(t, pool, newStubStripe(t).baseURL())
	q := gen.New(pool)

	code, body := orgA.startCheckout(t, srv, hostedTicketsBaseURL+"/shows")
	if code != http.StatusCreated {
		t.Fatalf("checkout/start = %d, want 201; body: %s", code, body)
	}
	var start hostedStartResponse
	if err := json.Unmarshal(body, &start); err != nil {
		t.Fatalf("decode checkout/start: %v", err)
	}
	csID := uuid.MustParse(start.CheckoutSession.ID)
	intents, err := q.ListPaymentIntentsByCheckout(ctx, csID)
	if err != nil || len(intents) != 1 || intents[0].ProviderPaymentID == nil {
		t.Fatalf("expected one payment intent with a provider id; got %v (err %v)", intents, err)
	}
	providerA := *intents[0].ProviderPaymentID

	event := sessionCompletedEvent(providerA, "pi_wrong_secret", "paid")

	// Org A's own event, delivered to org A's URL, but signed with org B's
	// secret. If this were accepted, any organizer could forge any other's.
	code, body = postSignedWebhookTo(t, srv, orgA.configWebhookPath(), event, orgB.webhookSecret)
	if code != http.StatusUnauthorized {
		t.Fatalf("org B's signature on org A's config URL = %d, want 401; body: %s", code, body)
	}
	if n := countPaymentIntentEvents(t, ctx, pool, providerA); n != 0 {
		t.Errorf("payment_intent_events rows after a rejected signature = %d, want 0", n)
	}
	if after, err := q.GetPaymentIntentByProviderID(ctx, providerA); err != nil {
		t.Fatalf("GetPaymentIntentByProviderID: %v", err)
	} else if after.State != "created" {
		t.Errorf("payment intent state = %q after a rejected signature; want created", after.State)
	}

	// The SAME event with org A's own secret must go through.
	code, body = postSignedWebhookTo(t, srv, orgA.configWebhookPath(), event, orgA.webhookSecret)
	if code != http.StatusOK {
		t.Fatalf("org A's own signature = %d, want 200; body: %s", code, body)
	}
	var resp map[string]any
	_ = json.Unmarshal(body, &resp)
	if processed, _ := resp["processed"].(bool); !processed {
		t.Fatalf("org A's own event was not processed; body: %s", body)
	}
}

// TestHostedCheckout_ConfigRoute_ForeignOrgIntentIsNotOurs covers the tenant
// check: a VALID signature from organizer A, delivered to A's own URL, for a
// payment intent that belongs to organizer B. The signature proves the
// delivery is A's — it does not make B's order A's.
func TestHostedCheckout_ConfigRoute_ForeignOrgIntentIsNotOurs(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()

	orgA := newHostedOrgFixture(t, ctx, pool, "cfgtena")
	defer orgA.cleanup()
	orgB := newHostedOrgFixture(t, ctx, pool, "cfgtenb")
	defer orgB.cleanup()

	srv := buildHostedCheckoutServer(t, pool, newStubStripe(t).baseURL())
	q := gen.New(pool)

	// Give org B a real, pending payment.
	code, body := orgB.startCheckout(t, srv, hostedTicketsBaseURL+"/shows")
	if code != http.StatusCreated {
		t.Fatalf("org B checkout/start = %d, want 201; body: %s", code, body)
	}
	var startB hostedStartResponse
	if err := json.Unmarshal(body, &startB); err != nil {
		t.Fatalf("decode checkout/start: %v", err)
	}
	csB := uuid.MustParse(startB.CheckoutSession.ID)
	intentsB, err := q.ListPaymentIntentsByCheckout(ctx, csB)
	if err != nil || len(intentsB) != 1 || intentsB[0].ProviderPaymentID == nil {
		t.Fatalf("expected one payment intent for org B; got %v (err %v)", intentsB, err)
	}
	providerB := *intentsB[0].ProviderPaymentID

	// Org A signs an event for org B's payment with A's own valid secret and
	// posts it to A's own config URL.
	event := sessionCompletedEvent(providerB, "pi_cross_tenant", "paid")
	code, body = postSignedWebhookTo(t, srv, orgA.configWebhookPath(), event, orgA.webhookSecret)
	if code != http.StatusOK {
		t.Fatalf("cross-tenant delivery = %d, want 200; body: %s", code, body)
	}
	var resp map[string]any
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode response: %v (body: %s)", err, body)
	}
	if processed, _ := resp["processed"].(bool); processed {
		t.Fatalf("org A moved org B's payment; body: %s", body)
	}
	// Indistinguishable from a payment that does not exist at all — the
	// response must not let a caller probe which ids belong to whom.
	if reason, _ := resp["reason"].(string); reason != "not an arena payment" {
		t.Errorf("reason = %q; want the same wording as a non-existent payment", reason)
	}

	// Org B is untouched.
	if n := countPaymentIntentEvents(t, ctx, pool, providerB); n != 0 {
		t.Errorf("payment_intent_events rows for org B = %d, want 0", n)
	}
	if piB, err := q.GetPaymentIntentByProviderID(ctx, providerB); err != nil {
		t.Fatalf("GetPaymentIntentByProviderID(org B): %v", err)
	} else if piB.State != "created" {
		t.Errorf("org B payment intent state = %q; want created", piB.State)
	}
	if csAfter, err := q.GetCheckoutSessionByID(ctx, csB); err != nil {
		t.Fatalf("GetCheckoutSessionByID: %v", err)
	} else if csAfter.State == "completed" {
		t.Error("org B's checkout was completed by org A's delivery")
	}
}

// TestHostedCheckout_ConfigRoute_UnknownAndUnusableConfigsAre404 proves the
// endpoint cannot be used to enumerate which config ids exist: an unknown id
// and a deactivated one whose secret does not verify answer identically.
func TestHostedCheckout_ConfigRoute_UnknownAndUnusableConfigsAre404(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()

	f := newHostedOrgFixture(t, ctx, pool, "cfg404")
	defer f.cleanup()

	srv := buildHostedCheckoutServer(t, pool, newStubStripe(t).baseURL())
	event := sessionCompletedEvent("cs_test_whatever", "pi_whatever", "paid")

	// Unknown id.
	unknown := "/v1/payment-intents/webhook/" + uuid.New().String()
	if code, body := postSignedWebhookTo(t, srv, unknown, event, f.webhookSecret); code != http.StatusNotFound {
		t.Errorf("unknown config id = %d, want 404; body: %s", code, body)
	}

	// Not a UUID at all.
	if code, _ := postSignedWebhookTo(t, srv,
		"/v1/payment-intents/webhook/not-a-uuid", event, f.webhookSecret); code != http.StatusBadRequest {
		t.Errorf("non-UUID config id = %d, want 400", code)
	}

	// A real but deactivated config must be indistinguishable from unknown
	// to a caller without its secret.
	if _, err := pool.Exec(ctx,
		`UPDATE payment_provider_configs SET is_active = false WHERE id = $1`, f.configID); err != nil {
		t.Fatalf("deactivate config: %v", err)
	}
	if code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(), event, "whsec_not_this_one"); code != http.StatusNotFound {
		t.Errorf("deactivated config, wrong signature = %d, want 404; body: %s", code, body)
	}
	// Its own secret still verifies: events of its payments keep arriving.
	if code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(), event, f.webhookSecret); code != http.StatusOK {
		t.Errorf("deactivated config, signed event = %d, want 200; body: %s", code, body)
	}

	// Re-activate but blank the signing secret: that is a 401, not a 404 —
	// the endpoint exists, it just cannot authenticate anything.
	if _, err := pool.Exec(ctx,
		`UPDATE payment_provider_configs
		    SET is_active = true, secrets = jsonb_set(secrets, '{webhook_secret}', '""')
		  WHERE id = $1`, f.configID); err != nil {
		t.Fatalf("blank the webhook secret: %v", err)
	}
	if code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(), event, f.webhookSecret); code != http.StatusUnauthorized {
		t.Errorf("config with no signing secret = %d, want 401; body: %s", code, body)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Buyer locale
// ─────────────────────────────────────────────────────────────────────────────

// TestHostedCheckout_BuyerLocaleReachesTheTicketEmail follows the language
// the buyer chose all the way from the checkout request to the ticket.deliver
// worker payload. Before this, every ticket e-mail arena ever sent rendered
// in English regardless of what the buyer used.
func TestHostedCheckout_BuyerLocaleReachesTheTicketEmail(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()

	f := newHostedOrgFixture(t, ctx, pool, "locale")
	defer f.cleanup()

	srv := buildHostedCheckoutServer(t, pool, newStubStripe(t).baseURL())
	q := gen.New(pool)

	// A full BCP-47 tag, as a browser reports it — it must fold to "cs".
	code, body := f.startCheckoutWithLocale(t, srv, hostedTicketsBaseURL+"/shows", "cs-CZ")
	if code != http.StatusCreated {
		t.Fatalf("checkout/start = %d, want 201; body: %s", code, body)
	}
	var start hostedStartResponse
	if err := json.Unmarshal(body, &start); err != nil {
		t.Fatalf("decode checkout/start: %v", err)
	}
	csID := uuid.MustParse(start.CheckoutSession.ID)

	cs, err := q.GetCheckoutSessionByID(ctx, csID)
	if err != nil {
		t.Fatalf("GetCheckoutSessionByID: %v", err)
	}
	if cs.BuyerLocale == nil {
		t.Fatal("checkout_sessions.buyer_locale is NULL; the buyer's language was not stored")
	}
	if *cs.BuyerLocale != "cs" {
		t.Fatalf("buyer_locale = %q; want cs — the region subtag must be folded", *cs.BuyerLocale)
	}

	// The customer created by this purchase carries it too.
	var customerLocale string
	if err := pool.QueryRow(ctx,
		`SELECT c.locale FROM customers c
		   JOIN customer_identities ci ON ci.customer_id = c.id
		  WHERE ci.value_normalized = $1`, f.buyerMail).Scan(&customerLocale); err != nil {
		t.Fatalf("read customers.locale: %v", err)
	}
	if customerLocale != "cs" {
		t.Errorf("customers.locale = %q; want cs for a brand-new customer", customerLocale)
	}

	// Pay, so the checkout completes and tickets can be issued.
	intents, err := q.ListPaymentIntentsByCheckout(ctx, csID)
	if err != nil || len(intents) != 1 || intents[0].ProviderPaymentID == nil {
		t.Fatalf("expected one payment intent; got %v (err %v)", intents, err)
	}
	sessionID := *intents[0].ProviderPaymentID
	paid := sessionCompletedEvent(sessionID, "pi_locale_"+uuid.New().String()[:8], "paid")
	if code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(), paid, f.webhookSecret); code != http.StatusOK {
		t.Fatalf("paid webhook = %d, want 200; body: %s", code, body)
	}

	csAfter, err := q.GetCheckoutSessionByID(ctx, csID)
	if err != nil {
		t.Fatalf("GetCheckoutSessionByID after payment: %v", err)
	}
	if csAfter.State != "completed" {
		t.Fatalf("checkout state = %q; want completed", csAfter.State)
	}

	// Issuance normally runs in the checkout.issue_tickets worker job; the
	// repo idiom for an integration test is to invoke the same function
	// inline (see webhook_widget_completion_integration_test.go). It enqueues
	// the ticket.deliver jobs itself, so calling EnqueueDeliveryJobs here as
	// well would double them.
	tickets, err := srv.ticketsHandler().IssueTicketsForCheckout(ctx, csAfter)
	if err != nil {
		t.Fatalf("IssueTicketsForCheckout: %v", err)
	}
	if len(tickets) == 0 {
		t.Fatal("no tickets issued")
	}

	if f.getStatus(t, srv, start.CheckoutToken).TicketEmailMasked != "" {
		t.Fatal("ticket letter still pending")
	}
	job, err := q.GetDeliveryJobByTicketID(ctx, tickets[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpdateDeliveryJobStatus(ctx, job.ID, "sent", nil); err != nil {
		t.Fatal(err)
	}
	_, domain, _ := strings.Cut(f.buyerMail, "@")
	if f.getStatus(t, srv, start.CheckoutToken).TicketEmailMasked != f.buyerMail[:1]+"•••@"+domain {
		t.Fatal("expected masked recipient after sending")
	}

	// THE assertion: the enqueued ticket.deliver payload carries the locale.
	rows, err := pool.Query(ctx,
		`SELECT payload->>'locale' FROM worker_jobs
		  WHERE job_type = 'ticket.deliver'
		    AND payload->>'ticket_id' = ANY($1)`, ticketIDStrings(tickets))
	if err != nil {
		t.Fatalf("read ticket.deliver jobs: %v", err)
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var locale *string
		if err := rows.Scan(&locale); err != nil {
			t.Fatalf("scan job locale: %v", err)
		}
		seen++
		if locale == nil || *locale != "cs" {
			t.Errorf("ticket.deliver payload locale = %v; want cs — the e-mail would render in English", locale)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate ticket.deliver jobs: %v", err)
	}
	if seen != len(tickets) {
		t.Errorf("ticket.deliver jobs found = %d, want %d", seen, len(tickets))
	}
}

// TestHostedCheckout_UnknownLocaleFallsBackSilently proves a language tag can
// never cost a sale: an unsupported one is dropped and the purchase succeeds.
func TestHostedCheckout_UnknownLocaleFallsBackSilently(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()

	f := newHostedOrgFixture(t, ctx, pool, "loc404")
	defer f.cleanup()

	srv := buildHostedCheckoutServer(t, pool, newStubStripe(t).baseURL())
	q := gen.New(pool)

	code, body := f.startCheckoutWithLocale(t, srv, hostedTicketsBaseURL+"/shows", "klingon")
	if code != http.StatusCreated {
		t.Fatalf("checkout/start with an unknown locale = %d, want 201 - a language tag must not fail a sale; body: %s", code, body)
	}
	var start hostedStartResponse
	if err := json.Unmarshal(body, &start); err != nil {
		t.Fatalf("decode checkout/start: %v", err)
	}
	cs, err := q.GetCheckoutSessionByID(ctx, uuid.MustParse(start.CheckoutSession.ID))
	if err != nil {
		t.Fatalf("GetCheckoutSessionByID: %v", err)
	}
	if cs.BuyerLocale != nil {
		t.Errorf("buyer_locale = %q; an unshipped locale must be stored as NULL, never passed through", *cs.BuyerLocale)
	}
}

// ticketIDStrings turns issued tickets into the text[] the worker_jobs
// payload lookup needs.
func ticketIDStrings(tickets []gen.TicketRow) []string {
	out := make([]string, 0, len(tickets))
	for _, t := range tickets {
		out = append(out, t.ID.String())
	}
	return out
}
