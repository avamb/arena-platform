package eventbot

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	tgbot "github.com/go-telegram/bot"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/i18n"
)

// fnStub answers the funnel, the clicks and the events list, and records the
// paths it was asked.
type fnStub struct {
	mu     sync.Mutex
	funnel openapi.SalesFunnelResponse
	clicks openapi.OutboundClicksResponse
	events []openapi.EventItem
	status int
	asked  []url.URL
}

func (s *fnStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked = append(s.asked, *r.URL)
	w.Header().Set("Content-Type", "application/json")
	if s.status != 0 {
		w.WriteHeader(s.status)
		_, _ = io.WriteString(w, `{"error":{"code":"x"}}`)
		return
	}
	switch {
	case strings.HasSuffix(r.URL.Path, "/funnel"):
		_ = json.NewEncoder(w).Encode(s.funnel)
	case strings.HasSuffix(r.URL.Path, "/outbound-clicks"):
		_ = json.NewEncoder(w).Encode(s.clicks)
	case strings.HasSuffix(r.URL.Path, "/events"):
		_ = json.NewEncoder(w).Encode(map[string]any{"events": s.events})
	default:
		http.NotFound(w, r)
	}
}

func fnTestBot(t *testing.T, s *fnStub) (*Bot, *feedStub) {
	t.Helper()
	bundle, err := i18n.NewBundle()
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(s)
	t.Cleanup(api.Close)
	stub := &feedStub{}
	tgSrv := httptest.NewServer(http.HandlerFunc(stub.serve))
	t.Cleanup(tgSrv.Close)
	tg, err := tgbot.New("123:test", tgbot.WithServerURL(tgSrv.URL), tgbot.WithSkipGetMe())
	if err != nil {
		t.Fatal(err)
	}
	feed := newFeedMemory()
	feed.boot -= 10
	return &Bot{
		tg: tg, texts: NewTexts(bundle), arena: NewArenaClient(api.URL, "", nil), feed: feed,
		logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		dialogs: newMemDialogStore(&testClock{t: time.Now()}),
	}, stub
}

func fnStep(step string, count, suspect int64) openapi.SalesFunnelStep {
	return openapi.SalesFunnelStep{Step: step, Count: &count, SuspectCount: suspect}
}

// fnBig is the largest answer the screens may get, with names that need
// escaping.
func fnBig() (*fnStub, uuid.UUID) {
	ev := uuid.New()
	long := "<b>&" + strings.Repeat("Я", 300)
	code := "abc"
	var steps []openapi.SalesFunnelStep
	for i, name := range funnelSteps {
		steps = append(steps, fnStep(name, int64(1_000_000-i), 12345))
	}
	money := []openapi.SalesFunnelMoney{{AmountMinor: 123456789012, Currency: "EUR"}, {AmountMinor: 1, Currency: "CZK"}}
	f := openapi.SalesFunnelResponse{From: "2026-11-01", To: "2026-11-30", Steps: steps, Revenue: money,
		Gateway: &openapi.SalesFunnelGateway{Steps: steps[:3], Revenue: money}}
	for i := 0; i < 50; i++ {
		f.Sources = append(f.Sources, openapi.SalesFunnelSource{UtmSource: long, UtmCampaign: "1200000000", TrafficKind: "meta_unlabeled", Steps: steps, Revenue: money})
		f.SalesLinks = append(f.SalesLinks, openapi.SalesFunnelSalesLink{SalesLinkId: uuid.New(), Code: &code, Label: &long, Revenue: money})
		f.Sessions = append(f.Sessions, openapi.SalesFunnelSession{Id: uuid.New(), StartAt: "2026-11-05T18:00:00Z", Status: "scheduled"})
	}
	for _, kind := range funnelKinds {
		for _, p := range []string{"meta", "ga4"} {
			f.Deliveries = append(f.Deliveries, openapi.SalesFunnelDelivery{Kind: kind, Provider: p, Sent: 1000000, Failed: 1000000, Pending: 1000000, Skipped: 1000000})
		}
	}
	c := openapi.OutboundClicksResponse{Total: 100}
	for i := 0; i < 90; i++ {
		c.ByDay = append(c.ByDay, openapi.OutboundClicksDay{Day: "2026-11-01", Clicks: 1000000})
	}
	for i := 0; i < 50; i++ {
		c.BySeller = append(c.BySeller, openapi.OutboundClicksSeller{Seller: long, Clicks: 5})
		c.BySource = append(c.BySource, openapi.OutboundClicksSource{UtmSource: long, Clicks: 5})
	}
	return &fnStub{funnel: f, clicks: c, events: []openapi.EventItem{{Id: ev, Name: long}}}, ev
}

func fnIdentity(role string) *Identity {
	return &Identity{Current: &Membership{OrgID: uuid.New(), OrgName: "<Org>", Role: role}}
}

func TestFunnel_EveryScreenFitsAndEscapes(t *testing.T) {
	s, ev := fnBig()
	b, tg := fnTestBot(t, s)
	owner := fnIdentity(membershipRoleOwner)
	session := sessionKey(s.funnel.Sessions[3].Id)

	var presses []string
	for _, view := range []string{"m", "s", "r", "l", "g", "d", "p", "c"} {
		presses = append(presses, view+":90:"+session+":2:"+ev.String())
		if view != "p" && view != "c" {
			presses = append(presses, view+":30:0:1:o")
		}
	}
	presses = append(presses, "e:1")
	for _, loc := range SupportedLocales {
		owner.Link.Locale = loc
		for _, press := range presses {
			b.funnelPress(context.Background(), 42, 10, owner, "jwt", press)
			text, data := lastCall(t, tg)
			if n := utf8.RuneCountInString(text); n > 4096 {
				t.Errorf("%s %s: %d characters", loc, press, n)
			}
			if strings.Contains(text, "<b>&Я") || strings.Contains(text, "<Org>") || strings.Contains(text, "<no value>") || strings.Contains(text, "bot.fn.") {
				t.Errorf("%s %s: raw text:\n%s", loc, press, text)
			}
			if len(data) == 0 {
				t.Errorf("%s %s: no buttons", loc, press)
			}
			for _, d := range data {
				if len(d) > 64 {
					t.Errorf("%s: callback %q is %d bytes", press, d, len(d))
				}
			}
		}
	}
}

func TestFunnel_RoleIsCheckedOnEveryPress(t *testing.T) {
	s, ev := fnBig()
	b, tg := fnTestBot(t, s)
	agent := fnIdentity("agent")
	for _, press := range []string{"m:30:0:1:o", "s:30:0:1:o", "c:30:0:1:" + ev.String(), "e:1"} {
		b.funnelPress(context.Background(), 42, 10, agent, "jwt", press)
		if text, _ := lastCall(t, tg); text != b.texts.T("en", "bot.ec.no_rights", nil) {
			t.Errorf("%s: %q", press, text)
		}
	}
	if len(s.asked) != 0 {
		t.Errorf("an agent reached the API: %v", s.asked)
	}
	// The server's refusal reads the same.
	s.status = http.StatusForbidden
	b.funnelPress(context.Background(), 42, 10, fnIdentity(membershipRoleManager), "jwt", "m:30:0:1:o")
	if text, _ := lastCall(t, tg); text != b.texts.T("en", "bot.ec.no_rights", nil) {
		t.Errorf("403: %q", text)
	}
}

func TestFunnel_WindowSessionAndRefresh(t *testing.T) {
	s, ev := fnBig()
	tz := "Europe/Madrid"
	s.funnel.Timezone = &tz
	b, _ := fnTestBot(t, s)
	owner := fnIdentity(membershipRoleOwner)
	sid := s.funnel.Sessions[7].Id

	b.funnelPress(context.Background(), 42, 10, owner, "jwt", "r:7:"+sessionKey(sid)+":1:"+ev.String())
	var got url.Values
	for _, u := range s.asked {
		if strings.HasSuffix(u.Path, "/funnel") && u.RawQuery != "" {
			got = u.Query()
		}
	}
	from, to := funnelWindow(7, time.Now(), tz)
	if got.Get("from") != from || got.Get("to") != to || got.Get("session_id") != sid.String() || got.Get("refresh_names") != "1" {
		t.Errorf("query = %v", got)
	}

	for _, bad := range []string{"m:8:0:1:o", "p:30:0:1:o", "c:30:0:1:o", "m:30:abcd:1:o", "x:30:0:1:o", "m:30:0:1:nope"} {
		if _, ok := parseFnState(bad); ok {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestFunnel_VisibleStepsAsOnTheWeb(t *testing.T) {
	rows, hidden := visibleFunnel([]openapi.SalesFunnelStep{
		fnStep("view", 0, 0), fnStep("tickets_click", 0, 0), fnStep("session_open", 0, 0), fnStep("seats_chosen", 0, 0),
		fnStep("checkout_start", 10, 0), fnStep("accept_terms", 0, 0), fnStep("payment_open", 5, 0),
		fnStep("add_payment_info", 0, 0), fnStep("paid", 6, 0),
	})
	if !hidden || len(rows) != 3 {
		t.Fatalf("hidden %v rows %v", hidden, rows)
	}
	if rows[0].Share != nil || rows[1].Share == nil || *rows[1].Share != 0.5 || rows[2].Share != nil {
		t.Errorf("shares: %v %v %v", rows[0].Share, rows[1].Share, rows[2].Share)
	}
	if got := clickShareText(0.1234, "ru"); got != "12,3%" {
		t.Errorf("share = %q", got)
	}
}
