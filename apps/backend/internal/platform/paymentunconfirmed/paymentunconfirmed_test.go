package paymentunconfirmed

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

type fakeStore struct {
	mu      sync.Mutex
	due     []Candidate
	dueErr  error
	panics  bool
	configs []Config
	saved   map[uuid.UUID]Result
}

func (s *fakeStore) Due(context.Context, []string, time.Time, int) ([]Candidate, error) {
	if s.panics {
		panic("boom")
	}
	return s.due, s.dueErr
}
func (s *fakeStore) Configs(context.Context, uuid.UUID, string) ([]Config, error) {
	return s.configs, nil
}
func (s *fakeStore) Save(_ context.Context, id uuid.UUID, r Result) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.saved == nil {
		s.saved = map[uuid.UUID]Result{}
	}
	s.saved[id] = r
	return nil
}

type fakeScheduler struct{ runs int }

func (s *fakeScheduler) ScheduleNext(ctx context.Context, _ time.Time) error {
	s.runs++
	return ctx.Err()
}

func stripeConfig(key string) Config {
	return Config{ID: uuid.New(), Mode: "live", Secrets: map[string]string{"api_key": key}}
}

func TestProviders_AllPayHasItsOwnReconcile(t *testing.T) {
	got := Providers()
	if !slices.Contains(got, "stripe") || !slices.Contains(got, "flitt") || !slices.Contains(got, "payplus") || slices.Contains(got, "allpay") {
		t.Fatalf("Providers() = %v", got)
	}
}

func TestHandler_SchedulesNextRunWhateverHappens(t *testing.T) {
	for name, st := range map[string]*fakeStore{
		"ok": {}, "failed": {dueErr: errors.New("db down")}, "panicked": {panics: true},
	} {
		sch := &fakeScheduler{}
		ctx, cancel := context.WithCancel(t.Context())
		cancel() // the worker is shutting down
		if err := NewHandler(Options{Store: st, Scheduler: sch})(ctx, nil); err != nil || sch.runs != 1 {
			t.Errorf("%s: err %v, scheduled %d", name, err, sch.runs)
		}
	}
}

// TestHandler_TriesEveryConfiguration: the payment belongs to a configuration
// that is neither the first nor the only one with keys.
func TestHandler_TriesEveryConfiguration(t *testing.T) {
	var keys []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Lock()
		keys = append(keys, key)
		mu.Unlock()
		if key != "sk_retired" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprint(w, `{"error":{"code":"resource_missing","message":"No such session, ask buyer@example.com"}}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"id":"cs_1","status":"complete","payment_status":"paid"}`)
	}))
	defer srv.Close()
	retired := stripeConfig("sk_retired")
	row := Candidate{PaymentIntentID: uuid.New(), OrgID: uuid.New(), Provider: "stripe", Reference: "cs_1"}
	st := &fakeStore{due: []Candidate{row}, configs: []Config{stripeConfig("sk_new"), stripeConfig(""), retired}}
	run := NewHandler(Options{Store: st, Modules: payments.Options{StripeAPIBaseURL: srv.URL}})
	if err := run(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	got := st.saved[row.PaymentIntentID]
	if got.Outcome != OutcomePaid || got.ConfigID == nil || *got.ConfigID != retired.ID || got.Next != nil {
		t.Fatalf("saved %+v", got)
	}
	if !slices.Equal(keys, []string{"sk_new", "sk_retired"}) {
		t.Fatalf("asked with %v", keys)
	}
	// The next question goes to the configuration that answered.
	keys = nil
	st.due[0].ConfigID = &retired.ID
	_ = run(t.Context(), nil)
	if !slices.Equal(keys, []string{"sk_retired"}) {
		t.Fatalf("asked again with %v", keys)
	}
	// Nobody knows it: an error, without the address in the provider's text.
	st.configs, st.due[0].ConfigID, st.due[0].Attempts = st.configs[:2], nil, 6
	_ = run(t.Context(), nil)
	got = st.saved[row.PaymentIntentID]
	if got.Outcome != OutcomeError || got.Error == "" || strings.Contains(got.Error, "buyer@example.com") {
		t.Fatalf("saved %+v", got)
	}
	if gap := got.Next.Sub(got.At); gap != maxErrorGap {
		t.Fatalf("after a failure the next question is in %s, want %s", gap, maxErrorGap)
	}
}

func TestHandler_GapsGrowAndClosedPagesStop(t *testing.T) {
	answer := `{"id":"cs_1","status":"open","payment_status":"unpaid"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, answer) }))
	defer srv.Close()
	row := Candidate{PaymentIntentID: uuid.New(), Provider: "stripe", Reference: "cs_1"}
	st := &fakeStore{configs: []Config{stripeConfig("sk")}}
	run := NewHandler(Options{Store: st, Modules: payments.Options{StripeAPIBaseURL: srv.URL}})
	for attempts, want := range map[int]time.Duration{0: 5 * time.Minute, 1: 10 * time.Minute, 2: 30 * time.Minute, 3: time.Hour, 50: 6 * time.Hour} {
		row.Attempts = attempts
		st.due = []Candidate{row}
		_ = run(t.Context(), nil)
		got := st.saved[row.PaymentIntentID]
		if got.Outcome != OutcomeOpen || got.Next == nil || got.Next.Sub(got.At) != want {
			t.Errorf("after %d questions: %+v, want a gap of %s", attempts, got, want)
		}
	}
	answer = `{"id":"cs_1","status":"expired","payment_status":"unpaid"}`
	_ = run(t.Context(), nil)
	if got := st.saved[row.PaymentIntentID]; got.Outcome != OutcomeClosedUnpaid || got.Next != nil {
		t.Errorf("an expired page: %+v", got)
	}
	st.due[0].Reference = "pi_1"
	_ = run(t.Context(), nil)
	if got := st.saved[row.PaymentIntentID]; got.Outcome != OutcomeNotAPage || got.Next != nil {
		t.Errorf("not a page: %+v", got)
	}
}

// hangingCalls counts the calls to the hanging provider where they are made. The
// stub server cannot do it: the client gives up and starts the next call before
// the handler of the previous one has returned.
type hangingCalls struct {
	next             http.RoundTripper
	now, most, calls atomic.Int32
}

func (h *hangingCalls) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.Contains(r.URL.Path, "status/order_id") { // the other provider
		return h.next.RoundTrip(r)
	}
	h.calls.Add(1)
	n := h.now.Add(1)
	defer h.now.Add(-1)
	for m := h.most.Load(); n > m && !h.most.CompareAndSwap(m, n); m = h.most.Load() {
	}
	return h.next.RoundTrip(r)
}

// TestHandler_HangingProviderIsLeftAlone: the worker does one job at a time, so
// a provider that gives no answers costs a run a few seconds at most, and the
// payments of another provider are still asked about.
func TestHandler_HangingProviderIsLeftAlone(t *testing.T) {
	if runBudget > 12*time.Second || DefaultCallTimeout > 4*time.Second {
		t.Errorf("a run may take %s and a call %s", runBudget, DefaultCallTimeout)
	}
	const atOnce = 4 // written out: the limit must not move with the constant
	// The payment modules call through the default transport.
	hanging := &hangingCalls{next: http.DefaultTransport}
	http.DefaultTransport = hanging
	t.Cleanup(func() { http.DefaultTransport = hanging.next })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "status/order_id") {
			_, _ = fmt.Fprint(w, `{"response":{"response_status":"success","order_status":"created"}}`)
			return
		}
		<-r.Context().Done() // the provider hangs
	}))
	defer srv.Close()
	cfg := stripeConfig("sk")
	cfg.Secrets["merchant_id"], cfg.Secrets["payment_key"] = "1", "k"
	st := &fakeStore{configs: []Config{cfg}}
	for i := range 30 {
		st.due = append(st.due, Candidate{PaymentIntentID: uuid.New(), Provider: "stripe", Reference: fmt.Sprintf("cs_%d", i)})
	}
	other := Candidate{PaymentIntentID: uuid.New(), Provider: "flitt", Reference: "order-1"}
	st.due = append(st.due, other)
	const timeout = time.Second
	start := time.Now()
	_ = NewHandler(Options{Store: st, CallTimeout: timeout,
		Modules: payments.Options{StripeAPIBaseURL: srv.URL, FlittAPIBaseURL: srv.URL}})(t.Context(), nil)
	if n := hanging.calls.Load(); n < maxUnreachable || n >= maxUnreachable+atOnce || hanging.most.Load() > atOnce {
		t.Fatalf("the hanging provider was called %d times, %d at once", n, hanging.most.Load())
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("the run took %s", took)
	}
	if st.saved[other.PaymentIntentID].Outcome != OutcomeOpen {
		t.Fatalf("the other provider's payment: %+v", st.saved[other.PaymentIntentID])
	}
	// Only the payments that were asked about are saved; the rest stay due.
	if len(st.saved) != int(hanging.calls.Load())+1 {
		t.Fatalf("saved %d payments after %d calls", len(st.saved), hanging.calls.Load())
	}
}

// TestHandler_AccountInUseDecides: a retired configuration whose key is dead
// does not turn an unpaid page into an error once the configuration in use
// answered that nobody paid.
func TestHandler_AccountInUseDecides(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("api-key") == "dead" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = fmt.Fprint(w, `{"message":"MISSING API_KEY"}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"results":{"status":"success","code":0},"data":[]}`)
	}))
	defer srv.Close()
	config := func(key string, inUse bool) Config {
		return Config{ID: uuid.New(), Mode: "live", InUse: inUse,
			Secrets: map[string]string{"api_key": key, "secret_key": "s", "payment_page_uid": "p"}}
	}
	test := func(c Config) Config { c.Mode = "test"; return c }
	row := Candidate{PaymentIntentID: uuid.New(), Provider: "payplus", Reference: "page-1"}
	for _, tc := range []struct {
		name    string
		configs []Config
		want    string
	}{
		{"in use answered, retired is dead", []Config{config("good", true), config("dead", false)}, OutcomeOpen},
		{"retired is asked first", []Config{config("dead", false), config("good", true)}, OutcomeOpen},
		{"live in use is dead, test in use answered", []Config{config("dead", true), config("good", true)}, OutcomeError},
		{"in use is dead, retired answered", []Config{config("dead", true), config("good", false)}, OutcomeError},
		{"live switched off and dead, test in use answered", []Config{config("dead", false), test(config("good", true))}, OutcomeError},
		{"test only", []Config{test(config("good", true)), test(config("dead", false))}, OutcomeOpen},
	} {
		st := &fakeStore{due: []Candidate{row}, configs: tc.configs}
		_ = NewHandler(Options{Store: st, Modules: payments.Options{PayPlusAPIBaseURL: srv.URL}})(t.Context(), nil)
		if got := st.saved[row.PaymentIntentID]; got.Outcome != tc.want {
			t.Errorf("%s: %+v, want %s", tc.name, got, tc.want)
		}
	}
}

// TestHandler_StartedWithDecides: only the account a payment was started with
// can say that nobody paid; another merchant's does not know the payment.
func TestHandler_StartedWithDecides(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("api-key") == "dead" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = fmt.Fprint(w, `{"message":"MISSING API_KEY"}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"results":{"status":"success","code":0},"data":[]}`)
	}))
	defer srv.Close()
	for _, tc := range []struct{ own, want string }{{"good", OutcomeOpen}, {"dead", OutcomeError}, {"", OutcomeError}} {
		config := func(key string, inUse bool) Config {
			return Config{ID: uuid.New(), Mode: "live", InUse: inUse, Secrets: map[string]string{"api_key": key, "secret_key": "s", "payment_page_uid": "p"}}
		}
		own, now := config(tc.own, false), config("another", true)
		row := Candidate{PaymentIntentID: uuid.New(), Provider: "payplus", Reference: "page-1", StartedWith: &own.ID, ConfigID: &now.ID}
		st := &fakeStore{due: []Candidate{row}, configs: []Config{now, own}}
		_ = NewHandler(Options{Store: st, Modules: payments.Options{PayPlusAPIBaseURL: srv.URL}})(t.Context(), nil)
		if got := st.saved[row.PaymentIntentID]; got.Outcome != tc.want {
			t.Errorf("own key %q: %+v, want %s", tc.own, got, tc.want)
		}
	}
}
