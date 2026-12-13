//go:build integration

// my_tickets_general_integration_test.go - the tickets site's general "my
// tickets" entry without a feed token (POST /v1/public/my-tickets/link).
// The request does the same work for every valid address (one queued job,
// limited per client address); the job fans out one link request and one
// letter per organization with orders, within the total limits per address,
// never twice for a retried job and never past the limit under concurrency.
package hfeed

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hsite"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/mytickets"
)

type generalRow struct {
	orgID     uuid.UUID
	channelID *uuid.UUID
	page      string
	jobs      int
}

func generalRows(t *testing.T, pool *pgxpool.Pool, email string) []generalRow {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT r.org_id, r.channel_id, COALESCE(r.page_url, ''),
		       (SELECT count(*) FROM worker_jobs j WHERE j.job_type = $2 AND j.payload->>'request_id' = r.id::text)
		FROM my_tickets_link_requests r WHERE r.email_normalized = $1 ORDER BY r.created_at, r.id`, email, mytickets.JobTypeLinkEmail)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []generalRow
	for rows.Next() {
		var g generalRow
		if err := rows.Scan(&g.orgID, &g.channelID, &g.page, &g.jobs); err != nil {
			t.Fatal(err)
		}
		out = append(out, g)
	}
	return out
}

// generalJobs returns the payloads of the queued general jobs for an address.
func generalJobs(t *testing.T, pool *pgxpool.Pool, email string) []mytickets.GeneralJobPayload {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT payload FROM worker_jobs WHERE job_type = $1 AND payload->>'email' = $2 ORDER BY created_at, id`,
		mytickets.JobTypeGeneralLink, email)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []mytickets.GeneralJobPayload
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var p mytickets.GeneralJobPayload
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

func cleanupMyTicketsJobs(t *testing.T, pool *pgxpool.Pool) {
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM worker_jobs WHERE job_type IN ($1, $2)`,
			mytickets.JobTypeLinkEmail, mytickets.JobTypeGeneralLink)
	})
}

// TestMyTicketsGeneral_RequestQueuesOneJobForAnyAddress: a known and an
// unknown address get the same answer and the same single job; nothing is
// looked up or written per organization in the request.
func TestMyTicketsGeneral_RequestQueuesOneJobForAnyAddress(t *testing.T) {
	pool := publicPageIntegrationPool(t)
	cleanupMyTicketsJobs(t, pool)
	known := "general.k." + uuid.NewString()[:8] + "@example.com"
	seedSiteOrder(t, pool, known)
	unknown := "general.u." + uuid.NewString()[:8] + "@example.com"

	h := siteHandler(pool).WithMyTicketsGeneral(func(_ context.Context, captchaToken, _ string) hsite.CaptchaOutcome {
		if captchaToken == "good-token" {
			return hsite.CaptchaOK
		}
		return hsite.CaptchaFailed
	})
	// The fixed client address of siteDo must start with a clean hour.
	_, _ = pool.Exec(context.Background(), `DELETE FROM worker_jobs WHERE job_type = $1`, mytickets.JobTypeGeneralLink)

	send := func(body string) (int, string) {
		w := siteDo(h.HandleMyTicketsGeneralLink, http.MethodPost, "/v1/public/my-tickets/link", body, nil, nil)
		return w.Code, w.Body.String()
	}
	body := func(addr string) string {
		return `{"email":"` + addr + `","locale":"ru","turnstile_token":"good-token"}`
	}

	c1, b1 := send(body(strings.ToUpper(known)))
	c2, b2 := send(body(unknown))
	if c1 != http.StatusAccepted || c2 != http.StatusAccepted || b1 != b2 || !strings.Contains(b1, `"check_email"`) {
		t.Fatalf("known %d %s, unknown %d %s: want the same 202", c1, b1, c2, b2)
	}
	for _, addr := range []string{known, unknown} {
		jobs := generalJobs(t, pool, addr)
		if len(jobs) != 1 || jobs[0].Locale != "ru" || jobs[0].IPHash == "" || jobs[0].RequestID == "" {
			t.Fatalf("%s: jobs %+v, want one with locale, ip hash and request id", addr, jobs)
		}
		if n := len(generalRows(t, pool, addr)); n != 0 {
			t.Fatalf("%s: the request itself wrote %d link requests", addr, n)
		}
	}

	// The per-client-address limit counts these requests, unknown addresses
	// included: 10 an hour, the 11th is answered the same and not queued.
	for i := 0; i < 8; i++ {
		if c, _ := send(body("probe." + uuid.NewString()[:8] + "@example.com")); c != http.StatusAccepted {
			t.Fatalf("probe %d: %d", i, c)
		}
	}
	last := "probe.last." + uuid.NewString()[:8] + "@example.com"
	if c, b := send(body(last)); c != http.StatusAccepted || b != b1 {
		t.Fatalf("limited request: %d %s", c, b)
	}
	if n := len(generalJobs(t, pool, last)); n != 0 {
		t.Fatalf("the 11th request of one client address was queued")
	}

	// Refused captcha and bad input write nothing.
	if c, b := send(`{"email":"` + unknown + `"}`); c != http.StatusForbidden || !strings.Contains(b, "my_tickets.captcha_failed") {
		t.Fatalf("no token: %d %s", c, b)
	}
	if c, b := send(`{"email":"not-an-address","turnstile_token":"good-token"}`); c != http.StatusBadRequest || !strings.Contains(b, "my_tickets.invalid_email") {
		t.Fatalf("bad address: %d %s", c, b)
	}
	if c, b := send(`{`); c != http.StatusBadRequest || !strings.Contains(b, "my_tickets.invalid_json") {
		t.Fatalf("bad json: %d %s", c, b)
	}
	if c, b := send(body(unknown)); c != http.StatusAccepted || b != b1 {
		t.Fatalf("over the limit: %d %s", c, b)
	}
	// Without a wired gate the route never runs unprotected.
	w := siteDo(siteHandler(pool).HandleMyTicketsGeneralLink, http.MethodPost, "/x", body(unknown), nil, nil)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "my_tickets.captcha_not_configured") {
		t.Fatalf("no gate: %d %s", w.Code, w.Body.String())
	}
}

func TestMyTicketsGeneral_FanOutPerOrganizationWithinTotalLimits(t *testing.T) {
	pool := publicPageIntegrationPool(t)
	ctx := context.Background()
	cleanupMyTicketsJobs(t, pool)
	email := "general." + uuid.NewString()[:8] + "@example.com"
	a := seedSiteOrder(t, pool, email)
	b := seedSiteOrder(t, pool, email)
	// A sells through a hosted page, B only through its own site.
	siteExec(t, pool, `UPDATE sales_channels SET settings = jsonb_set(settings, '{hosted_page}', '{"enabled":true}'::jsonb, true) WHERE id = $1`, a.channelID)
	// B's order is the newer one.
	siteExec(t, pool, `UPDATE orders SET created_at = now() - interval '2 days' WHERE id = $1`, a.orderID)
	siteExec(t, pool, `UPDATE orders SET created_at = now() - interval '1 day' WHERE id = $1`, b.orderID)
	slugA := orgSlugOf(t, pool, a.orgID)

	handler := mytickets.New(pool, nil).GeneralLinkHandler(ticketsSiteBase)
	run := func(p mytickets.GeneralJobPayload) {
		t.Helper()
		raw, _ := json.Marshal(p)
		if err := handler(ctx, raw); err != nil {
			t.Fatalf("fan-out: %v", err)
		}
	}
	first := mytickets.GeneralJobPayload{RequestID: uuid.NewString(), Email: strings.ToUpper(email), Locale: "ru"}
	run(first)
	rows := generalRows(t, pool, email)
	if len(rows) != 2 {
		t.Fatalf("first job: %d rows, want 2", len(rows))
	}
	byOrg := map[uuid.UUID]generalRow{}
	for _, r := range rows {
		byOrg[r.orgID] = r
		if r.jobs != 1 {
			t.Errorf("org %s: %d letter jobs, want 1", r.orgID, r.jobs)
		}
	}
	if r := byOrg[a.orgID]; r.page != ticketsSiteBase+"/"+slugA+"/my-tickets" || r.channelID == nil || *r.channelID != a.channelID {
		t.Errorf("org A row = %+v, want its hosted page and channel", r)
	}
	if r := byOrg[b.orgID]; r.page != "" || r.channelID == nil || *r.channelID != b.channelID {
		t.Errorf("org B row = %+v, want no page and its channel", r)
	}

	// A retry of the same job sends nothing twice.
	run(first)
	if n := len(generalRows(t, pool, email)); n != 2 {
		t.Fatalf("retried job: %d rows, want 2", n)
	}

	// A second request: one letter left this hour, it goes to B (newest order).
	run(mytickets.GeneralJobPayload{RequestID: uuid.NewString(), Email: email})
	rows = generalRows(t, pool, email)
	if len(rows) != 3 || rows[2].orgID != b.orgID {
		t.Fatalf("second job: rows %+v, want a third row for B", rows)
	}
	// A third: the limit is spent.
	run(mytickets.GeneralJobPayload{RequestID: uuid.NewString(), Email: email})
	if n := len(generalRows(t, pool, email)); n != 3 {
		t.Fatalf("limited job: %d rows, want 3", n)
	}

	// An address without orders: nothing written.
	unknown := "nobody." + uuid.NewString()[:8] + "@example.com"
	run(mytickets.GeneralJobPayload{RequestID: uuid.NewString(), Email: unknown})
	if n := len(generalRows(t, pool, unknown)); n != 0 {
		t.Fatalf("unknown address: %d rows", n)
	}
	// An unreadable payload is dropped, not retried.
	if err := handler(ctx, []byte(`{`)); err != nil {
		t.Fatalf("bad payload: %v", err)
	}
}

// TestMyTickets_ParallelRequestsNeverPassTheLimit: count and insert run under
// the address lock, so parallel requests for one address never queue more
// than 3 letters an hour, through the feed token and through the general
// entry alike.
func TestMyTickets_ParallelRequestsNeverPassTheLimit(t *testing.T) {
	pool := publicPageIntegrationPool(t)
	ctx := context.Background()
	cleanupMyTicketsJobs(t, pool)

	const parallel = 12
	parallelRun := func(fn func(i int) error) {
		t.Helper()
		var wg sync.WaitGroup
		errs := make(chan error, parallel)
		for i := 0; i < parallel; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				if err := fn(i); err != nil {
					errs <- err
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("parallel run: %v", err)
		}
	}
	letters := func(email string) (rows, jobs int) {
		for _, r := range generalRows(t, pool, email) {
			rows++
			jobs += r.jobs
		}
		return
	}

	// Through the feed token.
	feedEmail := "race.feed." + uuid.NewString()[:8] + "@example.com"
	o := seedSiteOrder(t, pool, feedEmail)
	svc := mytickets.New(pool, nil)
	parallelRun(func(int) error {
		return svc.RequestLink(ctx, mytickets.LinkInput{FeedToken: o.feedToken, Email: feedEmail})
	})
	if rows, jobs := letters(feedEmail); rows != 3 || jobs != 3 {
		t.Fatalf("feed token: %d requests, %d letters; want 3 and 3", rows, jobs)
	}

	// Through the general entry: four organizations, many jobs at once.
	genEmail := "race.general." + uuid.NewString()[:8] + "@example.com"
	for i := 0; i < 4; i++ {
		seedSiteOrder(t, pool, genEmail)
	}
	handler := svc.GeneralLinkHandler(ticketsSiteBase)
	parallelRun(func(int) error {
		raw, _ := json.Marshal(mytickets.GeneralJobPayload{RequestID: uuid.NewString(), Email: genEmail})
		return handler(ctx, raw)
	})
	if rows, jobs := letters(genEmail); rows != 3 || jobs != 3 {
		t.Fatalf("general entry: %d requests, %d letters; want 3 and 3", rows, jobs)
	}
}
