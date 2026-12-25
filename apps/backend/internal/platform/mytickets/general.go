package mytickets

// general.go - the general "my tickets" entry of the tickets site
// ({PUBLIC_TICKETS_BASE_URL}/my-tickets), without a feed token.
//
// The request does the SAME work for every valid address: it checks the
// per-client-address limit on these requests themselves and queues one job
// (EnqueueGeneral). It never looks at orders, so neither its answer nor its
// timing tells a known address from an unknown one.
//
// The job (JobTypeGeneralLink, GeneralLinkHandler) fans out: every
// non-deleted organization with a visible ticket order for the address gets
// its own link request and its own letter, and each letter opens a session
// bound to that ONE organization (Exchange is unchanged). The limits stay
// total per address and per client address: at most perEmailHourly letters
// an hour across all organizations (newest order first) and perIPHourly rows
// an hour per client address, counted and written under the address lock. A
// retried job sends nothing twice: every letter job it queued carries the
// idempotency key general:<request_id>:<org_id>.

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesubscribe"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// JobTypeGeneralLink is the worker job of one general link request: it finds
// the organizations with orders for the address and queues their letters.
const JobTypeGeneralLink = "my_tickets.general_link"

// GeneralLinkInput is one request of the general entry.
type GeneralLinkInput struct {
	Email  string
	Locale string
	// IPHash is a salted hash of the client address, "" when unknown.
	IPHash string
}

// GeneralJobPayload is the payload of JobTypeGeneralLink. RequestID names the
// request for the job's retries.
type GeneralJobPayload struct {
	RequestID string `json:"request_id"`
	Email     string `json:"email"`
	Locale    string `json:"locale,omitempty"`
	IPHash    string `json:"ip_hash,omitempty"`
}

// GeneralPageURL is the page a letter of the general entry links to: the
// organization's own "my tickets" page on the tickets site when it has one,
// else "" (the letter then links the tickets site's /my-tickets page).
func GeneralPageURL(ticketsBaseURL, orgSlug string, hostedPage bool) string {
	base := strings.TrimRight(strings.TrimSpace(ticketsBaseURL), "/")
	orgSlug = strings.TrimSpace(orgSlug)
	if base == "" || orgSlug == "" || !hostedPage {
		return ""
	}
	return base + "/" + orgSlug + "/my-tickets"
}

// EnqueueGeneral records a general link request as one job. A request over
// the per-client-address limit (perIPHourly general requests an hour, every
// address counted, known or not) is dropped silently. A nil error is the only
// success answer.
func (s *Service) EnqueueGeneral(ctx context.Context, in GeneralLinkInput) error {
	email, err := salesubscribe.NormalizeEmail(in.Email)
	if err != nil {
		return ErrInvalidEmail
	}
	now := s.now().UTC()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if in.IPHash != "" {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('my_tickets_ip:' || $1, 0))`, in.IPHash); err != nil {
			return err
		}
		var recent int
		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM worker_jobs
			WHERE  status IN ('pending', 'claimed', 'done', 'failed') AND scheduled_at > $3 -- (status, scheduled_at) index
			  AND  job_type = $1 AND payload->>'ip_hash' = $2 AND created_at > $3`,
			JobTypeGeneralLink, in.IPHash, now.Add(-time.Hour)).Scan(&recent); err != nil {
			return err
		}
		if recent >= perIPHourly {
			return nil
		}
	}
	body, err := json.Marshal(GeneralJobPayload{
		RequestID: uuid.NewString(), Email: email, Locale: salesubscribe.CleanLocale(in.Locale), IPHash: in.IPHash,
	})
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO worker_jobs (job_type, payload, max_attempts, status, scheduled_at, created_at)
		VALUES ($1, $2::jsonb, $4, 'pending', now(), $3)`, JobTypeGeneralLink, body, now, worker.LetterMaxAttempts); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// generalOrgsSQL lists the non-deleted organizations with a visible ticket
// order for the address, newest order first. channel_id is the channel of
// that organization's newest such order (NULL when it has none left);
// hosted_page is whether the organization has a hosted-page channel with an
// active feed token (the GetHostedPromoterPageOrg rule).
const generalOrgsSQL = `
SELECT g.org_id, COALESCE(org.slug, ''), g.channel_id,
       EXISTS (
           SELECT 1
           FROM   sales_channels sc
           JOIN   agent_feed_tokens ft ON ft.sales_channel_id = sc.id
           WHERE  sc.org_id      = g.org_id
             AND  sc.deleted_at  IS NULL
             AND  sc.settings #>> '{hosted_page,enabled}' = 'true'
             AND  ft.is_active   = true
       )
FROM (
    SELECT o.org_id,
           (array_agg(o.channel_id ORDER BY o.created_at DESC, o.id))[1] AS channel_id,
           max(o.created_at) AS newest
    FROM   orders o
    WHERE  o.buyer_email ILIKE $1 AND o.source IN ` + ticketOrderSources + `
      AND  ` + orderVisible + `
    GROUP  BY o.org_id
) g
JOIN organizations org ON org.id = g.org_id AND org.deleted_at IS NULL
ORDER BY g.newest DESC, g.org_id
LIMIT $2`

// FanOutGeneral is the work of one JobTypeGeneralLink job: one link request
// and one letter job per organization with orders for the address, up to
// the limits left this hour. Count and insert run under the address lock in
// one transaction; a request whose letters were already queued (a retry)
// does nothing.
func (s *Service) FanOutGeneral(ctx context.Context, p GeneralJobPayload, ticketsBaseURL string) error {
	email, err := salesubscribe.NormalizeEmail(p.Email)
	if err != nil {
		return nil
	}
	reqID, err := uuid.Parse(p.RequestID)
	if err != nil {
		return nil
	}
	now := s.now().UTC()
	if _, err := s.pool.Exec(ctx, `DELETE FROM my_tickets_link_requests WHERE created_at < $1`, now.Add(-keepRows)); err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockAddress(ctx, tx, email); err != nil {
		return err
	}
	keyPrefix := "general:" + reqID.String() + ":"
	var done bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM worker_jobs WHERE job_type = $1 AND idempotency_key LIKE $2 || '%')`,
		JobTypeLinkEmail, keyPrefix).Scan(&done); err != nil {
		return err
	}
	if done {
		return nil
	}
	byEmail, byIP, err := hourlyCounts(ctx, tx, email, p.IPHash, now)
	if err != nil {
		return err
	}
	left := perEmailHourly - byEmail
	if p.IPHash != "" {
		left = min(left, perIPHourly-byIP)
	}
	if left <= 0 {
		return nil
	}
	type target struct {
		orgID      uuid.UUID
		slug       string
		channelID  *uuid.UUID
		hostedPage bool
	}
	targets, err := func() ([]target, error) {
		rows, err := tx.Query(ctx, generalOrgsSQL, EscapeLike(email), left)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []target
		for rows.Next() {
			var t target
			if err := rows.Scan(&t.orgID, &t.slug, &t.channelID, &t.hostedPage); err != nil {
				return nil, err
			}
			out = append(out, t)
		}
		return out, rows.Err()
	}()
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		return nil
	}
	locale := salesubscribe.CleanLocale(p.Locale)
	for _, t := range targets {
		if err := insertGeneralLetter(ctx, tx, t.orgID, t.channelID, email, locale,
			GeneralPageURL(ticketsBaseURL, t.slug, t.hostedPage), p.IPHash, keyPrefix+t.orgID.String(), now); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func insertGeneralLetter(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, channelID *uuid.UUID, email, locale, page, ipHash, key string, now time.Time) error {
	var id uuid.UUID
	if err := tx.QueryRow(ctx, `
		INSERT INTO my_tickets_link_requests (org_id, channel_id, email_normalized, locale, page_url, ip_hash, created_at)
		VALUES ($1, $2, $3, NULLIF($4, ''), NULLIF($5, ''), NULLIF($6, ''), $7)
		RETURNING id`, orgID, channelID, email, locale,
		salesubscribe.CleanPageURL(page), ipHash, now).Scan(&id); err != nil {
		return err
	}
	body, err := json.Marshal(JobPayload{RequestID: id.String()})
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO worker_jobs (job_type, payload, idempotency_key, max_attempts, status, scheduled_at)
		VALUES ($1, $2::jsonb, $3, $4, 'pending', now())`, JobTypeLinkEmail, body, key, worker.LetterMaxAttempts)
	return err
}

// GeneralLinkHandler is the worker handler of JobTypeGeneralLink. A payload
// it cannot read is dropped (nil), like the letter handler's.
func (s *Service) GeneralLinkHandler(ticketsBaseURL string) func(ctx context.Context, payload []byte) error {
	return func(ctx context.Context, payload []byte) error {
		var p GeneralJobPayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return nil
		}
		return s.FanOutGeneral(ctx, p, ticketsBaseURL)
	}
}
