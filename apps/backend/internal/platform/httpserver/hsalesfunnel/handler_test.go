package hsalesfunnel

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesfunnel"
)

func TestBuild_NineStepsWithShares(t *testing.T) {
	link := uuid.New()
	code, label := "abc2345", "Poster"
	out := Build(Input{
		EventID: evPtr(),
		From:    time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
		To:      time.Date(2026, 10, 30, 0, 0, 0, 0, time.UTC),
		Client: []gen.SalesFunnelClientRow{
			{Step: "view", UTMSource: "", UTMCampaign: "", Hits: 80, SuspectHits: 5},
			{Step: "view", UTMSource: "ig", UTMCampaign: "spring", Hits: 20},
			{Step: "session_open", UTMSource: "ig", UTMCampaign: "spring", Hits: 10},
			{Step: "tickets_click", Hits: 70},
			{Step: "session_open", Hits: 40},
			{Step: "seats_chosen", Hits: 25},
			{Step: "add_payment_info", Hits: 8},
		},
		Server: []gen.FunnelServerRow{
			{UTMSource: "ig", UTMCampaign: "spring", SalesLinkID: &link, SalesLinkCode: &code, SalesLinkLabel: &label, Currency: "EUR", Started: 4, Terms: 4, PaymentOpen: 3, Paid: 2, Revenue: 5400},
			{Currency: "EUR", Started: 6, PaymentOpen: 5, Paid: 4, Revenue: 9000},
			{Currency: "CZK", Started: 1, PaymentOpen: 1, Paid: 1, Revenue: 70000},
		},
		ServerTotals: gen.FunnelServerTotals{Started: 11, Terms: 10, PaymentOpen: 9, Paid: 7},
		Sessions: []gen.EventFunnelSession{
			{ID: uuid.New(), StartAt: time.Date(2026, 12, 1, 19, 0, 0, 0, time.UTC), Status: "scheduled", Timezone: strPtr("Europe/Prague")},
		},
	})
	// view, tickets_click, session_open, seats_chosen, checkout_start,
	// accept_terms, payment_open, add_payment_info, paid
	want := []int64{100, 70, 50, 25, 11, 10, 9, 8, 7}
	wantNames := "view,tickets_click,session_open,seats_chosen,checkout_start,accept_terms,payment_open,add_payment_info,paid"
	if len(out.Steps) != 9 {
		t.Fatalf("steps = %d; want 9", len(out.Steps))
	}
	var names []string
	for _, st := range out.Steps {
		names = append(names, st.Step)
	}
	if got := strings.Join(names, ","); got != wantNames {
		t.Fatalf("step order = %s; want %s", got, wantNames)
	}
	for i, w := range want {
		if out.Steps[i].Count == nil || *out.Steps[i].Count != w {
			t.Errorf("step %s count = %v; want %d", out.Steps[i].Step, out.Steps[i].Count, w)
		}
	}
	if out.Steps[0].SuspectCount != 5 {
		t.Errorf("view suspect = %d; want 5", out.Steps[0].SuspectCount)
	}
	if out.Steps[0].ShareOfPrevious != nil {
		t.Error("the first step has no share")
	}
	if s := out.Steps[1].ShareOfPrevious; s == nil || *s != 0.7 {
		t.Errorf("tickets_click share = %v; want 0.7", s)
	}
	if s := out.Steps[8].ShareOfPrevious; s == nil || *s != 7.0/8.0 {
		t.Errorf("paid share = %v; want the share of add_payment_info", s)
	}
	if out.EventID == nil || *out.EventID == "" {
		t.Error("an event funnel names its event")
	}
	if out.Deliveries == nil || len(out.Deliveries) != 0 {
		t.Errorf("deliveries = %#v; want an empty, non-nil list", out.Deliveries)
	}
	if len(out.Revenue) != 2 || out.Revenue[0].Currency != "CZK" || out.Revenue[0].AmountMinor != 70000 ||
		out.Revenue[1].Currency != "EUR" || out.Revenue[1].AmountMinor != 14400 {
		t.Errorf("revenue = %+v", out.Revenue)
	}
	if len(out.Sources) != 2 {
		t.Fatalf("sources = %d; want 2", len(out.Sources))
	}
	if out.Sources[0].UTMSource != "" || *out.Sources[0].Steps[0].Count != 80 {
		t.Errorf("the biggest source first, got %+v", out.Sources[0])
	}
	if len(out.SalesLink) != 1 || out.SalesLink[0].Paid != 2 || out.SalesLink[0].CheckoutStart != 4 || out.SalesLink[0].Revenue[0].AmountMinor != 5400 {
		t.Errorf("sales links = %+v", out.SalesLink)
	}
	if out.Gateway != nil {
		t.Error("no gateway activity: gateway must be null")
	}
	if len(out.Sessions) != 1 || out.Sessions[0].StartAt != "2026-12-01T19:00:00Z" || out.Sessions[0].Timezone == nil || *out.Sessions[0].Timezone != "Europe/Prague" {
		t.Errorf("sessions = %+v; want the session with the zone of its own venue", out.Sessions)
	}
	if out.From != "2026-10-01" || out.To != "2026-10-30" {
		t.Errorf("window = %s..%s", out.From, out.To)
	}
}

func TestBuild_SessionFilterHasNoViewCount(t *testing.T) {
	sid := uuid.New()
	out := Build(Input{
		EventID: evPtr(), SessionID: &sid,
		Client: []gen.SalesFunnelClientRow{{Step: "session_open", Hits: 10}, {Step: "seats_chosen", Hits: 5}},
	})
	if out.Steps[0].Count != nil || out.Steps[1].Count != nil {
		t.Error("view and tickets_click must have no count for one session")
	}
	if out.Steps[2].ShareOfPrevious != nil {
		t.Error("session_open has nothing to be a share of")
	}
	if s := out.Steps[3].ShareOfPrevious; s == nil || *s != 0.5 {
		t.Errorf("seats_chosen share = %v; want 0.5", s)
	}
	if out.SessionID == nil || *out.SessionID != sid.String() {
		t.Errorf("session_id = %v", out.SessionID)
	}
}

func TestBuild_ZeroPreviousStepGivesNoShare(t *testing.T) {
	out := Build(Input{EventID: evPtr(), Client: []gen.SalesFunnelClientRow{{Step: "session_open", Hits: 3}}})
	if out.Steps[2].ShareOfPrevious != nil {
		t.Error("a share over zero views must be null, not infinity")
	}
	if len(out.Revenue) != 0 || len(out.Sources) != 1 {
		t.Errorf("revenue=%v sources=%d", out.Revenue, len(out.Sources))
	}
}

func TestBuild_GatewayStartsAtTheCart(t *testing.T) {
	out := Build(Input{
		EventID:      evPtr(),
		GatewayCarts: 10,
		GatewayOrders: []gen.FunnelGatewayOrderRow{
			{Currency: "ILS", Started: 4, Paid: 2, Revenue: 30000},
		},
	})
	if out.Gateway == nil {
		t.Fatal("gateway must be reported")
	}
	got := out.Gateway.Steps
	if len(got) != 3 || got[0].Step != "seats_chosen" || got[1].Step != "checkout_start" || got[2].Step != "paid" {
		t.Fatalf("gateway steps = %+v", got)
	}
	if *got[0].Count != 10 || *got[1].Count != 4 || *got[2].Count != 2 {
		t.Errorf("gateway counts = %d/%d/%d", *got[0].Count, *got[1].Count, *got[2].Count)
	}
	if got[0].ShareOfPrevious != nil || *got[1].ShareOfPrevious != 0.4 || *got[2].ShareOfPrevious != 0.5 {
		t.Errorf("gateway shares = %v %v %v", got[0].ShareOfPrevious, got[1].ShareOfPrevious, got[2].ShareOfPrevious)
	}
	if out.Gateway.Revenue[0].Currency != "ILS" {
		t.Errorf("gateway revenue = %+v", out.Gateway.Revenue)
	}
	// The gateway must not leak into the main funnel.
	if *out.Steps[4].Count != 0 || *out.Steps[8].Count != 0 {
		t.Error("gateway orders counted in the main funnel")
	}
}

func TestZoneName(t *testing.T) {
	good, bad, empty := "Europe/Prague", "Not/AZone", ""
	if zoneName(&good) != good || zoneName(&bad) != "UTC" || zoneName(&empty) != "UTC" || zoneName(nil) != "UTC" {
		t.Error("zoneName must return the venue zone, else UTC")
	}
}

func strPtr(s string) *string { return &s }

// A buyer who shows up under two sources, or in two currencies, is one buyer in
// the window's own steps: they come from the totals, never from summing rows.
func TestBuild_WindowStepsAreTheTotalsNotTheSumOfRows(t *testing.T) {
	out := Build(Input{
		EventID: evPtr(),
		Server: []gen.FunnelServerRow{
			{UTMSource: "ig", Currency: "EUR", Started: 1, PaymentOpen: 1, Paid: 1, Revenue: 1000},
			{UTMSource: "mail", Currency: "EUR", Started: 1, PaymentOpen: 1, Paid: 0, Revenue: 0},
		},
		ServerTotals: gen.FunnelServerTotals{Started: 1, PaymentOpen: 1, Paid: 1},
	})
	if *out.Steps[4].Count != 1 || *out.Steps[8].Count != 1 {
		t.Errorf("window steps = %d/%d; want the one buyer counted once", *out.Steps[4].Count, *out.Steps[8].Count)
	}
	if len(out.Sources) != 2 || out.Revenue[0].AmountMinor != 1000 {
		t.Errorf("sources=%d revenue=%+v", len(out.Sources), out.Revenue)
	}
}

func evPtr() *uuid.UUID { id := uuid.New(); return &id }

func TestNStepsMatchesTheFunnel(t *testing.T) {
	if nSteps != len(salesfunnel.Steps) {
		t.Fatalf("nSteps = %d; salesfunnel.Steps has %d", nSteps, len(salesfunnel.Steps))
	}
}

func TestBuild_OrganizationFunnelHasNoEvent(t *testing.T) {
	out := Build(Input{
		Client:       []gen.SalesFunnelClientRow{{Step: "view", Hits: 10}, {Step: "tickets_click", Hits: 4}},
		ServerTotals: gen.FunnelServerTotals{Started: 2, Terms: 2, PaymentOpen: 1, Paid: 1},
	})
	if out.EventID != nil || out.SessionID != nil {
		t.Errorf("event_id=%v session_id=%v; want both null", out.EventID, out.SessionID)
	}
	if out.Sessions == nil || len(out.Sessions) != 0 {
		t.Errorf("sessions = %#v; want []", out.Sessions)
	}
	if len(out.Steps) != 9 || *out.Steps[0].Count != 10 || *out.Steps[1].Count != 4 {
		t.Errorf("steps = %+v", out.Steps)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"event_id":null`, `"session_id":null`, `"sessions":[]`, `"deliveries":[]`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("json lacks %s: %s", want, raw)
		}
	}
}

func TestBuild_DeliveriesGroupedAndInFunnelOrder(t *testing.T) {
	out := Build(Input{
		EventID: evPtr(),
		Deliveries: []gen.FunnelDeliveryRow{
			{Kind: "purchase", Provider: "meta", Status: "sent", Count: 5},
			{Kind: "purchase", Provider: "meta", Status: "failed", Count: 1},
			{Kind: "zeta", Provider: "ga4", Status: "skipped", Count: 2},
			{Kind: "view_content", Provider: "ga4", Status: "sent", Count: 9},
			{Kind: "view_content", Provider: "meta", Status: "pending", Count: 3},
			{Kind: "add_to_cart", Provider: "meta", Status: "sent", Count: 4},
			{Kind: "alpha", Provider: "meta", Status: "sent", Count: 1},
		},
	})
	var got []string
	for _, d := range out.Deliveries {
		got = append(got, d.Kind+"/"+d.Provider)
	}
	want := "view_content/ga4,view_content/meta,add_to_cart/meta,purchase/meta,alpha/meta,zeta/ga4"
	if strings.Join(got, ",") != want {
		t.Fatalf("order = %v; want %s", got, want)
	}
	p := out.Deliveries[3]
	if p.Sent != 5 || p.Failed != 1 || p.Pending != 0 || p.Skipped != 0 {
		t.Errorf("purchase/meta = %+v", p)
	}
	if out.Deliveries[1].Pending != 3 || out.Deliveries[5].Skipped != 2 {
		t.Errorf("deliveries = %+v", out.Deliveries)
	}
}

func TestIsDigits(t *testing.T) {
	for in, want := range map[string]bool{"": false, "120210": true, "spring": false, "12a": false} {
		if got := isDigits(in); got != want {
			t.Errorf("isDigits(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestNameCampaigns_LookupErrorLeavesNamesNil(t *testing.T) {
	// A nil-pool Queries fails the lookup; the sources must stay unnamed.
	h := &Handler{queries: gen.New(failingDB{}), logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	src := []Source{{UTMCampaign: "120210"}, {UTMCampaign: "spring"}}
	h.nameCampaigns(context.Background(), uuid.New(), src, false)
	for _, s := range src {
		if s.UTMCampaignName != nil {
			t.Errorf("name set despite a failed lookup: %v", *s.UTMCampaignName)
		}
	}
}

func TestNameCampaigns_NoDigitIDsMakesNoQuery(_ *testing.T) {
	h := &Handler{queries: nil, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h.nameCampaigns(context.Background(), uuid.New(), []Source{{UTMCampaign: "spring"}, {}}, false)
}

// failingDB answers every statement with an error.
type failingDB struct{}

func (failingDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("down")
}
func (failingDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("down")
}
func (failingDB) QueryRow(context.Context, string, ...any) pgx.Row { return nil }

type fakeStore struct {
	names map[string]gen.MetaCampaignNameAged
}

func (f *fakeStore) ListMetaCampaignNamesAged(_ context.Context, _ uuid.UUID, _ []string) (map[string]gen.MetaCampaignNameAged, error) {
	return f.names, nil
}

// fakeRefresher stores a name into the fake store when called.
type fakeRefresher struct {
	calls int
	err   error
	store *fakeStore
}

func (f *fakeRefresher) Refresh(context.Context, uuid.UUID) error {
	f.calls++
	if f.err != nil {
		return f.err
	}
	f.store.names["120210"] = gen.MetaCampaignNameAged{Name: "Spring sale", UpdatedAt: time.Now()}
	return nil
}

func newRefreshHandler(st *fakeStore, fr *fakeRefresher) *Handler {
	h := &Handler{store: st, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), now: time.Now}
	return h.WithCampaignNameRefresher(fr)
}

func TestNameCampaigns_MissingNameIsReadFromMeta(t *testing.T) {
	st := &fakeStore{names: map[string]gen.MetaCampaignNameAged{}}
	fr := &fakeRefresher{store: st}
	h := newRefreshHandler(st, fr)
	src := []Source{{UTMCampaign: "120210"}}
	h.nameCampaigns(context.Background(), uuid.New(), src, false)
	if fr.calls != 1 || src[0].UTMCampaignName == nil || *src[0].UTMCampaignName != "Spring sale" {
		t.Fatalf("calls=%d name=%v", fr.calls, src[0].UTMCampaignName)
	}
}

func TestNameCampaigns_FreshNameMakesNoCall_ForceDoes(t *testing.T) {
	st := &fakeStore{names: map[string]gen.MetaCampaignNameAged{"120210": {Name: "Old", UpdatedAt: time.Now().Add(-time.Hour)}}}
	fr := &fakeRefresher{store: st}
	h := newRefreshHandler(st, fr)
	org := uuid.New()
	h.nameCampaigns(context.Background(), org, []Source{{UTMCampaign: "120210"}}, false)
	if fr.calls != 0 {
		t.Fatalf("fresh name called Meta %d times", fr.calls)
	}
	h.nameCampaigns(context.Background(), org, []Source{{UTMCampaign: "120210"}}, true)
	if fr.calls != 1 {
		t.Fatalf("forced refresh calls = %d", fr.calls)
	}
	// A second forced call within a minute is throttled.
	h.nameCampaigns(context.Background(), org, []Source{{UTMCampaign: "120210"}}, true)
	if fr.calls != 1 {
		t.Fatalf("throttled refresh calls = %d", fr.calls)
	}
}

func TestNameCampaigns_StaleNameIsRefreshed(t *testing.T) {
	st := &fakeStore{names: map[string]gen.MetaCampaignNameAged{"120210": {Name: "Old", UpdatedAt: time.Now().Add(-25 * time.Hour)}}}
	fr := &fakeRefresher{store: st}
	h := newRefreshHandler(st, fr)
	src := []Source{{UTMCampaign: "120210"}}
	h.nameCampaigns(context.Background(), uuid.New(), src, false)
	if fr.calls != 1 || *src[0].UTMCampaignName != "Spring sale" {
		t.Fatalf("calls=%d", fr.calls)
	}
}

func TestNameCampaigns_RefreshFailureLeavesIds(t *testing.T) {
	st := &fakeStore{names: map[string]gen.MetaCampaignNameAged{}}
	fr := &fakeRefresher{store: st, err: errors.New("graph down")}
	h := newRefreshHandler(st, fr)
	src := []Source{{UTMCampaign: "120210"}}
	h.nameCampaigns(context.Background(), uuid.New(), src, false)
	if fr.calls != 1 || src[0].UTMCampaignName != nil {
		t.Fatalf("calls=%d name=%v", fr.calls, src[0].UTMCampaignName)
	}
}

func TestBuild_TrafficKindAndSummary(t *testing.T) {
	out := Build(Input{
		EventID: evPtr(),
		From:    time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
		To:      time.Date(2026, 10, 30, 0, 0, 0, 0, time.UTC),
		Client: []gen.SalesFunnelClientRow{
			{Step: "view", UTMSource: "FB", UTMCampaign: "12345", Hits: 10},
			{Step: "view", UTMSource: "ig", UTMCampaign: "", Hits: 4},
			{Step: "view", UTMSource: "msg", UTMCampaign: "spring", Hits: 2},
			{Step: "view", UTMSource: "newsletter", UTMCampaign: "12345", Hits: 7},
			{Step: "view", Hits: 3},
		},
	})
	kinds := map[string]string{}
	for _, s := range out.Sources {
		kinds[s.UTMSource+"|"+s.UTMCampaign] = s.TrafficKind
	}
	want := map[string]string{
		"FB|12345": "ad", "ig|": "meta_unlabeled", "msg|spring": "other",
		"newsletter|12345": "other", "|": "other",
	}
	for k, v := range want {
		if kinds[k] != v {
			t.Errorf("%s: got %q want %q", k, kinds[k], v)
		}
	}
	ts := out.TrafficSummary
	if ts.AdViews != 10 || ts.MetaUnlabeledViews != 4 || ts.OtherViews != 12 {
		t.Fatalf("summary %+v", ts)
	}
}
