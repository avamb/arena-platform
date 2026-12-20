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

func (m *memStore) OwnOrders(_ context.Context, _ Config, refs []string) (map[string]bool, error) {
	own := map[string]bool{}
	for _, ref := range refs {
		own[ref] = strings.HasPrefix(ref, "ours")
	}
	return own, nil
}

func (m *memStore) SaveCursor(ctx context.Context, id uuid.UUID, c Cursor, at time.Time, complete bool, lastErr string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	for i := range m.configs {
		if m.configs[i].ID == id {
			m.configs[i].Cursor, m.configs[i].LastError = c, lastErr
			if complete || m.configs[i].CompleteAt.IsZero() {
				m.configs[i].CompleteAt = at
			}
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
	testMode bool
	modeErr  error
	modeAsks int
}

func (f *fakeAllPay) LoginInTestMode(context.Context) (bool, error) {
	f.modeAsks++
	return f.testMode, f.modeErr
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

// fakeStanding is the alert engine: which alerts are open, and every message.
type fakeStanding struct {
	open     map[string]opswatchdog.AlertInput
	raised   int
	resolved []string
}

func (s *fakeStanding) BeginPass() {}
func (s *fakeStanding) Raise(_ context.Context, in opswatchdog.AlertInput) error {
	s.open[in.Fingerprint] = in
	s.raised++
	return nil
}
func (s *fakeStanding) Resolve(_ context.Context, fingerprint, _ string) error {
	if _, ok := s.open[fingerprint]; ok {
		delete(s.open, fingerprint)
		s.resolved = append(s.resolved, fingerprint)
	}
	return nil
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
	stands *fakeStanding
	apis   map[uuid.UUID]*fakeAllPay
	now    time.Time
	rec    *Reconciler
}

func config(login string) Config {
	return Config{ID: uuid.New(), OrgID: uuid.New(), Mode: "live", Secrets: map[string]string{allpay.SecretMerchantID: login}}
}

func newHarness(configs ...Config) *harness {
	h := &harness{store: newMemStore(configs...), alerts: &fakeAlerts{}, stands: &fakeStanding{open: map[string]opswatchdog.AlertInput{}}, apis: map[uuid.UUID]*fakeAllPay{},
		now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	for _, c := range configs {
		h.apis[c.ID] = &fakeAllPay{}
	}
	h.rec = New(h.options())
	return h
}

func (h *harness) options() Options {
	return Options{Store: h.store, Alerts: h.alerts, Standing: h.stands, Lister: func(c Config) Lister { return h.apis[c.ID] },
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

var errSilent = fmt.Errorf("%w: no answer", payments.ErrProviderUnreachable)

func silentAPI(int, request) (allpay.TransactionPage, error) {
	return allpay.TransactionPage{}, errSilent
}

// AllPay does not answer: the pass ends after two configurations, and the next
// one starts with those it left out.
func TestRun_TwoSilentConfigurationsEndTheReading(t *testing.T) {
	var cs []Config
	for i := range 5 {
		cs = append(cs, config(fmt.Sprint(i)))
	}
	h := newHarness(cs...)
	asked := func() (out string) {
		for _, c := range cs {
			out += fmt.Sprint(len(h.apis[c.ID].requests) + h.apis[c.ID].modeAsks)
		}
		return out
	}
	h.apis[cs[0].ID].answer = silentAPI  // gettransactions hangs
	h.apis[cs[1].ID].modeErr = errSilent // checkkeys already hangs
	// What is stored of a configuration left out is still reported.
	h.store.payments = []Payment{{ID: uuid.New(), OrgID: cs[4].OrgID, State: "succeeded", Amount: 100, Currency: "ILS",
		Rows: []Row{{ID: uuid.New(), TxID: "5", Type: allpay.TransactionRefund, AmountMinor: -100, Currency: "ILS",
			OccurredAt: h.now, Finding: FindingPending}}}}
	rep := h.run(t)
	if got := asked(); got != "21000" || rep.Unread != 3 || rep.Failed != 2 || len(h.alerts.sent) != 1 {
		t.Fatalf("calls per configuration %s, report %+v, %d alerts", got, rep, len(h.alerts.sent))
	}
	h.now = h.now.Add(time.Hour)
	if rep = h.run(t); asked() != "42222" || rep.Unread != 0 {
		t.Errorf("the next pass: calls %s, report %+v", asked(), rep)
	}
	for _, c := range cs[2:] {
		if h.store.cursor(c.ID).SyncedThrough.IsZero() {
			t.Errorf("configuration %s was not read in the next pass", c.Secrets[allpay.SecretMerchantID])
		}
	}
}

// A refusal, a rate limit and a good answer show that AllPay is there.
func TestRun_OnlySilenceInARowEndsTheReading(t *testing.T) {
	for name, between := range map[string]error{
		"good answer": nil, "refused": &allpay.APIError{Code: 3, Message: "Incorrect signature"}, "429": &payments.RateLimitedError{},
	} {
		t.Run(name, func(t *testing.T) {
			a, b, c, d := config("a"), config("b"), config("c"), config("d")
			h := newHarness(a, b, c, d)
			h.apis[a.ID].answer, h.apis[c.ID].answer = silentAPI, silentAPI
			h.apis[b.ID].answer = func(int, request) (allpay.TransactionPage, error) { return allpay.TransactionPage{}, between }
			if rep := h.run(t); rep.Unread != 0 || len(h.apis[d.ID].requests) != 1 {
				t.Errorf("report %+v, the last configuration has %d requests", rep, len(h.apis[d.ID].requests))
			}
		})
	}
}

// hangingAllPay answers nothing until the call is cut off.
type hangingAllPay struct{ calls *int }

func (f hangingAllPay) LoginInTestMode(ctx context.Context) (bool, error) {
	*f.calls++
	<-ctx.Done()
	return false, errSilent
}

func (f hangingAllPay) ListTransactions(ctx context.Context, _, _ time.Time, _ int) (allpay.TransactionPage, error) {
	_, err := f.LoginInTestMode(ctx)
	return allpay.TransactionPage{}, err
}

// Calls and passes are cut off; a configuration the pass itself cut off still
// goes to the end of the queue.
func TestRun_IsBoundedInTime(t *testing.T) {
	c := config("pp1")
	h := newHarness(c)
	calls := 0
	o := h.options()
	o.Lister = func(Config) Lister { return hangingAllPay{&calls} }
	o.CallTimeout = 10 * time.Millisecond
	if rep, err := New(o).Run(t.Context()); err != nil || rep.Failed != 1 || calls != 1 {
		t.Errorf("call timeout: %+v, %v, %d calls", rep, err, calls)
	}
	h.store.lastRun = map[uuid.UUID]time.Time{}
	o.CallTimeout, o.PassTimeout = time.Hour, 10*time.Millisecond
	if rep, err := New(o).Run(t.Context()); err != nil || rep.Failed != 1 || h.store.lastRun[c.ID].IsZero() {
		t.Errorf("pass timeout: %+v, %v, last run %v", rep, err, h.store.lastRun)
	}
}

// A row of another site that cannot be read does not stop the window; a row of
// arena's own payment does, and nothing of its page is stored.
func TestRun_UnreadableRows(t *testing.T) {
	good := allpay.Transaction{ID: "1", Type: allpay.TransactionPayment, OrderID: "ours-1"}
	page := func(order string) func(int, request) (allpay.TransactionPage, error) {
		return func(int, request) (allpay.TransactionPage, error) {
			return allpay.TransactionPage{Total: 3, Transactions: []allpay.Transaction{good,
				{Problem: "transaction_id is missing or not a number", OrderID: "WC-1"},
				{ID: "3", Problem: "amount is missing or not an exact amount", OrderID: order}}}, nil
		}
	}
	for order, ok := range map[string]bool{"WC-2": true, "": true, "ours-3": false} {
		t.Run("order "+order, func(t *testing.T) {
			c := config("pp1")
			h := newHarness(c)
			h.apis[c.ID].answer = page(order)
			rep := h.run(t)
			if complete := !h.store.cursor(c.ID).SyncedThrough.IsZero(); complete != ok || h.store.rows["1"] != ok || h.store.rows["3"] {
				t.Errorf("window complete %v, stored %v, want complete %v", complete, h.store.rows, ok)
			}
			if ok && (rep.Unreadable != 2 || rep.Failed != 0) || !ok && rep.Failed != 1 {
				t.Errorf("report %+v", rep)
			}
			if text := h.store.errs[c.ID]; !ok && (!strings.Contains(text, "ours-3") || !strings.Contains(text, "amount")) {
				t.Errorf("last error %q", text)
			}
		})
	}
}

// A test configuration: compared and stored, nobody is told.
func TestRun_TestConfigurationRaisesNoMovementAlert(t *testing.T) {
	c := config("pp1")
	c.Mode = "test"
	h := newHarness(c)
	h.apis[c.ID].testMode = true
	h.store.payments = []Payment{{ID: uuid.New(), OrgID: c.OrgID, State: "succeeded", Amount: 100, Currency: "ILS",
		Rows: []Row{{ID: uuid.New(), TxID: "5", Type: allpay.TransactionRefund, AmountMinor: -100, Currency: "ILS",
			OccurredAt: h.now, Finding: FindingPending}}}}
	rep := h.run(t)
	if len(h.alerts.sent) != 0 || rep.Found != 0 || len(h.store.saved) != 1 || h.store.saved[0].Finding != FindingUnexplained {
		t.Errorf("alerts %v, report %+v, saved %+v", h.alerts.sent, rep, h.store.saved)
	}
	if h.stands.raised != 0 || h.apis[c.ID].modeAsks != 0 {
		t.Errorf("a test configuration was asked for its mode %d times, %d alerts", h.apis[c.ID].modeAsks, h.stands.raised)
	}
}

// The live login is in test mode: one open alert, closed when the switch is
// off. No answer and a refusal change nothing.
func TestRun_LiveLoginInTestMode(t *testing.T) {
	c := config("pp1")
	h := newHarness(c)
	api := h.apis[c.ID]
	key := "allpay_live_in_test_mode:" + c.OrgID.String() + ":" + c.ID.String()
	step := func(test bool, err error, open bool) {
		t.Helper()
		api.testMode, api.modeErr = test, err
		h.now = h.now.Add(time.Hour)
		asked := api.modeAsks
		h.run(t)
		if _, got := h.stands.open[key]; got != open || api.modeAsks != asked+1 {
			t.Fatalf("test mode %v, error %v: alert open %v, want %v; %d questions", test, err, got, open, api.modeAsks-asked)
		}
	}
	step(false, nil, false)
	step(true, nil, true)
	if in := h.stands.open[key]; in.Title != "Live AllPay configuration is in test mode, sales are blocked" ||
		in.Details["config_id"] != c.ID.String() || in.Details["org_id"] != c.OrgID.String() {
		t.Errorf("alert %+v", in)
	}
	step(false, errSilent, true)
	step(false, &allpay.APIError{Code: 3}, true)
	if n := len(api.requests); n != 3 {
		t.Errorf("%d readings; a refused question must not stop the reading, silence must", n)
	}
	step(false, nil, false)
	if len(h.stands.resolved) != 1 {
		t.Errorf("resolved %v", h.stands.resolved)
	}
}

// No complete window for over a day, for whatever reason, also when there
// never was one: one open alert with the cleaned error, closed on recovery.
func TestRun_StalledConfigurationIsReported(t *testing.T) {
	c := config("pp1")
	h := newHarness(c)
	api := h.apis[c.ID]
	key := "allpay_reconcile_stalled:" + c.OrgID.String() + ":" + c.ID.String()
	refused := func(int, request) (allpay.TransactionPage, error) {
		return allpay.TransactionPage{}, &allpay.APIError{Code: 5, Message: "Login incorrect\x00 for dana@example.test"}
	}
	pass := func(after time.Duration) bool {
		h.now = h.now.Add(after)
		h.run(t)
		_, open := h.stands.open[key]
		return open
	}
	api.answer = refused
	if pass(0) || pass(StalledAfter) {
		t.Fatal("a day has not passed yet")
	}
	if !pass(time.Minute) {
		t.Fatal("a configuration that never completed a window is not reported")
	}
	d := h.stands.open[key].Details
	if text, _ := d["last_error"].(string); !strings.Contains(text, "Login incorrect") || strings.ContainsAny(text, "\x00@") ||
		d["config_id"] != c.ID.String() || d["org_id"] != c.OrgID.String() {
		t.Errorf("details %+v", d)
	}
	api.answer = nil
	if pass(time.Hour) || len(h.stands.resolved) != 1 {
		t.Fatalf("recovered: open %v, resolved %v", h.stands.open, h.stands.resolved)
	}
	api.answer = silentAPI
	if pass(StalledAfter) || !pass(time.Minute) {
		t.Error("stalled after a complete window is not reported")
	}
}

// The worker runs nothing else during a pass.
func TestDefaults_StayBelowTheLimits(t *testing.T) {
	if DefaultPassTimeout > time.Minute || DefaultCallTimeout > 8*time.Second || DefaultReadTimeout >= DefaultPassTimeout || DefaultCallTimeout >= DefaultReadTimeout {
		t.Error("timeouts out of order")
	}
	if RequestsPerMinute >= 30 {
		t.Error("AllPay allows 30 requests a minute")
	}
}
