package hsite

// my_tickets_page.go - the platform's own tickets site as a "my tickets" page.
// Besides an organizer's static site (settings.site.origins), the link
// request of "my tickets by link" may come from the tickets site's page
// {PUBLIC_TICKETS_BASE_URL}/{slug}/my-tickets, where slug is the feed token's
// own organization slug or one of its promoter slugs (the /{promoter_slug}
// hosted pages). Another organization's slug or any other path is refused, so
// a token of one organizer cannot mail a genuine link to another's page.

import (
	"context"
	"errors"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// myTicketsSegment is the last path segment of the tickets site's page.
const myTicketsSegment = "my-tickets"

// TicketsSiteMyTicketsSlug returns the {slug} of pageURL when it is the
// tickets site's "my tickets" page /{slug}/my-tickets (an optional trailing
// slash, any query) on the origin of ticketsBaseURL; "" otherwise, also for an
// empty base URL.
func TicketsSiteMyTicketsSlug(ticketsBaseURL, pageURL string) string {
	base := OriginOf(ticketsBaseURL)
	if base == "" || OriginOf(pageURL) != base {
		return ""
	}
	u, err := url.Parse(strings.TrimSpace(pageURL))
	if err != nil {
		return ""
	}
	path := strings.TrimSuffix(u.Path, "/")
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if !strings.HasPrefix(path, "/") || len(parts) != 2 || parts[0] == "" || parts[1] != myTicketsSegment {
		return ""
	}
	return parts[0]
}

// SlugAllowed reports whether slug (case-insensitive) is one of slugs.
func SlugAllowed(slug string, slugs []string) bool {
	if slug == "" {
		return false
	}
	for _, s := range slugs {
		if s != "" && strings.EqualFold(slug, s) {
			return true
		}
	}
	return false
}

const pageSlugsSQL = `
SELECT COALESCE(o.slug, ''),
       COALESCE(ARRAY(
         SELECT p.slug FROM org_promoters p
         WHERE p.org_id = o.id AND p.archived_at IS NULL AND p.slug IS NOT NULL
       ), '{}'::text[])
FROM agent_feed_tokens ft
JOIN sales_channels sc ON sc.id = ft.sales_channel_id
JOIN organizations o ON o.id = sc.org_id
WHERE ft.token = $1 AND ft.is_active = true
  AND sc.deleted_at IS NULL AND o.deleted_at IS NULL`

// PageSlugsByFeedToken returns the page slugs of the feed token's
// organization: its own slug and the slugs of its non-archived promoters.
// ErrNoChannel for an unknown or inactive token.
func PageSlugsByFeedToken(ctx context.Context, pool *pgxpool.Pool, token string) ([]string, error) {
	token = strings.TrimSpace(token)
	if token == "" || len(token) > 200 {
		return nil, ErrNoChannel
	}
	var (
		orgSlug   string
		promoters []string
	)
	err := pool.QueryRow(ctx, pageSlugsSQL, token).Scan(&orgSlug, &promoters)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNoChannel
	}
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, 1+len(promoters))
	if orgSlug != "" {
		out = append(out, orgSlug)
	}
	return append(out, promoters...), nil
}

// MyTicketsPageAllowed is the page_url check of the "my tickets" link request:
// the page lies on one of the feed token's own channel site origins, or it is
// the tickets site's /{slug}/my-tickets page of the token's organization or of
// one of its promoters. A failed lookup refuses (the letter then links the
// tickets site's fallback page).
func MyTicketsPageAllowed(ctx context.Context, pool *pgxpool.Pool, ticketsBaseURL, feedToken, pageURL string) bool {
	if ch, err := ChannelByFeedToken(ctx, pool, feedToken); err == nil && ch.AllowsPage(pageURL) {
		return true
	}
	slug := TicketsSiteMyTicketsSlug(ticketsBaseURL, pageURL)
	if slug == "" {
		return false
	}
	slugs, err := PageSlugsByFeedToken(ctx, pool, feedToken)
	return err == nil && SlugAllowed(slug, slugs)
}

// WithTicketsSiteOrigin wraps the channel lookup of the "my tickets" captcha:
// a channel that lists site origins also accepts a token solved on the
// tickets site (its own /{slug}/my-tickets page). A channel without origins
// still resolves ErrNoChannel, so it stays ungated. Only the my_tickets
// action uses it; the other site forms keep the channel's origins alone.
func WithTicketsSiteOrigin(lookup ChannelLookup, ticketsBaseURL string) ChannelLookup {
	extra := OriginOf(ticketsBaseURL)
	if lookup == nil || extra == "" {
		return lookup
	}
	return func(ctx context.Context, feedToken string) (Channel, error) {
		ch, err := lookup(ctx, feedToken)
		if err != nil {
			return ch, err
		}
		for _, o := range ch.Origins {
			if o == extra {
				return ch, nil
			}
		}
		origins := make([]string, 0, len(ch.Origins)+1)
		ch.Origins = append(append(origins, ch.Origins...), extra)
		return ch, nil
	}
}
