// Hand-maintained typed query wrapper; follows sqlc output conventions.
// Run `make sqlc-generate` (requires sqlc >= v1.26) to regenerate from source.
// source: event_reports.sql

package gen

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// ─────────────────────────────────────────────────────────────────────────────
// EventReportRow — result type for event_reports queries
// ─────────────────────────────────────────────────────────────────────────────

// EventReportRow is the result type returned by all event_reports queries.
//
// State machine: pending → generating → ready (terminal, success)
//
//	→ failed (terminal, error)
//
// ReportWindowStart / ReportWindowEnd bound the aggregation time range.
// ErrorMsg is non-nil when state = 'failed'.
// GeneratedAt is non-nil when state = 'ready'.
type EventReportRow struct {
	ID                uuid.UUID  `json:"id"`
	EventID           uuid.UUID  `json:"event_id"`
	OrgID             uuid.UUID  `json:"org_id"`
	State             string     `json:"state"`
	ReportWindowStart *time.Time `json:"report_window_start"`
	ReportWindowEnd   *time.Time `json:"report_window_end"`
	ErrorMsg          *string    `json:"error_msg"`
	GeneratedAt       *time.Time `json:"generated_at"`
	CreatedAt         time.Time  `json:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
}

// scanEventReportRow scans a single event_reports row into an EventReportRow.
func scanEventReportRow(row interface {
	Scan(dest ...any) error
}) (EventReportRow, error) {
	var r EventReportRow
	err := row.Scan(
		&r.ID,
		&r.EventID,
		&r.OrgID,
		&r.State,
		&r.ReportWindowStart,
		&r.ReportWindowEnd,
		&r.ErrorMsg,
		&r.GeneratedAt,
		&r.CreatedAt,
		&r.UpdatedAt,
	)
	return r, err
}

// ─────────────────────────────────────────────────────────────────────────────
// EventReportLineRow — result type for event_report_lines queries
// ─────────────────────────────────────────────────────────────────────────────

// EventReportLineRow is the result type for event_report_lines queries.
//
// Category is one of: 'sales', 'refunds', 'complimentary', 'scans',
// 'commissions', 'payouts'.
//
// GrossAmount and NetAmount are in minor currency units (e.g. cents).
// Quantity is the number of units (tickets, scans, etc.).
type EventReportLineRow struct {
	ID          uuid.UUID `json:"id"`
	ReportID    uuid.UUID `json:"report_id"`
	Category    string    `json:"category"`
	Quantity    int64     `json:"quantity"`
	GrossAmount int64     `json:"gross_amount"`
	NetAmount   int64     `json:"net_amount"`
	Currency    string    `json:"currency"`
	CreatedAt   time.Time `json:"created_at"`
}

// scanEventReportLineRow scans a single event_report_lines row.
func scanEventReportLineRow(row interface {
	Scan(dest ...any) error
}) (EventReportLineRow, error) {
	var r EventReportLineRow
	err := row.Scan(
		&r.ID,
		&r.ReportID,
		&r.Category,
		&r.Quantity,
		&r.GrossAmount,
		&r.NetAmount,
		&r.Currency,
		&r.CreatedAt,
	)
	return r, err
}

// ─────────────────────────────────────────────────────────────────────────────
// EventReportAggRow — result type for aggregation queries
// ─────────────────────────────────────────────────────────────────────────────

// EventReportAggRow is the result type for per-category aggregation queries
// (AggregateSalesForEvent, AggregateRefundsForEvent, etc.).
//
// GrossAmount and NetAmount are in minor currency units.
// Quantity is the count of tickets, refunds, or scans depending on the query.
type EventReportAggRow struct {
	Quantity    int64  `json:"quantity"`
	GrossAmount int64  `json:"gross_amount"`
	NetAmount   int64  `json:"net_amount"`
	Currency    string `json:"currency"`
}

// scanEventReportAggRow scans a single aggregation result row.
func scanEventReportAggRow(row interface {
	Scan(dest ...any) error
}) (EventReportAggRow, error) {
	var r EventReportAggRow
	err := row.Scan(
		&r.Quantity,
		&r.GrossAmount,
		&r.NetAmount,
		&r.Currency,
	)
	return r, err
}

// ─────────────────────────────────────────────────────────────────────────────
// InsertEventReport
// ─────────────────────────────────────────────────────────────────────────────

const insertEventReport = `-- name: InsertEventReport :one
INSERT INTO event_reports (
    event_id,
    org_id,
    state,
    report_window_start,
    report_window_end
)
VALUES ($1, $2, 'pending', $3, $4)
RETURNING id, event_id, org_id, state, report_window_start, report_window_end,
          error_msg, generated_at, created_at, updated_at`

// InsertEventReport creates a new event report row in 'pending' state.
// reportWindowStart is typically event.end_at; reportWindowEnd is event.end_at +
// the configured cutoff duration.
func (q *Queries) InsertEventReport(
	ctx context.Context,
	eventID uuid.UUID,
	orgID uuid.UUID,
	reportWindowStart *time.Time,
	reportWindowEnd *time.Time,
) (EventReportRow, error) {
	row := q.db.QueryRow(ctx, insertEventReport,
		eventID, orgID, reportWindowStart, reportWindowEnd)
	return scanEventReportRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// GetEventReportByID
// ─────────────────────────────────────────────────────────────────────────────

const getEventReportByID = `-- name: GetEventReportByID :one
SELECT id, event_id, org_id, state, report_window_start, report_window_end,
       error_msg, generated_at, created_at, updated_at
FROM   event_reports
WHERE  id = $1`

// GetEventReportByID returns a single event report by its primary key.
// Returns pgx.ErrNoRows when no report exists for the given id.
func (q *Queries) GetEventReportByID(
	ctx context.Context,
	id uuid.UUID,
) (EventReportRow, error) {
	row := q.db.QueryRow(ctx, getEventReportByID, id)
	return scanEventReportRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// GetEventReportByEventID
// ─────────────────────────────────────────────────────────────────────────────

const getEventReportByEventID = `-- name: GetEventReportByEventID :one
SELECT id, event_id, org_id, state, report_window_start, report_window_end,
       error_msg, generated_at, created_at, updated_at
FROM   event_reports
WHERE  event_id = $1
ORDER  BY created_at DESC
LIMIT  1`

// GetEventReportByEventID returns the most recent report for an event.
// Returns pgx.ErrNoRows when no report has been generated for the event yet.
func (q *Queries) GetEventReportByEventID(
	ctx context.Context,
	eventID uuid.UUID,
) (EventReportRow, error) {
	row := q.db.QueryRow(ctx, getEventReportByEventID, eventID)
	return scanEventReportRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// UpdateEventReportState
// ─────────────────────────────────────────────────────────────────────────────

const updateEventReportState = `-- name: UpdateEventReportState :one
UPDATE event_reports
SET    state        = $2,
       error_msg    = $3,
       generated_at = CASE WHEN $2 = 'ready' THEN now() ELSE generated_at END,
       updated_at   = now()
WHERE  id = $1
RETURNING id, event_id, org_id, state, report_window_start, report_window_end,
          error_msg, generated_at, created_at, updated_at`

// UpdateEventReportState transitions an event_reports row to a new state.
// errorMsg should be non-nil only when transitioning to 'failed'.
// generated_at is set automatically by the database when newState = 'ready'.
func (q *Queries) UpdateEventReportState(
	ctx context.Context,
	id uuid.UUID,
	newState string,
	errorMsg *string,
) (EventReportRow, error) {
	row := q.db.QueryRow(ctx, updateEventReportState, id, newState, errorMsg)
	return scanEventReportRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// InsertEventReportLine
// ─────────────────────────────────────────────────────────────────────────────

const insertEventReportLine = `-- name: InsertEventReportLine :one
INSERT INTO event_report_lines (
    report_id,
    category,
    quantity,
    gross_amount,
    net_amount,
    currency
)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING id, report_id, category, quantity, gross_amount, net_amount, currency, created_at`

// InsertEventReportLine inserts one aggregated line for a report.
// category must be one of: 'sales', 'refunds', 'complimentary', 'scans',
// 'commissions', 'payouts'.
func (q *Queries) InsertEventReportLine(
	ctx context.Context,
	reportID uuid.UUID,
	category string,
	quantity int64,
	grossAmount int64,
	netAmount int64,
	currency string,
) (EventReportLineRow, error) {
	row := q.db.QueryRow(ctx, insertEventReportLine,
		reportID, category, quantity, grossAmount, netAmount, currency)
	return scanEventReportLineRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// ListEventReportLinesByReport
// ─────────────────────────────────────────────────────────────────────────────

const listEventReportLinesByReport = `-- name: ListEventReportLinesByReport :many
SELECT id, report_id, category, quantity, gross_amount, net_amount, currency, created_at
FROM   event_report_lines
WHERE  report_id = $1
ORDER  BY category`

// ListEventReportLinesByReport returns all lines for a report ordered by category.
func (q *Queries) ListEventReportLinesByReport(
	ctx context.Context,
	reportID uuid.UUID,
) ([]EventReportLineRow, error) {
	rows, err := q.db.Query(ctx, listEventReportLinesByReport, reportID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var lines []EventReportLineRow
	for rows.Next() {
		r, err := scanEventReportLineRow(rows)
		if err != nil {
			return nil, err
		}
		lines = append(lines, r)
	}
	return lines, rows.Err()
}

// ─────────────────────────────────────────────────────────────────────────────
// AggregateSalesForEvent
// ─────────────────────────────────────────────────────────────────────────────

const aggregateSalesForEvent = `-- name: AggregateSalesForEvent :one
SELECT
    COUNT(t.id)::bigint                                                           AS quantity,
    COALESCE(SUM(COALESCE(cs.total, 0)), 0)::bigint                              AS gross_amount,
    COALESCE(SUM(
        COALESCE(cs.total, 0)
        - COALESCE(cs.platform_fee, 0)
        - COALESCE(cs.provider_fee, 0)
    ), 0)::bigint                                                                 AS net_amount,
    COALESCE(MAX(cs.currency), 'usd')                                             AS currency
FROM   tickets t
JOIN   sessions s  ON t.session_id        = s.id
JOIN   checkout_sessions cs ON t.checkout_session_id = cs.id
WHERE  s.event_id  = $1
  AND  cs.state    = 'completed'
  AND  COALESCE(cs.total, 0) > 0
  AND  t.status    = 'active'`

// AggregateSalesForEvent computes paid ticket sales for an event.
// Returns quantity (ticket count), gross_amount (sum of checkout totals),
// net_amount (gross minus platform_fee and provider_fee), and currency.
func (q *Queries) AggregateSalesForEvent(
	ctx context.Context,
	eventID uuid.UUID,
) (EventReportAggRow, error) {
	row := q.db.QueryRow(ctx, aggregateSalesForEvent, eventID)
	return scanEventReportAggRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// AggregateComplimentaryForEvent
// ─────────────────────────────────────────────────────────────────────────────

const aggregateComplimentaryForEvent = `-- name: AggregateComplimentaryForEvent :one
SELECT
    COUNT(t.id)::bigint AS quantity,
    0::bigint           AS gross_amount,
    0::bigint           AS net_amount,
    'usd'               AS currency
FROM   tickets t
JOIN   sessions s  ON t.session_id        = s.id
JOIN   checkout_sessions cs ON t.checkout_session_id = cs.id
WHERE  s.event_id  = $1
  AND  cs.state    = 'completed'
  AND  COALESCE(cs.total, 0) = 0`

// AggregateComplimentaryForEvent counts free (zero-price) tickets for an event.
// Returns quantity only; gross_amount and net_amount are always 0.
func (q *Queries) AggregateComplimentaryForEvent(
	ctx context.Context,
	eventID uuid.UUID,
) (EventReportAggRow, error) {
	row := q.db.QueryRow(ctx, aggregateComplimentaryForEvent, eventID)
	return scanEventReportAggRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// AggregateRefundsForEvent
// ─────────────────────────────────────────────────────────────────────────────

const aggregateRefundsForEvent = `-- name: AggregateRefundsForEvent :one
SELECT
    COUNT(*)::bigint                                   AS quantity,
    COALESCE(SUM(r.amount), 0)::bigint                 AS gross_amount,
    COALESCE(SUM(r.amount), 0)::bigint                 AS net_amount,
    COALESCE(MAX(r.currency), 'usd')                   AS currency
FROM (
    SELECT DISTINCT pr.id, pr.amount, pr.currency
    FROM   refunds pr
    JOIN   payment_intents pi ON pr.payment_intent_id = pi.id
    JOIN   checkout_sessions cs ON pi.checkout_session_id = cs.id
    JOIN   tickets t  ON t.checkout_session_id = cs.id
    JOIN   sessions s ON t.session_id          = s.id
    WHERE  s.event_id    = $1
      AND  pr.state      = 'succeeded'
      AND  pr.shop_order_id IS NULL
      AND  pr.settlement = 'provider'
      AND  pr.shop_order_id IS NULL
      AND  pr.origin     <> 'referral_cashback'
    UNION
    SELECT er.id, er.amount, er.currency
    FROM   refunds er
    JOIN   tickets t  ON t.id         = er.ticket_id
    JOIN   sessions s ON t.session_id = s.id
    WHERE  s.event_id    = $1
      AND  er.state      = 'succeeded'
      AND  er.shop_order_id IS NULL
      AND  er.settlement = 'external'
      AND  er.shop_order_id IS NULL
) r`

// AggregateRefundsForEvent computes succeeded refunds for an event.
// Returns quantity (distinct refund count), gross_amount = net_amount (total refunded).
func (q *Queries) AggregateRefundsForEvent(
	ctx context.Context,
	eventID uuid.UUID,
) (EventReportAggRow, error) {
	row := q.db.QueryRow(ctx, aggregateRefundsForEvent, eventID)
	return scanEventReportAggRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// AggregateReferralCashbackForEvent
// ─────────────────────────────────────────────────────────────────────────────

const aggregateReferralCashbackForEvent = `-- name: AggregateReferralCashbackForEvent :one
-- The "Refer a friend" cashback (spec 52) of an event: succeeded refunds of
-- origin referral_cashback paid on the orders of its sessions. They are money
-- the organizer returned to referrers, kept apart from the refunds to buyers
-- (AggregateRefundsForEvent leaves them out).
SELECT
    COUNT(*)::bigint                                   AS quantity,
    COALESCE(SUM(r.amount), 0)::bigint                 AS gross_amount,
    COALESCE(SUM(r.amount), 0)::bigint                 AS net_amount,
    COALESCE(MAX(r.currency), 'usd')                   AS currency
FROM   refunds r
JOIN   orders   o ON o.id = COALESCE(r.order_id, (SELECT t.order_id FROM tickets t WHERE t.id = r.ticket_id))
JOIN   sessions s ON s.id = o.session_id
WHERE  s.event_id = $1
  AND  r.state    = 'succeeded'
  AND  r.shop_order_id IS NULL
  AND  r.origin   = 'referral_cashback'`

// AggregateReferralCashbackForEvent computes the succeeded "Refer a friend"
// cashback refunds of an event. gross_amount = net_amount = their sum.
func (q *Queries) AggregateReferralCashbackForEvent(
	ctx context.Context,
	eventID uuid.UUID,
) (EventReportAggRow, error) {
	row := q.db.QueryRow(ctx, aggregateReferralCashbackForEvent, eventID)
	return scanEventReportAggRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// AggregateScansForEvent
// ─────────────────────────────────────────────────────────────────────────────

const aggregateScansForEvent = `-- name: AggregateScansForEvent :one
SELECT
    COUNT(b.id)::bigint AS quantity,
    0::bigint           AS gross_amount,
    0::bigint           AS net_amount,
    'usd'               AS currency
FROM   barcodes b
JOIN   tickets t  ON b.ticket_id  = t.id
JOIN   sessions s ON t.session_id = s.id
WHERE  s.event_id     = $1
  AND  b.scanned_at  IS NOT NULL`

// AggregateScansForEvent counts successfully scanned barcodes for an event.
// Returns quantity only; gross_amount and net_amount are always 0.
func (q *Queries) AggregateScansForEvent(
	ctx context.Context,
	eventID uuid.UUID,
) (EventReportAggRow, error) {
	row := q.db.QueryRow(ctx, aggregateScansForEvent, eventID)
	return scanEventReportAggRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// ReportRecipientRow — result type for GetReportRecipientsForOrg (feature #160)
// ─────────────────────────────────────────────────────────────────────────────

// ReportRecipientRow is the result of GetReportRecipientsForOrg.
//
// One row is returned per unique user (deduplicated by user_id / email).
// When a user holds multiple qualifying roles (organizer, agent, platform_operator),
// all roles are aggregated into Roles as a comma-separated string
// (e.g. "agent,organizer"), ordered alphabetically.
//
// This implements the deduplication rule from feature #160:
// "same human holds multiple roles → single combined package".
type ReportRecipientRow struct {
	UserID uuid.UUID `json:"user_id"`
	Email  string    `json:"email"`
	// Roles is a comma-separated list of roles this user holds in the org,
	// e.g. "organizer" or "agent,organizer". Always non-empty.
	Roles string `json:"roles"`
}

// scanReportRecipientRow scans a single GetReportRecipientsForOrg result row.
func scanReportRecipientRow(row interface {
	Scan(dest ...any) error
}) (ReportRecipientRow, error) {
	var r ReportRecipientRow
	err := row.Scan(&r.UserID, &r.Email, &r.Roles)
	return r, err
}

// ─────────────────────────────────────────────────────────────────────────────
// GetReportRecipientsForOrg
// ─────────────────────────────────────────────────────────────────────────────

const getReportRecipientsForOrg = `-- name: GetReportRecipientsForOrg :many
SELECT
    u.id                                             AS user_id,
    u.email,
    string_agg(m.role, ',' ORDER BY m.role)         AS roles
FROM   memberships m
JOIN   users u ON m.user_id = u.id
WHERE  m.org_id = $1
  AND  m.status = 'active'
  AND  m.role IN ('organizer', 'agent', 'platform_operator')
GROUP  BY u.id, u.email
ORDER  BY lower(u.email)`

// GetReportRecipientsForOrg resolves the deduplicated set of email recipients
// for a post-event report delivery. Returns one row per unique user; each row's
// Roles field contains a comma-separated list of the user's qualifying roles
// within the org (sorted alphabetically).
//
// Feature #160: deduplication — when organizer == agent (same user), exactly
// one ReportRecipientRow is returned for that user (Roles = "agent,organizer").
func (q *Queries) GetReportRecipientsForOrg(
	ctx context.Context,
	orgID uuid.UUID,
) ([]ReportRecipientRow, error) {
	rows, err := q.db.Query(ctx, getReportRecipientsForOrg, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var recipients []ReportRecipientRow
	for rows.Next() {
		r, err := scanReportRecipientRow(rows)
		if err != nil {
			return nil, err
		}
		recipients = append(recipients, r)
	}
	return recipients, rows.Err()
}
