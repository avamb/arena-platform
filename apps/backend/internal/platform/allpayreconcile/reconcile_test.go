package allpayreconcile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opswatchdog"
)

// memStore keeps the cursors and what was written; the comparison has its own
// tests (judge_test.go) and the SQL its integration test.
type memStore struct {
	configs  []Config
	lastRun  map[uuid.UUID]time.Time
	errs     map[uuid.UUID]string
	rows     map[string]bool
	payments []Payment
	saved    []Finding
	alerted  map[uuid.UUID]bool
	saveErr  error
}

func newMemStore(configs ...Config) *memStore {
	return &memStore{configs: configs, lastRun: map[uuid.UUID]time.Time{}, errs: map[uuid.UUID]string{},
		rows: map[string]bool{}, alerted: map[uuid.UUID]bool{}}
}

func (m *memStore) Configs(context.Context) ([]Config, error) {
	// The one read longest ago first, like the SQL.
	out := append([]Config(nil), m.configs...)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && m.lastRun[out[j].ID].Before(m.lastRun[out[j-1].ID]); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out, nil
}

func (m *memStore) SaveRows(_ context.Context, _ Config, txs []allpay.Transaction, _ time.Time) (int, error) {
	if m.saveErr != nil {
		return 0, m.saveErr
	}
	n := 0
	for _, tx := range txs {
		if strings.HasPrefix(tx.OrderID, "ours") {
			m.rows[tx.ID] = true
			n++
		}
	}
	return n, nil
}

func (m *memStore) SaveCursor(_ context.Context, id uuid.UUID, c Cursor, at time.Time, lastErr string) error {
	for i := range m.configs {
		if m.configs[i].ID == id {
			m.configs[i].Cursor = c
		}
	}
	m.lastRun[id], m.errs[id] = at, lastErr
	return nil
}

func (m *memStore) OpenPayments(_ context.Context, _, after uuid.UUID, _ int) ([]uuid.UUID, error) {
	if after != uuid.Nil {
		return nil, nil
	}
	var ids []uuid.UUID
	for _, p := range m.payments {
		ids = append(ids, p.ID)
	}
	return ids, nil
}

func (m *memStore) Payments(context.Context, uuid.UUID, []uuid.UUID) ([]Payment, error) {
	out := make([]Payment, len(m.payments))
	for i, p := range m.payments {
		p.Rows = append([]Row(nil), p.Rows...)
		for j := range p.Rows {
			p.Rows[j].Alerted = m.alerted[p.Rows[j].ID]
		}
		out[i] = p
	}
	return out, nil
}

func (m *memStore) SaveFindings(_ context.Context, f []Finding) error {
	m.saved = append(m.saved, f...)
	return nil
}

func (m *memStore) MarkAlerted(_ context.Context, id uuid.UUID, _ time.Time) error {
	m.alerted[id] = true
	return nil
}

func (m *memStore) cursor(id uuid.UUID) Cursor {
	for _, c := range m.configs {
		if c.ID == id {
			return c.Cursor
		}
	}
	return Cursor{}
}

// request is one call a fake AllPay received.
type request struct {
	from, to string
	page     int
}

// fakeAllPay answers with `pages` pages of two rows for every window.
type fakeAllPay struct {
	requests []request
	pages    int
	answer   func(n int, r request) (allpay.TransactionPage, error)
}

func (f *fakeAllPay) ListTransactions(_ context.Context, from, to time.Time, page int) (allpay.TransactionPage, error) {
	r := request{day(from), day(to), page}
	f.requests = append(f.requests, r)
	if f.answer != nil {
		return f.answer(len(f.requests), r)
	}
	if f.pages == 0 {
		return allpay.TransactionPage{}, nil
	}
	out := allpay.TransactionPage{Total: 2 * f.pages}
	for i := 0; i < 2; i++ {
		out.Transactions = append(out.Transactions, allpay.Transaction{ID: fmt.Sprintf("%s-%d-%d", r.from, page, i),
			Type: allpay.TransactionPayment, OrderID: []string{"ours", "foreign"}[i], Currency: "ILS"})
	}
	if page < f.pages {
		out.NextPage = page + 1
	}
	return out, nil
}

type fakeAlerts struct {
	fail bool
	sent []opswatchdog.AlertInput
}

func (a *fakeAlerts) BeginPass() {}
func (a *fakeAlerts) Deliver(_ context.Context, in opswatchdog.AlertInput) (bool, error) {
	if a.fail {
		return false, nil
	}
	a.sent = append(a.sent, in)
	return true, nil
}

type schedule struct {
	at  []time.Time
	err error
}

func (s *schedule) ScheduleNext(_ context.Context, at time.Time) error {
	s.at = append(s.at, at)
	return s.err
}

type harness struct {
	store  *memStore
	alerts *fakeAlerts
	apis   map[uuid.UUID]*fakeAllPay
	now    time.Time
	rec    *Reconciler
}

func config(login string) Config {
	return Config{ID: uuid.New(), OrgID: uuid.New(), Mode: "live", Secrets: map[string]string{allpay.SecretMerchantID: login}}
}

func newHarness(configs ...Config) *harness {
	h := &harness{store: newMemStore(configs...), alerts: &fakeAlerts{}, apis: map[uuid.UUID]*fakeAllPay{},
		now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	for _, c := range configs {
		h.apis[c.ID] = &fakeAllPay{}
	}
	h.rec = New(h.options())
	return h
}

func (h *harness) options() Options {
	return Options{Store: h.store, Alerts: h.alerts, Lister: func(c Config) Lister { return h.apis[c.ID] },
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return h.now }}
}

func (h *harness) run(t *testing.T) Report {
	t.Helper()
	rep, err := h.rec.Run(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func TestRun_FirstPassReads31DaysThenTheOverlap(t *testing.T) {
	c := config("pp1")
	h := newHarness(c)
	// 23:30 UTC is already the next day in Israel.
	h.now = time.Date(2026, 12, 19, 23, 30, 0, 0, time.UTC)
	api := h.apis[c.ID]
	api.pages = 3
	rep := h.run(t)
	want := []request{{"2026-11-20", "2026-12-20", 1}, {"2026-11-20", "2026-12-20", 2}, {"2026-11-20", "2026-12-20", 3}}
	if fmt.Sprint(api.requests) != fmt.Sprint(want) {
		t.Fatalf("requests %v, want %v", api.requests, want)
	}
	if rep.Stored != 3 || rep.Foreign != 3 || rep.Configs != 1 || rep.Requests != 3 {
		t.Errorf("report %+v", rep)
	}
	if got := day(h.store.cursor(c.ID).SyncedThrough); got != "2026-12-20" {
		t.Errorf("synced through %s", got)
	}
	api.requests = nil
	h.now = h.now.Add(time.Hour)
	h.run(t)
	if len(api.requests) != 3 || api.requests[0] != (request{"2026-12-17", "2026-12-20", 1}) {
		t.Errorf("second pass: %v", api.requests)
	}
}

func TestRun_LongGapIsReadInWindowsOfAtMost31Days(t *testing.T) {
	c := config("pp1")
	c.Cursor.SyncedThrough = time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	h := newHarness(c)
	h.run(t)
	var last string
	for _, r := range h.apis[c.ID].requests {
		from, _ := time.Parse("2006-01-02", r.from)
		to, _ := time.Parse("2006-01-02", r.to)
		if days := int(to.Sub(from).Hours()/24) + 1; days < 1 || days > 31 {
			t.Errorf("window %s..%s is %d days", r.from, r.to, days)
		}
		if last != "" && r.from > last {
			t.Errorf("days between %s and %s were skipped", last, r.from)
		}
		last = r.to
	}
	if last != "2026-12-20" || h.apis[c.ID].requests[0].from != "2026-09-28" {
		t.Errorf("windows %v", h.apis[c.ID].requests)
	}
}

func TestRun_IncompleteWindowKeepsTheCursor(t *testing.T) {
	c := config("pp1")
	before := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	c.Cursor.SyncedThrough = before
	h := newHarness(c)
	tx := allpay.Transaction{ID: "7", Type: allpay.TransactionPayment, OrderID: "ours"}
	h.apis[c.ID].answer = func(_ int, r request) (allpay.TransactionPage, error) {
		if r.page == 1 {
			return allpay.TransactionPage{Transactions: []allpay.Transaction{tx}, Total: 2, NextPage: 2}, nil
		}
		// The same row slid onto the second page: one is missing.
		return allpay.TransactionPage{Transactions: []allpay.Transaction{tx}, Total: 2}, nil
	}
	if rep := h.run(t); rep.Failed != 1 {
		t.Errorf("report %+v", rep)
	}
	cur := h.store.cursor(c.ID)
	if !cur.SyncedThrough.Equal(before) || !cur.WindowTo.IsZero() || cur.NextPage != 1 || cur.WindowRows != 0 {
		t.Errorf("cursor %+v", cur)
	}
	if !strings.Contains(h.store.errs[c.ID], "incomplete: 1 transactions received, AllPay counts 2") {
		t.Errorf("last error %q", h.store.errs[c.ID])
	}
	// The next pass reads the window again and completes it.
	h.apis[c.ID].answer = func(int, request) (allpay.TransactionPage, error) {
		return allpay.TransactionPage{Transactions: []allpay.Transaction{tx}, Total: 1}, nil
	}
	h.now = h.now.Add(time.Hour)
	h.run(t)
	if day(h.store.cursor(c.ID).SyncedThrough) != "2026-12-20" || h.store.errs[c.ID] != "" {
		t.Errorf("after the repeat: %+v %q", h.store.cursor(c.ID), h.store.errs[c.ID])
	}
}

func TestRun_LimitIsPerLoginAndNobodyStarves(t *testing.T) {
	a, b, other := config("shared"), config("shared"), config("own")
	h := newHarness(a, b, other)
	for _, api := range h.apis {
		api.pages = 30
	}
	h.apis[other.ID].pages = 2
	rep := h.run(t)
	if na, nb := len(h.apis[a.ID].requests), len(h.apis[b.ID].requests); na != RequestsPerMinute || nb != 0 {
		t.Fatalf("shared login: %d + %d requests, want %d + 0", na, nb, RequestsPerMinute)
	}
	if len(h.apis[other.ID].requests) != 2 || rep.Limited != 2 {
		t.Errorf("the other login must be read in full: %d, %+v", len(h.apis[other.ID].requests), rep)
	}
	if cur := h.store.cursor(a.ID); cur.NextPage != 26 || !cur.SyncedThrough.IsZero() || cur.WindowRows != 50 {
		t.Errorf("a's cursor %+v", cur)
	}
	// A pass inside the same minute sends nothing more on that login.
	h.now = h.now.Add(30 * time.Second)
	h.run(t)
	if len(h.apis[a.ID].requests)+len(h.apis[b.ID].requests) != RequestsPerMinute {
		t.Error("the limit of the minute was exceeded by a second pass")
	}
	// An hour later b, never read, goes first; a continues at page 26 after it.
	h.now = h.now.Add(time.Hour)
	h.run(t)
	if len(h.apis[b.ID].requests) != RequestsPerMinute {
		t.Errorf("b read %d pages", len(h.apis[b.ID].requests))
	}
	for i := 0; i < 2; i++ {
		h.now = h.now.Add(time.Hour)
		h.run(t)
	}
	if r := h.apis[a.ID].requests[RequestsPerMinute]; r.page != 26 {
		t.Errorf("a continued at page %d, want 26", r.page)
	}
	for _, id := range []uuid.UUID{a.ID, b.ID} {
		if h.store.cursor(id).SyncedThrough.IsZero() {
			t.Errorf("config %s never completed its window: %+v", id, h.store.cursor(id))
		}
	}
}

func TestRun_RateLimitedStopsTheLoginOnly(t *testing.T) {
	a, b, other := config("shared"), config("shared"), config("own")
	h := newHarness(a, b, other)
	h.apis[a.ID].answer = func(int, request) (allpay.TransactionPage, error) {
		return allpay.TransactionPage{}, &payments.RateLimitedError{RetryAfter: 10 * time.Second}
	}
	rep := h.run(t)
	if len(h.apis[a.ID].requests) != 1 || len(h.apis[b.ID].requests) != 0 || len(h.apis[other.ID].requests) != 1 {
		t.Errorf("requests a=%d b=%d other=%d", len(h.apis[a.ID].requests), len(h.apis[b.ID].requests), len(h.apis[other.ID].requests))
	}
	if rep.Failed != 1 || !strings.Contains(h.store.errs[a.ID], "rate limiting") {
		t.Errorf("report %+v, last error %q", rep, h.store.errs[a.ID])
	}
}

func TestRun_OneFailureDoesNotStopTheOthers(t *testing.T) {
	bad, good := config("bad"), config("good")
	h := newHarness(bad, good)
	long := strings.Repeat("x", 2000)
	h.apis[bad.ID].answer = func(int, request) (allpay.TransactionPage, error) {
		return allpay.TransactionPage{}, errors.New(long)
	}
	// What was already stored for the failing one is still reported.
	p := Payment{ID: uuid.New(), OrgID: bad.OrgID, State: "succeeded", Amount: 100, Currency: "ILS", OrderNumber: 77,
		OrderRef: "ours", Rows: []Row{{ID: uuid.New(), TxID: "5", Type: allpay.TransactionRefund, AmountMinor: -100, Currency: "ILS",
			OccurredAt: h.now, Finding: FindingPending}}}
	h.store.payments = []Payment{p}
	rep := h.run(t)
	if rep.Failed != 1 || rep.Configs != 1 || len(h.apis[good.ID].requests) != 1 {
		t.Errorf("report %+v", rep)
	}
	if n := len([]rune(h.store.errs[bad.ID])); n == 0 || n > 500 {
		t.Errorf("last error has %d runes", n)
	}
	if len(h.alerts.sent) != 1 || h.alerts.sent[0].Details["arena_order"] != "77" {
		t.Errorf("alerts %+v", h.alerts.sent)
	}
}

func TestRun_UndeliveredAlertIsRetriedOnceDelivered(t *testing.T) {
	c := config("pp1")
	h := newHarness(c)
	h.store.payments = []Payment{{ID: uuid.New(), OrgID: c.OrgID, State: "succeeded", Amount: 100, Currency: "ILS",
		Rows: []Row{{ID: uuid.New(), TxID: "5", Type: allpay.TransactionRefund, AmountMinor: -100, Currency: "ILS",
			OccurredAt: h.now, Finding: FindingPending}}}}
	h.alerts.fail = true
	if rep := h.run(t); rep.AlertFailed != 1 || len(h.store.alerted) != 0 {
		t.Fatalf("failed send: %+v, marked %v", rep, h.store.alerted)
	}
	h.alerts.fail = false
	for i := 0; i < 3; i++ {
		h.now = h.now.Add(time.Hour)
		h.run(t)
	}
	if len(h.alerts.sent) != 1 || len(h.store.alerted) != 1 {
		t.Errorf("sent %d, marked %d; want one each", len(h.alerts.sent), len(h.store.alerted))
	}
}

func TestRun_UnknownTypeIsCountedNotStored(t *testing.T) {
	c := config("pp1")
	h := newHarness(c)
	h.apis[c.ID].answer = func(int, request) (allpay.TransactionPage, error) {
		return allpay.TransactionPage{Total: 2, Transactions: []allpay.Transaction{
			{ID: "1", Type: "commission", OrderID: "ours"}, {ID: "2", Type: allpay.TransactionRefund, OrderID: "ours"}}}, nil
	}
	if rep := h.run(t); rep.UnknownType != 1 || rep.Stored != 1 || rep.Foreign != 0 || h.store.rows["1"] {
		t.Errorf("report %+v, rows %v", rep, h.store.rows)
	}
	if h.store.cursor(c.ID).SyncedThrough.IsZero() {
		t.Error("an unknown type must not block the window")
	}
}

func TestHandler_AlwaysSchedulesTheNextPass(t *testing.T) {
	h := newHarness(config("pp1"))
	s := &schedule{}
	o := h.options()
	o.Scheduler = s
	if err := NewHandler(o)(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	o.Store = nil // the pass itself fails
	if err := NewHandler(o)(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if len(s.at) != 2 || !s.at[0].Equal(h.now.Add(time.Hour)) {
		t.Errorf("scheduled %v", s.at)
	}
	s.err = errors.New("no database")
	if err := NewHandler(o)(t.Context(), nil); err == nil {
		t.Error("a failed schedule must be an error, or the chain ends silently")
	}
}

// The pass must end before the worker takes the job for dead (5 minutes).
func TestDefaults_StayBelowTheLimits(t *testing.T) {
	if DefaultPassTimeout >= 5*time.Minute || DefaultReadTimeout >= DefaultPassTimeout || DefaultCallTimeout >= DefaultReadTimeout {
		t.Error("timeouts out of order")
	}
	if RequestsPerMinute >= 30 {
		t.Error("AllPay allows 30 requests a minute")
	}
}
