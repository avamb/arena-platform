//go:build integration

// my_tickets_tickets_site_integration_test.go - the platform's own tickets
// site as a "my tickets" page ({PUBLIC_TICKETS_BASE_URL}/{slug}/my-tickets):
// the link request keeps such a page_url only for the feed token's own
// organization or promoter slug, the Turnstile check of a site channel also
// accepts the tickets site's host, and GET /v1/public/pages/{org_slug} hands
// the page its feed token and site key.
package hfeed

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/honboarding"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hsite"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/mytickets"
)

const ticketsSiteBase = "https://tickets.example"

func orgSlugOf(t *testing.T, pool *pgxpool.Pool, orgID uuid.UUID) string {
	t.Helper()
	var slug string
	if err := pool.QueryRow(context.Background(), `SELECT slug FROM organizations WHERE id = $1`, orgID).Scan(&slug); err != nil {
		t.Fatal(err)
	}
	return slug
}

func addPromoterSlug(t *testing.T, pool *pgxpool.Pool, orgID uuid.UUID, slug string) {
	t.Helper()
	p, err := gen.New(pool).InsertOrgPromoter(context.Background(), orgID, "Promoter "+slug, nil, nil, nil, &slug)
	if err != nil {
		t.Fatalf("InsertOrgPromoter: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM org_promoters WHERE id = $1`, p.ID)
	})
}

func TestMyTickets_TicketsSitePageIsTheTokensOwnSlug(t *testing.T) {
	pool := publicPageIntegrationPool(t)
	ctx := context.Background()
	a := seedSiteOrder(t, pool, "ts.a@example.com")
	b := seedSiteOrder(t, pool, "ts.b@example.com")
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM worker_jobs WHERE job_type = $1`, mytickets.JobTypeLinkEmail)
	})
	slugA, slugB := orgSlugOf(t, pool, a.orgID), orgSlugOf(t, pool, b.orgID)
	promoA := "ts-promo-" + uuid.NewString()[:8]
	addPromoterSlug(t, pool, a.orgID, promoA)

	base := ticketsSiteBase
	h := siteHandler(pool).WithMyTicketsPageCheck(func(ctx context.Context, feedToken, pageURL string) bool {
		return hsite.MyTicketsPageAllowed(ctx, pool, base, feedToken, pageURL)
	})
	// A fresh address per request: the per-address hourly limit (3) must not
	// swallow the request; the page is stored for an address without orders too.
	request := func(feedToken, page string) string {
		t.Helper()
		email := "ts." + uuid.NewString()[:12] + "@example.com"
		body := fmt.Sprintf(`{"email":%q,"page_url":%q}`, email, page)
		req := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(body))
		req.RemoteAddr = fmt.Sprintf("198.51.100.%d:4000", rand.IntN(250)+1)
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("feed_token", feedToken)
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
		w := httptest.NewRecorder()
		h.HandleMyTicketsRequestLink(w, req)
		if w.Code != http.StatusAccepted {
			t.Fatalf("link request: %d %s", w.Code, w.Body.String())
		}
		orgID := a.orgID
		if feedToken == b.feedToken {
			orgID = b.orgID
		}
		stored, _ := latestLinkPage(t, pool, orgID, email)
		return stored
	}

	for _, tc := range []struct {
		name, page string
		keep       bool
	}{
		{"own org slug", ticketsSiteBase + "/" + slugA + "/my-tickets", true},
		{"own org slug, other case, trailing slash", ticketsSiteBase + "/" + strings.ToUpper(slugA) + "/my-tickets/", true},
		{"own promoter slug", ticketsSiteBase + "/" + strings.ToUpper(promoA) + "/my-tickets", true},
		{"another org's slug", ticketsSiteBase + "/" + slugB + "/my-tickets", false},
		{"unknown slug", ticketsSiteBase + "/no-such-slug-" + uuid.NewString()[:8] + "/my-tickets", false},
		{"other path", ticketsSiteBase + "/" + slugA + "/some-event", false},
		{"bare my-tickets", ticketsSiteBase + "/my-tickets", false},
		{"other host", "https://evil.example/" + slugA + "/my-tickets", false},
	} {
		got := request(a.feedToken, tc.page)
		if tc.keep && got != tc.page {
			t.Errorf("%s: stored page %q, want %q", tc.name, got, tc.page)
		}
		if !tc.keep && got != "" {
			t.Errorf("%s: stored page %q, want empty", tc.name, got)
		}
	}

	// B's own slug works for B's token.
	if got := request(b.feedToken, ticketsSiteBase+"/"+slugB+"/my-tickets"); got == "" {
		t.Errorf("B's own page was dropped")
	}

	// No tickets base URL configured: the tickets-site rule is off.
	base = ""
	if got := request(a.feedToken, ticketsSiteBase+"/"+slugA+"/my-tickets"); got != "" {
		t.Errorf("empty base URL: stored page %q, want empty", got)
	}

	// The site-origins rule is unchanged.
	base = ticketsSiteBase
	siteExec(t, pool, `UPDATE sales_channels SET settings = jsonb_set(settings, '{site}', '{"origins":["https://site-a.example"]}'::jsonb, true) WHERE id = $1`, a.channelID)
	if got := request(a.feedToken, "https://site-a.example/my-tickets/"); got != "https://site-a.example/my-tickets/" {
		t.Errorf("site origin page: stored %q", got)
	}
	if got := request(a.feedToken, ticketsSiteBase+"/"+slugA+"/my-tickets"); got == "" {
		t.Errorf("site channel: own tickets-site page was dropped")
	}
}

// hostStub passes a token only when the host it was "solved on" is among the
// hosts the guard allows.
type hostStub struct {
	solvedOn string
	calls    int
}

func (s *hostStub) Verify(context.Context, string, string) (bool, error) { return false, nil }

func (s *hostStub) VerifyScoped(_ context.Context, token, _ string, want honboarding.Expect) (bool, error) {
	s.calls++
	return token == "good-token" && want.Action == hsite.ActionMyTickets && slices.Contains(want.Hostnames, s.solvedOn), nil
}

func TestMyTickets_TicketsSiteHostPassesTheSiteCaptcha(t *testing.T) {
	pool := publicPageIntegrationPool(t)
	ctx := context.Background()
	site := seedSiteOrder(t, pool, "tsc.site@example.com")
	plain := seedSiteOrder(t, pool, "tsc.plain@example.com")
	siteExec(t, pool, `UPDATE sales_channels SET settings = jsonb_set(settings, '{site}', '{"origins":["https://vinoandco.events"]}'::jsonb, true) WHERE id = $1`, site.channelID)
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM worker_jobs WHERE job_type = $1`, mytickets.JobTypeLinkEmail)
	})

	stub := &hostStub{}
	guard := hsite.Guard{Verifier: stub}
	lookup := hsite.WithTicketsSiteOrigin(func(ctx context.Context, feedToken string) (hsite.Channel, error) {
		return hsite.ChannelByFeedToken(ctx, pool, feedToken)
	}, ticketsSiteBase)
	h := siteHandler(pool).WithMyTicketsCaptcha(func(ctx context.Context, feedToken, captchaToken, ip string) hsite.CaptchaOutcome {
		return guard.CaptchaForFeed(ctx, lookup, feedToken, captchaToken, ip, hsite.ActionMyTickets)
	})
	request := func(feedToken, email string) int {
		body := fmt.Sprintf(`{"email":%q,"turnstile_token":"good-token"}`, email)
		return siteDo(h.HandleMyTicketsRequestLink, http.MethodPost, "/x", body, map[string]string{"feed_token": feedToken}, nil).Code
	}

	for _, tc := range []struct {
		host string
		want int
	}{
		{"vinoandco.events", http.StatusAccepted},
		{"tickets.example", http.StatusAccepted},
		{"evil.example", http.StatusForbidden},
	} {
		stub.solvedOn = tc.host
		if c := request(site.feedToken, "tsc.site@example.com"); c != tc.want {
			t.Errorf("site channel, token solved on %s: %d, want %d", tc.host, c, tc.want)
		}
	}

	// A channel without origins stays ungated.
	before := stub.calls
	if c := siteDo(h.HandleMyTicketsRequestLink, http.MethodPost, "/x", `{"email":"tsc.plain@example.com"}`,
		map[string]string{"feed_token": plain.feedToken}, nil).Code; c != http.StatusAccepted {
		t.Fatalf("plain channel: %d", c)
	}
	if stub.calls != before {
		t.Fatalf("the verifier was asked for a channel without site origins")
	}
}

func TestPublicPromoterPage_MyTicketsBlock(t *testing.T) {
	pool := publicPageIntegrationPool(t)
	ctx := context.Background()
	o := seedSiteOrder(t, pool, "tsp@example.com")
	slug := orgSlugOf(t, pool, o.orgID)
	promo := "tsp-promo-" + uuid.NewString()[:8]
	addPromoterSlug(t, pool, o.orgID, promo)
	// No visible events: the event of the fixture is not published on the channel.
	siteExec(t, pool, `UPDATE sales_channels SET settings = jsonb_set(settings, '{hosted_page}', '{"enabled":true}'::jsonb, true) WHERE id = $1`, o.channelID)
	q := gen.New(pool)
	newer, err := q.InsertFeedToken(ctx, "site-token-newer-"+uuid.NewString(), o.channelID, "newer")
	if err != nil {
		t.Fatal(err)
	}
	siteExec(t, pool, `UPDATE agent_feed_tokens SET created_at = now() + interval '1 minute' WHERE token = $1`, newer.Token)
	inactive, err := q.InsertFeedToken(ctx, "site-token-off-"+uuid.NewString(), o.channelID, "off")
	if err != nil {
		t.Fatal(err)
	}
	siteExec(t, pool, `UPDATE agent_feed_tokens SET created_at = now() + interval '2 minutes', is_active = false WHERE token = $1`, inactive.Token)

	page := func(h *Handler, s string) (int, map[string]any) {
		t.Helper()
		w := siteDo(h.HandlePublicPromoterPage, http.MethodGet, "/v1/public/pages/"+s, "", map[string]string{"org_slug": s}, nil)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}

	h := siteHandler(pool).WithContactForm(true, "site-key-1", "")
	for _, s := range []string{slug, strings.ToUpper(promo)} {
		code, body := page(h, s)
		if code != http.StatusOK {
			t.Fatalf("%s: %d %v", s, code, body)
		}
		if ev, _ := body["events"].([]any); len(ev) != 0 {
			t.Fatalf("%s: expected no events, got %d", s, len(ev))
		}
		mt, _ := body["my_tickets"].(map[string]any)
		if mt == nil || mt["feed_token"] != newer.Token || mt["turnstile_site_key"] != "site-key-1" {
			t.Fatalf("%s: my_tickets = %v, want token %s and site key", s, body["my_tickets"], newer.Token)
		}
	}

	// Without a site key the key is omitted, the token stays.
	_, body := page(siteHandler(pool), slug)
	mt, _ := body["my_tickets"].(map[string]any)
	if mt == nil || mt["feed_token"] != newer.Token {
		t.Fatalf("no site key: my_tickets = %v", body["my_tickets"])
	}
	if _, ok := mt["turnstile_site_key"]; ok {
		t.Fatalf("no site key: turnstile_site_key present: %v", mt)
	}
}
