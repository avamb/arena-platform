package allpayrefundsweep

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opswatchdog"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// stubAllPay answers paymentstatus from a per-order table and counts every
// method it is asked for (the sweep must only ever read).
type stubAllPay struct {
	mu      sync.Mutex
	orders  map[string]string // order_id → paymentstatus answer
	methods map[string]int
	server  *httptest.Server
}

func newStub(t *testing.T) *stubAllPay {
	t.Helper()
	s := &stubAllPay{orders: map[string]string{}, methods: map[string]int{}}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		show := r.URL.Query().Get("show")
		s.mu.Lock()
		s.methods[show]++
		order, _ := body["order_id"].(string)
		answer, ok := s.orders[order]
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if show != "paymentstatus" || !ok {
			_, _ = w.Write([]byte(`{"error_code":6,"error_msg":"Order not found"}`))
			return
		}
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *stubAllPay) set(order, answer string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.orders[order] = answer
}

func (s *stubAllPay) calls(method string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.methods[method]
}

func (s *stubAllPay) total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, v := range s.methods {
		n += v
	}
	return n
}

type modules struct {
	stub     *stubAllPay
	buildErr error
	builds   int
}

func (m *modules) Build(_ context.Context, _ uuid.UUID, provider string) (payments.Module, error) {
	m.builds++
	if m.buildErr != nil {
		return nil, m.buildErr
	}
	return allpay.Entry().Build(map[string]string{allpay.SecretMerchantID: "pp100", allpay.SecretKey: "KEY"},
		payments.Options{AllPayAPIBaseURL: m.stub.server.URL})
}

type store struct {
	cands []Candidate
	err   error
	since time.Time
}

// Candidates keeps the store's order as "id order": after names a payment
// of the list, and the payments behind it come next.
func (s *store) Candidates(_ context.Context, since time.Time, after uuid.UUID, limit int) ([]Candidate, error) {
	s.since = since
	rest := s.cands
	if after != uuid.Nil {
		for i, c := range s.cands {
			if c.PaymentID == after {
				rest = s.cands[i+1:]
			}
		}
	}
	if len(rest) > limit {
		return rest[:limit], s.err
	}
	return rest, s.err
}

// engine keeps arena's books per payment and records like the real engine:
// the guard is honoured, a replayed id writes nothing, and a recorded
// refund raises the known total.
type engine struct {
	books    map[uuid.UUID]refunds.KnownProviderRefunds
	seen     map[string]bool
	events   []payments.NormalizedEvent
	recordFn func(ev payments.NormalizedEvent) (refunds.DashboardRefund, error)
	// changeBeforeGuard simulates arena recording a refund between the
	// sweep's read and its write.
	changeBeforeGuard int64
}

func (e *engine) KnownProviderRefunds(_ context.Context, id uuid.UUID, notSent []string) (refunds.KnownProviderRefunds, error) {
	if len(notSent) == 0 {
		return refunds.KnownProviderRefunds{}, errors.New("the sweep must name AllPay's not-sent codes")
	}
	b, ok := e.books[id]
	if !ok {
		return refunds.KnownProviderRefunds{}, errors.New("no such payment")
	}
	return b, nil
}

func (e *engine) RecordDashboardRefundGuarded(ctx context.Context, _ uuid.UUID, provider string, ev payments.NormalizedEvent,
	opts refunds.DashboardRecordOptions, apply refunds.DashboardApply) (refunds.DashboardRefund, error) {
	e.events = append(e.events, ev)
	if opts.Guard == nil || len(opts.NotSentCodes) == 0 {
		return refunds.DashboardRefund{}, errors.New("the sweep must record under a guard with the not-sent codes")
	}
	if provider != allpay.Name || ev.RefundStatus != payments.RefundSucceeded {
		return refunds.DashboardRefund{}, errors.New("not an AllPay dashboard refund")
	}
	if e.recordFn != nil {
		return e.recordFn(ev)
	}
	if e.seen[ev.ProviderRefundID] {
		return refunds.DashboardRefund{Found: true}, nil
	}
	var pay uuid.UUID
	for id, b := range e.books {
		if *b.Payment.ProviderPaymentID == ev.ProviderChargeRef {
			pay = id
		}
	}
	b := e.books[pay]
	b.ProviderKnown += e.changeBeforeGuard
	e.books[pay] = b
	// The real guard needs a transaction; this one replays its rule.
	if want := knownFromID(ev.ProviderRefundID); b.ProviderKnown != want || b.Unsettled != 0 {
		return refunds.DashboardRefund{Skipped: true}, nil
	}
	e.seen[ev.ProviderRefundID] = true
	b.ProviderKnown += ev.AmountMinor
	e.books[pay] = b
	return refunds.DashboardRefund{Found: true, Created: true,
		Refund: refunds.Refund{ID: uuid.New(), Amount: ev.AmountMinor, Currency: ev.Currency}}, nil
}

func knownFromID(id string) int64 {
	_, from, _, _ := allpay.ParseDashboardRefundID(id)
	return from
}

type scheduler struct {
	at    []time.Time
	after []uuid.UUID
	err   error
}

func (s *scheduler) ScheduleNext(_ context.Context, at time.Time, after uuid.UUID) error {
	s.at = append(s.at, at)
	s.after = append(s.after, after)
	return s.err
}

type alerts struct{ raised []opswatchdog.AlertInput }

func (a *alerts) Raise(_ context.Context, in opswatchdog.AlertInput) error {
	a.raised = append(a.raised, in)
	return nil
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

type harness struct {
	stub  *stubAllPay
	eng   *engine
	store *store
	mods  *modules
	al    *alerts
	org   uuid.UUID
}

func newHarness(t *testing.T) *harness {
	stub := newStub(t)
	return &harness{stub: stub, mods: &modules{stub: stub}, store: &store{}, org: uuid.New(), al: &alerts{},
		eng: &engine{books: map[uuid.UUID]refunds.KnownProviderRefunds{}, seen: map[string]bool{}}}
}

// payment adds a succeeded AllPay payment of amount ILS that arena knows
// `known` of, and AllPay's paymentstatus answer for it.
func (h *harness) payment(order string, amount, known int64, answer string) uuid.UUID {
	id := uuid.New()
	ref := order
	h.eng.books[id] = refunds.KnownProviderRefunds{ProviderKnown: known, Payment: refunds.Payment{ID: id, OrgID: h.org,
		Provider: allpay.Name, ProviderPaymentID: &ref, Amount: amount, Currency: "ILS", State: "succeeded"}}
	h.store.cands = append(h.store.cands, Candidate{PaymentID: id, OrgID: h.org})
	if answer != "" {
		h.stub.set(order, answer)
	}
	return id
}

func (h *harness) sweeper() *Sweeper {
	return New(Options{Store: h.store, Engine: h.eng, Modules: h.mods, Alerts: h.al, Logger: quiet()})
}

func TestSweep_RecordsAnUnexplainedRefundOnceAndIsIdempotent(t *testing.T) {
	h := newHarness(t)
	h.payment("o-part", 10000, 0, `{"order_id":"o-part","status":4,"amount":100,"refunded":25,"currency_display":"ILS"}`)
	h.payment("o-paid", 10000, 0, `{"order_id":"o-paid","status":1,"amount":100,"currency_display":"ILS"}`)
	h.payment("o-known", 10000, 10000, `{"order_id":"o-known","status":3,"amount":100,"currency_display":"ILS"}`)
	s := h.sweeper()

	rep, _, err := s.Run(t.Context(), uuid.Nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Checked != 3 || rep.Recorded != 1 || rep.Failed != 0 {
		t.Fatalf("report = %+v", rep)
	}
	if len(h.eng.events) != 1 {
		t.Fatalf("%d events recorded; want 1", len(h.eng.events))
	}
	ev := h.eng.events[0]
	if ev.ProviderRefundID != "allpay-dash:o-part:0-2500" || ev.AmountMinor != 2500 || ev.Currency != "ILS" ||
		ev.ProviderChargeRef != "o-part" || ev.RefundStatus != payments.RefundSucceeded || ev.ArenaRefundID != "" {
		t.Fatalf("event = %+v", ev)
	}
	if h.mods.builds != 1 {
		t.Fatalf("%d module builds; one per organization and pass", h.mods.builds)
	}

	// The second pass over the same state finds arena's books equal to
	// AllPay's total and asks for nothing.
	rep, _, err = s.Run(t.Context(), uuid.Nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Recorded != 0 || len(h.eng.events) != 1 {
		t.Fatalf("second pass report = %+v, %d events; want nothing new", rep, len(h.eng.events))
	}
	// AllPay refunds the rest in the dashboard: the next step is named from
	// what arena knows now.
	h.stub.set("o-part", `{"order_id":"o-part","status":3,"amount":100,"currency_display":"ILS"}`)
	if _, _, err := s.Run(t.Context(), uuid.Nil); err != nil {
		t.Fatal(err)
	}
	if len(h.eng.events) != 2 || h.eng.events[1].ProviderRefundID != "allpay-dash:o-part:2500-10000" || h.eng.events[1].AmountMinor != 7500 {
		t.Fatalf("events = %+v", h.eng.events)
	}
	if n := h.stub.calls("refund"); n != 0 {
		t.Fatalf("%d refund calls; the sweep is read-only toward AllPay", n)
	}
}

func TestSweep_SkipsWhileARefundCallIsUnsettled(t *testing.T) {
	h := newHarness(t)
	id := h.payment("o-busy", 10000, 0, `{"order_id":"o-busy","status":4,"amount":100,"refunded":30,"currency_display":"ILS"}`)
	b := h.eng.books[id]
	b.Unsettled = 3000
	h.eng.books[id] = b
	rep, _, err := h.sweeper().Run(t.Context(), uuid.Nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Busy != 1 || len(h.eng.events) != 0 || h.stub.total() != 0 {
		t.Fatalf("report = %+v, %d events, %d AllPay calls; an unsettled call must be resolved first", rep, len(h.eng.events), h.stub.total())
	}
}

func TestSweep_StaleBooksWriteNothing(t *testing.T) {
	h := newHarness(t)
	h.payment("o-race", 10000, 0, `{"order_id":"o-race","status":4,"amount":100,"refunded":30,"currency_display":"ILS"}`)
	h.eng.changeBeforeGuard = 3000 // arena recorded its own refund of 30 meanwhile
	rep, _, err := h.sweeper().Run(t.Context(), uuid.Nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Stale != 1 || rep.Recorded != 0 {
		t.Fatalf("report = %+v; the guard must refuse a stale event", rep)
	}
}

func TestSweep_NeverGuesses(t *testing.T) {
	cases := []struct {
		name   string
		known  int64
		answer string
	}{
		{"AllPay knows less than arena", 5000, `{"order_id":"o-x","status":4,"amount":100,"refunded":20,"currency_display":"ILS"}`},
		{"another currency", 0, `{"order_id":"o-x","status":3,"amount":100,"currency_display":"USD"}`},
		{"charged in another currency", 0, `{"order_id":"o-x","status":3,"amount":100,"currency_display":"ILS","currency_payment":"USD"}`},
		{"part without a part", 0, `{"order_id":"o-x","status":4,"amount":100,"currency_display":"ILS"}`},
		{"unpaid at AllPay", 0, `{"order_id":"o-x","status":0,"amount":100,"currency_display":"ILS"}`},
		{"unknown at AllPay", 0, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.payment("o-x", 10000, tc.known, tc.answer)
			rep, _, err := h.sweeper().Run(t.Context(), uuid.Nil)
			if err != nil {
				t.Fatal(err)
			}
			if rep.Unclear != 1 || len(h.eng.events) != 0 {
				t.Fatalf("report = %+v, %d events; want nothing recorded", rep, len(h.eng.events))
			}
			if len(h.al.raised) != 1 || h.al.raised[0].Details["order_id"] != "o-x" {
				t.Fatalf("alerts = %+v; want one naming the order", h.al.raised)
			}
			fp := h.al.raised[0].Fingerprint
			if _, _, err := h.sweeper().Run(t.Context(), uuid.Nil); err != nil {
				t.Fatal(err)
			}
			if len(h.al.raised) != 2 || h.al.raised[1].Fingerprint != fp {
				t.Fatalf("the same state must raise the same fingerprint (deduplicated by the alert engine): %+v", h.al.raised)
			}
		})
	}
}

func TestSweep_FailuresAreCountedAndLeftForTheNextPass(t *testing.T) {
	h := newHarness(t)
	h.payment("o-1", 10000, 0, `{"order_id":"o-1","status":3,"amount":100,"currency_display":"ILS"}`)
	h.eng.recordFn = func(payments.NormalizedEvent) (refunds.DashboardRefund, error) {
		return refunds.DashboardRefund{}, errors.New("database is down")
	}
	rep, _, err := h.sweeper().Run(t.Context(), uuid.Nil)
	if err != nil || rep.Failed != 1 {
		t.Fatalf("report = %+v, err = %v", rep, err)
	}

	h = newHarness(t)
	h.payment("o-2", 10000, 0, `{"order_id":"o-2","status":3,"amount":100,"currency_display":"ILS"}`)
	h.mods.buildErr = errors.New("no AllPay configuration")
	rep, _, err = h.sweeper().Run(t.Context(), uuid.Nil)
	if err != nil || len(h.eng.events) != 0 || h.stub.total() != 0 {
		t.Fatalf("report = %+v, err = %v; an organization without a module is skipped", rep, err)
	}

	h = newHarness(t)
	h.payment("o-3", 10000, 0, "")
	h.stub.server.Close()
	rep, _, err = h.sweeper().Run(t.Context(), uuid.Nil)
	if err != nil || rep.Failed != 1 || len(h.eng.events) != 0 {
		t.Fatalf("report = %+v, err = %v; an unreachable AllPay records nothing", rep, err)
	}
}

func TestSweep_IgnoresPaymentsThatAreNotSucceededAllPay(t *testing.T) {
	h := newHarness(t)
	id := h.payment("o-mr", 10000, 0, `{"order_id":"o-mr","status":3,"amount":100,"currency_display":"ILS"}`)
	b := h.eng.books[id]
	b.Payment.State = "manual_review"
	h.eng.books[id] = b
	other := h.payment("o-stripe", 10000, 0, `{"order_id":"o-stripe","status":3,"amount":100,"currency_display":"ILS"}`)
	b = h.eng.books[other]
	b.Payment.Provider = "stripe"
	h.eng.books[other] = b
	if _, _, err := h.sweeper().Run(t.Context(), uuid.Nil); err != nil {
		t.Fatal(err)
	}
	if len(h.eng.events) != 0 || h.stub.total() != 0 {
		t.Fatalf("%d events, %d AllPay calls; want none", len(h.eng.events), h.stub.total())
	}
}

func TestHandler_SchedulesTheNextPassEvenAfterAFailedPass(t *testing.T) {
	h := newHarness(t)
	h.store.err = errors.New("database is down")
	sched := &scheduler{}
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	handler := NewHandler(Options{Store: h.store, Engine: h.eng, Modules: h.mods, Scheduler: sched, Logger: quiet(),
		Now: func() time.Time { return now }})
	if err := handler(t.Context(), nil); err != nil {
		t.Fatalf("a failed pass must not fail the job: %v", err)
	}
	if len(sched.at) != 1 || !sched.at[0].Equal(now.Add(time.Hour)) {
		t.Fatalf("scheduled %v; want one pass an hour later", sched.at)
	}
	if !h.store.since.Equal(now.Add(-30 * 24 * time.Hour)) {
		t.Fatalf("looked back to %v; want 30 days", h.store.since)
	}
	sched.err = errors.New("queue is down")
	if err := handler(t.Context(), nil); err == nil {
		t.Fatal("a failed schedule must fail the job so the worker retries it")
	}
}

// decide is the arithmetic of the sweep. External refunds never enter it:
// ProviderKnown (its `known`) counts only what went back through AllPay, so
// an external refund of 2500 on top of nothing AllPay knows still leaves an
// AllPay difference of the full refunded total; the engine's budget, which
// does include external refunds, only caps the row it writes.
func TestDecide(t *testing.T) {
	ils := func(refunded int64) allpay.RefundedTotal {
		return allpay.RefundedTotal{RefundedMinor: refunded, ChargedMinor: 10000, Currency: "ILS"}
	}
	cases := []struct {
		name     string
		known    int64
		total    allpay.RefundedTotal
		record   bool
		from, to int64
		alert    string
	}{
		{"nothing refunded", 0, ils(0), false, 0, 0, ""},
		{"all known", 4000, ils(4000), false, 4000, 4000, ""},
		{"dashboard part", 0, ils(2500), true, 0, 2500, ""},
		{"dashboard rest after an arena refund", 2500, ils(10000), true, 2500, 10000, ""},
		{"AllPay knows less", 5000, ils(2000), false, 5000, 2000, verdictKnowsLess},
		{"other currency", 0, allpay.RefundedTotal{RefundedMinor: 100, Currency: "USD"}, false, 0, 0, verdictCurrency},
		{"over the payment: clamped", 0, ils(12000), true, 0, 10000, verdictOverPayment},
		{"over the payment, all already known", 10000, ils(12000), false, 10000, 10000, verdictOverPayment},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := decide(tc.known, 10000, "ILS", tc.total)
			if v.record != tc.record || v.alert != tc.alert || (tc.record && (v.from != tc.from || v.to != tc.to)) {
				t.Fatalf("decide = %+v; want record=%v %d-%d alert=%q", v, tc.record, tc.from, tc.to, tc.alert)
			}
		})
	}
}

// Over the payment: `to` is clamped before the id is built, so the second
// pass finds arena's books equal to the clamped total and mints nothing.
func TestSweep_OverPaymentIsRecordedOnce(t *testing.T) {
	h := newHarness(t)
	h.payment("o-over", 10000, 0, `{"order_id":"o-over","status":4,"amount":200,"refunded":120,"currency_display":"ILS"}`)
	s := h.sweeper()
	for i := 0; i < 3; i++ {
		if _, _, err := s.Run(t.Context(), uuid.Nil); err != nil {
			t.Fatal(err)
		}
	}
	if len(h.eng.events) != 1 || h.eng.events[0].ProviderRefundID != "allpay-dash:o-over:0-10000" || h.eng.events[0].AmountMinor != 10000 {
		t.Fatalf("events = %+v; want one clamped to the payment", h.eng.events)
	}
	if len(h.al.raised) == 0 || h.al.raised[0].Fingerprint[len(h.al.raised[0].Fingerprint)-len(verdictOverPayment):] != verdictOverPayment {
		t.Fatalf("alerts = %+v; want an over-payment alert", h.al.raised)
	}
}

func TestSweep_CountsUnconfirmedAndNotFound(t *testing.T) {
	h := newHarness(t)
	h.payment("o-1", 10000, 0, `{"order_id":"o-1","status":3,"amount":100,"currency_display":"ILS"}`)
	h.payment("o-2", 10000, 0, `{"order_id":"o-2","status":3,"amount":100,"currency_display":"ILS"}`)
	h.eng.recordFn = func(ev payments.NormalizedEvent) (refunds.DashboardRefund, error) {
		if ev.ProviderChargeRef == "o-1" {
			return refunds.DashboardRefund{Found: true, Unconfirmed: true}, nil
		}
		return refunds.DashboardRefund{}, nil
	}
	rep, _, err := h.sweeper().Run(t.Context(), uuid.Nil)
	if err != nil || rep.Unconfirmed != 1 || rep.NotFound != 1 {
		t.Fatalf("report = %+v, err = %v", rep, err)
	}
}

// The cursor walks the list in id order across passes and wraps around, so
// the payment checked longest ago comes first.
func TestSweep_CursorRotates(t *testing.T) {
	h := newHarness(t)
	var ids []uuid.UUID
	for _, o := range []string{"o-a", "o-b", "o-c"} {
		ids = append(ids, h.payment(o, 10000, 0, `{"order_id":"`+o+`","status":1,"amount":100,"currency_display":"ILS"}`))
	}
	s := New(Options{Store: h.store, Engine: h.eng, Modules: h.mods, Logger: quiet(), MaxPayments: 2})
	rep, next, err := s.Run(t.Context(), uuid.Nil)
	if err != nil || rep.Checked != 2 || next != ids[1] {
		t.Fatalf("first pass = %+v, next %v, %v; want 2 checked and the cursor on the second", rep, next, err)
	}
	rep, next, err = s.Run(t.Context(), next)
	if err != nil || rep.Checked != 1 || next != uuid.Nil {
		t.Fatalf("second pass = %+v, next %v, %v; want the last one and a wrap-around", rep, next, err)
	}
	if got := cursorOf([]byte(`{"after":"` + ids[1].String() + `"}`)); got != ids[1] {
		t.Fatalf("cursorOf = %v", got)
	}
	if got := cursorOf([]byte(`{}`)); got != uuid.Nil {
		t.Fatalf("cursorOf({}) = %v", got)
	}
}
