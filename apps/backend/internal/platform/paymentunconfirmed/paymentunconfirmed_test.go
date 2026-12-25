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

func TestHandler_BoundsCallsAndTime(t *testing.T) {
	var now, most atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		n := now.Add(1)
		defer now.Add(-1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		<-r.Context().Done() // the provider hangs
	}))
	defer srv.Close()
	st := &fakeStore{configs: []Config{stripeConfig("sk")}}
	for i := range 12 {
		st.due = append(st.due, Candidate{PaymentIntentID: uuid.New(), Provider: "stripe", Reference: fmt.Sprintf("cs_%d", i)})
	}
	start := time.Now()
	_ = NewHandler(Options{Store: st, CallTimeout: 50 * time.Millisecond,
		Modules: payments.Options{StripeAPIBaseURL: srv.URL}})(t.Context(), nil)
	if len(st.saved) != 12 || most.Load() > concurrency || time.Since(start) > 20*time.Second {
		t.Fatalf("saved %d, at once %d, took %s", len(st.saved), most.Load(), time.Since(start))
	}
	for _, r := range st.saved {
		if r.Outcome != OutcomeError || r.Next == nil {
			t.Fatalf("a hanging provider: %+v", r)
		}
	}
}
