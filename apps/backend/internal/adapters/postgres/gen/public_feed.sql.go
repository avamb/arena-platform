// Hand-maintained typed query wrapper; follows sqlc output conventions.
// Run `make sqlc-generate` (requires sqlc >= v1.26) to regenerate from source.
// source: public_feed.sql

package gen

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// ─────────────────────────────────────────────────────────────────────────────
// ListPublishedEventsByFeedToken
// ─────────────────────────────────────────────────────────────────────────────

const listPublishedEventsByFeedToken = `-- name: ListPublishedEventsByFeedToken :many
SELECT
    e.id, e.display_number, e.org_id, e.name, e.description, e.status,
    e.first_session_at, e.last_session_at, e.visibility, e.image_url,
    e.poster_media_id,
    e.slug, e.short_description, e.genre, e.age_rating, e.duration_minutes,
    e.teaser_url, e.trailer_url, e.meta_description, e.meta_keywords,
    e.created_at, e.updated_at, e.deleted_at
FROM events e
JOIN event_publications ep ON ep.event_id = e.id
JOIN agent_feed_tokens ft ON ft.id = ep.feed_token_id
WHERE ft.token    = $1
  AND ft.is_active = true
  AND e.status     = 'published'
  AND e.deleted_at IS NULL
  AND ($2::uuid IS NULL OR ep.city_id = $2::uuid)
  AND ($3::timestamptz IS NULL OR e.first_session_at >= $3::timestamptz)
  AND ($4::timestamptz IS NULL OR e.last_session_at  <= $4::timestamptz)
ORDER BY e.first_session_at ASC NULLS LAST, e.id ASC
LIMIT  $5
OFFSET $6`

// ListPublishedEventsByFeedToken returns published events for a feed token.
// Optional filters: city_id (publication scope), date_from, date_to — the
// date bounds apply to the trigger-maintained first/last_session_at cache
// (AB-37); events without sessions are excluded when a bound is supplied.
// Pagination: limit / offset.  Only active tokens and published events returned.
func (q *Queries) ListPublishedEventsByFeedToken(ctx context.Context, token string, cityID *uuid.UUID, dateFrom, dateTo *time.Time, limit, offset int32) ([]EventRow, error) {
	rows, err := q.db.Query(ctx, listPublishedEventsByFeedToken,
		token, cityID, dateFrom, dateTo, limit, offset,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []EventRow
	for rows.Next() {
		e, err := scanEventRow(rows)
		if err != nil {
			return nil, err
		}
		events = append(events, e)
	}
	return events, rows.Err()
}

// ─────────────────────────────────────────────────────────────────────────────
// CountPublishedEventsByFeedToken
// ─────────────────────────────────────────────────────────────────────────────

const countPublishedEventsByFeedToken = `-- name: CountPublishedEventsByFeedToken :one
SELECT COUNT(*)::int
FROM events e
JOIN event_publications ep ON ep.event_id = e.id
JOIN agent_feed_tokens ft ON ft.id = ep.feed_token_id
WHERE ft.token    = $1
  AND ft.is_active = true
  AND e.status     = 'published'
  AND e.deleted_at IS NULL
  AND ($2::uuid IS NULL OR ep.city_id = $2::uuid)
  AND ($3::timestamptz IS NULL OR e.first_session_at >= $3::timestamptz)
  AND ($4::timestamptz IS NULL OR e.last_session_at  <= $4::timestamptz)`

// CountPublishedEventsByFeedToken returns the total count of events matching the
// same filters as ListPublishedEventsByFeedToken. Used for pagination metadata.
func (q *Queries) CountPublishedEventsByFeedToken(ctx context.Context, token string, cityID *uuid.UUID, dateFrom, dateTo *time.Time) (int32, error) {
	row := q.db.QueryRow(ctx, countPublishedEventsByFeedToken,
		token, cityID, dateFrom, dateTo,
	)
	var count int32
	err := row.Scan(&count)
	return count, err
}

// ─────────────────────────────────────────────────────────────────────────────
// GetPublishedEventByFeedToken
// ─────────────────────────────────────────────────────────────────────────────

const getPublishedEventByFeedToken = `-- name: GetPublishedEventByFeedToken :one
SELECT
    e.id, e.display_number, e.org_id, e.name, e.description, e.status,
    e.first_session_at, e.last_session_at, e.visibility, e.image_url,
    e.poster_media_id,
    e.slug, e.short_description, e.genre, e.age_rating, e.duration_minutes,
    e.teaser_url, e.trailer_url, e.meta_description, e.meta_keywords,
    e.created_at, e.updated_at, e.deleted_at
FROM events e
JOIN event_publications ep ON ep.event_id = e.id
JOIN agent_feed_tokens ft ON ft.id = ep.feed_token_id
WHERE ft.token    = $1
  AND ft.is_active = true
  AND e.id         = $2
  AND e.status     = 'published'
  AND e.deleted_at IS NULL`

// GetPublishedEventByFeedToken fetches a single published event that is actively
// published to the given feed token. Returns pgx.ErrNoRows when not found/unauthorized.
func (q *Queries) GetPublishedEventByFeedToken(ctx context.Context, token string, eventID uuid.UUID) (EventRow, error) {
	row := q.db.QueryRow(ctx, getPublishedEventByFeedToken, token, eventID)
	return scanEventRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// GetPublicCheckoutContext
// ─────────────────────────────────────────────────────────────────────────────

// PublicCheckoutContextRow holds the session/event/org/channel identifiers
// returned by GetPublicCheckoutContext.  All fields are required to open a
// reservation + checkout session for a public (unauthenticated) buyer.
type PublicCheckoutContextRow struct {
	SessionID      uuid.UUID `json:"session_id"`
	EventID        uuid.UUID `json:"event_id"`
	OrgID          uuid.UUID `json:"org_id"`
	SalesChannelID uuid.UUID `json:"sales_channel_id"`
}

const getPublicCheckoutContext = `-- name: GetPublicCheckoutContext :one
SELECT
    s.id                  AS session_id,
    s.event_id            AS event_id,
    e.org_id              AS org_id,
    ft.sales_channel_id   AS sales_channel_id
FROM sessions s
JOIN events e ON e.id = s.event_id
JOIN event_publications ep ON ep.event_id = e.id
JOIN agent_feed_tokens ft ON ft.id = ep.feed_token_id
WHERE ft.token     = $1
  AND ft.is_active  = true
  AND s.id          = $2
  AND e.status      = 'published'
  AND e.deleted_at  IS NULL
  AND s.status     <> 'draft'
  AND s.deleted_at  IS NULL`

// GetPublicCheckoutContext validates that the given session is published to the
// given feed token and returns the context (org_id, sales_channel_id) needed to
// create a reservation + checkout session.
//
// Returns pgx.ErrNoRows when:
//   - the token is unknown or has been revoked
//   - the session does not exist, is soft-deleted or is still a draft
//   - the session's event is not in 'published' status
//   - the session's event is not published to this feed token
func (q *Queries) GetPublicCheckoutContext(ctx context.Context, token string, sessionID uuid.UUID) (PublicCheckoutContextRow, error) {
	row := q.db.QueryRow(ctx, getPublicCheckoutContext, token, sessionID)
	var r PublicCheckoutContextRow
	err := row.Scan(&r.SessionID, &r.EventID, &r.OrgID, &r.SalesChannelID)
	return r, err
}

// ─────────────────────────────────────────────────────────────────────────────
// GetFeedTokenBuyerFlags (feature #321 WID-0d — hand-written, not sqlc-generated)
// ─────────────────────────────────────────────────────────────────────────────

// FeedTokenBuyerFlagsRow holds the buyer-field collection flags for the sales
// channel linked to a feed token.  Exposed as buyer_fields in the public feed
// session payload and validated during checkout/start.
type FeedTokenBuyerFlagsRow struct {
	CollectName  bool `json:"collect_name"`
	CollectPhone bool `json:"collect_phone"`
	// FeePercent is the channel's service charge ("5.00" = 5 %), the widget's
	// cart shows it as a line; the checkout applies the same value.
	FeePercent string
	// PromoCodesAvailable is true when the channel's organization has a promo
	// code that is active, inside its date window and not used up. Existence
	// only: whether a code fits a cart is the quote route's decision.
	PromoCodesAvailable bool
	// ConsentRequired is the channel's stored switch
	// settings.hosted_page.consent_required (P2). Checkout asks for the
	// consent only while the seller profile below is also complete
	// (sellerinfo.Missing), the rule hfeed.consentFromFlags applies.
	ConsentRequired bool
	// The seller profile inputs of that rule, from the channel's own
	// organization, and the channel's public contact (raw JSON, nil when
	// none). Deliberately no organizations.contact_email / contact_phone.
	OrgName           string
	LegalName         *string
	TaxID             *string
	AddressLine1      *string
	AddressCity       *string
	AddressPostalCode *string
	PublicContact     []byte
	// Provider and PaymentWindowSeconds are the channel's payment provider and
	// its own payment window (migration 0205, spec 62 П-3); the feed derives
	// the window the buyer gets from them (hfeed.EffectivePaymentWindow).
	Provider             string
	PaymentWindowSeconds *int32
	// OrgID and SalesChannelID name the channel and its organization (the
	// feed's embedded-payment flag reads the provider config with them).
	OrgID          uuid.UUID
	SalesChannelID uuid.UUID
}

const getFeedTokenBuyerFlags = `-- name: GetFeedTokenBuyerFlags :one
SELECT
    sc.collect_name,
    sc.collect_phone,
    sc.fee_percent,
    EXISTS (
        SELECT 1
        FROM promo_codes p
        WHERE p.org_id     = sc.org_id
          AND p.deleted_at IS NULL
          AND p.status     = 'active'
          AND p.origin     = 'manual'
          AND (p.valid_from  IS NULL OR p.valid_from  <= now())
          AND (p.valid_until IS NULL OR p.valid_until >  now())
          AND (p.max_uses IS NULL
               OR p.max_uses > (SELECT COUNT(*) FROM promo_code_redemptions r WHERE r.promo_code_id = p.id
                                   AND NOT EXISTS (SELECT 1 FROM orders t WHERE t.id = r.order_id AND t.is_test)))
    ) AS promo_codes_available,
    COALESCE(sc.settings #>> '{hosted_page,consent_required}', '') = 'true' AS consent_required,
    o.name,
    o.legal_name,
    o.tax_id,
    o.legal_address_line1,
    o.legal_address_city,
    o.legal_address_postal_code,
    sc.settings #> '{hosted_page,public_contact}' AS public_contact,
    sc.provider,
    sc.payment_window_seconds,
    sc.org_id,
    sc.id
FROM agent_feed_tokens ft
JOIN sales_channels sc ON sc.id = ft.sales_channel_id
JOIN organizations o ON o.id = sc.org_id
WHERE ft.token     = $1
  AND ft.is_active  = true
  AND sc.deleted_at IS NULL`

// GetFeedTokenBuyerFlags returns the buyer-field collection flags for the
// sales channel linked to the given active feed token.
//
// Returns pgx.ErrNoRows when:
//   - the token is unknown or revoked (is_active = false)
//   - the linked sales channel has been soft-deleted
func (q *Queries) GetFeedTokenBuyerFlags(ctx context.Context, feedToken string) (FeedTokenBuyerFlagsRow, error) {
	row := q.db.QueryRow(ctx, getFeedTokenBuyerFlags, feedToken)
	var r FeedTokenBuyerFlagsRow
	err := row.Scan(&r.CollectName, &r.CollectPhone, &r.FeePercent, &r.PromoCodesAvailable,
		&r.ConsentRequired, &r.OrgName, &r.LegalName, &r.TaxID,
		&r.AddressLine1, &r.AddressCity, &r.AddressPostalCode, &r.PublicContact,
		&r.Provider, &r.PaymentWindowSeconds, &r.OrgID, &r.SalesChannelID)
	return r, err
}
