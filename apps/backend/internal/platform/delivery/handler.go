// Package delivery implements the ticket.deliver worker job type (feature #141).
//
// On ticket issuance (payment.succeeded or free checkout), a ticket.deliver
// job is enqueued in worker_jobs with payload:
//
//	{"ticket_id": "<uuid>"}
//
// The handler implements honest delivery-status transitions (PR-03):
//
//  1. Decode the job payload and extract ticket_id.
//  2. Load the delivery_jobs row for this ticket.
//  3. Guard: if no real sender is configured (nil or dev-only), update status
//     to 'disabled' and return nil — never produce 'sent' without real SMTP.
//  4. Guard: if delivery_jobs is already terminal (sent/disabled/skipped/failed),
//     return nil — idempotent skip.
//  5. Resolve recipient email from delivery_jobs or ticket.holder_email.
//  6. If no email address found, update delivery_jobs to 'skipped' and return nil.
//  7. Under the order's delivery lock, claim pending or interrupted jobs
//     without confirmed SMTP acceptance.
//  8. Resolve organisation branding, the ticket's EAN-13 credential and
//     the presentation values the buyer reads — event name, session start,
//     venue name/city/timezone, category, holder name and the human-facing
//     ticket number — from the ticket's own rows (presentation.go), then
//     generate the PDF credential.
//  9. Render transactional email (localised, feature #289 T-2).
//  10. Record the letter and send via the injected email.Sender (real SMTP).
//     Release the jobs and retry if the send returns an error; end them as
//     'failed' when no retry may follow (worker.IsPermanent).
//  11. Update delivery_jobs to 'sent' after acceptance.
//  12. Emit an audit-log entry.
//
// SMTP credentials and ticket secrets are never written to log fields.
package delivery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/email"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery/pdf"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery/templates"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/directions"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/emailstatus"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// JobType is the worker job type string for ticket email delivery.
const JobType = "ticket.deliver"

// Delivery status constants used by the handler.
const (
	// StatusPending is the initial state; job not yet claimed.
	StatusPending = "pending"
	// StatusProcessing means the handler has claimed the row and SMTP is in-flight.
	StatusProcessing = "processing"
	// StatusSent is the terminal success state: SMTP server accepted the message.
	StatusSent = "sent"
	// StatusFailed is the terminal failure state: dead-lettered after max_attempts.
	StatusFailed = "failed"
	// StatusDisabled means no real sender was configured; email was never attempted.
	// Used when EMAIL_MODE is not 'smtp' or Sender is nil.
	StatusDisabled = "disabled"
	// StatusSkipped means no recipient email address was available at delivery time.
	// The worker terminates the job without sending.
	StatusSkipped = "skipped"
)

// Email template identifiers for the Template field of Payload.
const (
	// TemplateTicket is the standard ticket delivery email (paid/free checkout).
	TemplateTicket = "ticket"
	// TemplateInvitation is the complimentary/invitation email template (feature #149).
	// Used when tickets are issued as complimentary invitations rather than purchases.
	TemplateInvitation = "invitation"
)

// Payload is the JSON payload stored in worker_jobs.payload for
// ticket.deliver jobs.
type Payload struct {
	TicketID string `json:"ticket_id"`
	// Template selects the email template: "ticket" (default) or "invitation".
	// When empty, TemplateTicket is used.
	Template string `json:"template,omitempty"`
	// Locale selects the language for subject + body. Falls back to
	// templates.DefaultLocale when empty or unknown. Examples: "en", "de",
	// "es", "fr", "he", "cs", "ru". The enqueue paths populate it from
	// checkout_sessions.buyer_locale (migration 0105) — empty means the
	// purchase never stated a language (a gateway sale, or a ticket issued
	// before 0105) and the renderer falls back to English.
	Locale string `json:"locale,omitempty"`
	// RecipientExpiresAt is set by the operator "resend tickets to another
	// address" route (EC-13): the delivery_jobs row then holds a one-time
	// address that is NOT the order's, and this is the moment after which the
	// worker must not mail it any more. A job that starts later — a long
	// outage, a retry — is skipped instead of sending a buyer's tickets to an
	// address somebody typed a day ago. nil means the job has no deadline.
	RecipientExpiresAt *time.Time `json:"recipient_expires_at,omitempty"`
	// EventName, SessionStart, SessionTZ, VenueName, VenueAddress,
	// VenueCity, TierName, HolderName, TicketNumber, OrderNumber,
	// PriceMinor/Currency and PosterMediaID are optional presentation
	// hints that an enqueuer MAY bake into the job. All are safe to omit:
	// the handler resolves whatever is missing from the ticket's own rows
	// at render time (see presentation.go / step 8c below) exactly as it
	// resolves the recipient address and the EAN-13 credential.
	//
	// A hint that IS set always wins over the resolved value, so an
	// enqueuer that knows better (or a test that wants fixed content)
	// keeps control.
	//
	// Historical note: no production enqueuer has ever set any of these,
	// which is why every live ticket PDF printed "ArenaSoldOut.com Event" with blank
	// Venue / Category / Holder rows and a UTC session time until the
	// render-time resolution landed (2026-09-20).
	EventName    string    `json:"event_name,omitempty"`
	SessionStart time.Time `json:"session_start,omitempty"`
	SessionTZ    string    `json:"session_tz,omitempty"`
	// DoorsOpenAt is when the venue lets people in (sessions.doors_open_at,
	// migration 0128). Resolved at render time like the other hints; nil
	// prints no doors line.
	DoorsOpenAt *time.Time `json:"doors_open_at,omitempty"`
	// VenueLat / VenueLng are the venue's coordinates (venues.geo_lat/geo_lng).
	// Presentation hints like the rest: resolved at render time, never set by
	// an enqueuer. They count only as a pair (see internal/platform/directions).
	VenueLat   *float64 `json:"venue_lat,omitempty"`
	VenueLng   *float64 `json:"venue_lng,omitempty"`
	VenueName  string   `json:"venue_name,omitempty"`
	VenueCity  string   `json:"venue_city,omitempty"`
	TierName   string   `json:"tier_name,omitempty"`
	HolderName string   `json:"holder_name,omitempty"`
	// OrderNumber is the buyer-facing order reference printed in the PDF
	// footer ("Order 9096") — orders.system_id, the same integer the Bil24
	// wire calls orderId. Resolved at render time; empty drops the line.
	OrderNumber string `json:"order_number,omitempty"`
	// VenueAddress is the street line printed under the venue name.
	// Resolved at render time from venues.address_line1 (falling back to
	// the legacy free-form venues.address).
	VenueAddress string `json:"venue_address,omitempty"`
	// PriceMinor is what the buyer paid for THIS ticket, in minor units
	// (order_items.total — not the tier's list price). nil means "not
	// known"; the PDF then prints no price cell at all, which is also what
	// an invitation gets, because printing "0" on a gift ticket reads as a
	// pricing bug. Currency is the ISO code it is denominated in.
	PriceMinor *int64 `json:"price_minor,omitempty"`
	Currency   string `json:"currency,omitempty"`
	// EventEmailNote is the organizer's own text of the event (EC-31,
	// event_email_notes), stored already filtered by richtext.Normalize. The
	// ticket and change letters print it as "About the event". Resolved at
	// render time like the other hints; empty prints nothing.
	EventEmailNote string `json:"event_email_note,omitempty"`
	// EventEmailNoteFormat is the format EventEmailNote is stored in: "art"
	// or "text" (RT-02). A job queued before the release carries none, which
	// reads as "text".
	EventEmailNoteFormat string `json:"event_email_note_format,omitempty"`
	// PosterMediaID is the media_objects id of the event/session poster
	// drawn beside the date block — sessions.poster_media_id when the
	// session overrides it, events.poster_media_id otherwise. Resolved at
	// render time exactly like the presentation strings; the BYTES are then
	// fetched through the same MediaResolver the org logo uses (step 8d),
	// best effort, and a poster that cannot be fetched or is not an image
	// format gofpdf accepts simply does not appear on the ticket.
	PosterMediaID string `json:"poster_media_id,omitempty"`
	// TicketNumber is the human-facing ticket number shown to the buyer
	// (tickets.system_ticket_id rendered as decimal). Resolved at render
	// time; the PDF falls back to a short reference derived from the
	// ticket UUID when a legacy ticket has no system id. The buyer never
	// sees the UUID itself.
	TicketNumber string `json:"ticket_number,omitempty"`
	// SeatSector / SeatRow / SeatNumber (SEAT-C3, feature #311) are the
	// denormalized seat coordinates copied from the ticket's
	// seat_sector / seat_row / seat_number columns onto the delivery
	// job. All three are empty for general-admission tickets, in which
	// case the templates and the PDF renderer omit the seat block.
	SeatSector string `json:"seat_sector,omitempty"`
	SeatRow    string `json:"seat_row,omitempty"`
	SeatNumber string `json:"seat_number,omitempty"`
	// QRPayload is the value to encode into the PDF QR code. The handler
	// falls back to TicketID if empty so existing enqueuers keep working.
	QRPayload string `json:"qr_payload,omitempty"`
	// HumanCode is the SEAT-C4 human-readable manual-entry fallback code
	// printed under the QR on the PDF and shown in email bodies.
	// Eight Crockford Base32 characters in canonical form (no hyphen).
	// Empty for pre-SEAT-C4 tickets; the PDF renderer omits the code block
	// when this field is empty.
	HumanCode string `json:"human_code,omitempty"`
	// EAN13 is the platform-minted EAN-13 barcode number (feature #502)
	// printed as plain text under the QR/human-code block on the PDF
	// (feature #503, W1-B6b, spec §11). Left empty by enqueuers; the
	// handler resolves it from the ticket_credentials table at render
	// time (see step 9 below) so callers never need to know about it.
	// Legacy tickets issued before #502 (and not yet backfilled by the
	// tickets.backfill_ean13 job) simply omit the line.
	EAN13 string `json:"ean13,omitempty"`
	// TicketPDFFormat controls the PDF layout: "mobile" (default),
	// "a4", or "both". Resolved from the owning org's ticket_pdf_format
	// flag at enqueue time. Empty → delivery worker defaults to "mobile".
	TicketPDFFormat string `json:"ticket_pdf_format,omitempty"`

	// ── Organisation branding (feature #290, T-3) ─────────────────────
	// These mirror the organizations table columns the email header and
	// footer surface (logo_media_id, name, website_url, legal_name,
	// legal_address_*, contact_email). All are optional; the handler
	// substitutes platform defaults when a field is empty so the email
	// header always carries a logo and the footer always identifies a
	// legal entity (EU "commercial communications" rule).
	//
	// OrgLogoMediaID is the UUID of the organisation logo in the media
	// table. When non-empty the handler resolves the bytes (for the PDF
	// embed) and a signed URL (for the email <img src>) via the
	// MediaResolver. When empty the platform fallback logo URL is used
	// and the PDF header simply omits the logo image slot.
	OrgLogoMediaID string `json:"org_logo_media_id,omitempty"`
	// OrgAccentColor is the organization's branding.primary (migration
	// 0203, spec 62 P-23), the accent of the PDF and the letter. A hint like
	// the presentation fields: resolved at render time (resolvePresentation)
	// when empty; only a "#rrggbb" value is used, anything else keeps the
	// platform default.
	OrgAccentColor string `json:"org_accent_color,omitempty"`
	OrgName        string `json:"org_name,omitempty"`
	// PromoterName is the event's promoter when it is not the selling
	// organization (migration 0113). Printed as the PDF's "Organizer"
	// instead of OrgName; the header wordmark and the e-mail branding stay
	// the organization's. Resolved at render time (presentation.go) when
	// the enqueuer left it empty — which every enqueuer does.
	PromoterName           string `json:"promoter_name,omitempty"`
	OrgWebsiteURL          string `json:"org_website_url,omitempty"`
	OrgLegalName           string `json:"org_legal_name,omitempty"`
	OrgLegalAddressLine1   string `json:"org_legal_address_line1,omitempty"`
	OrgLegalAddressLine2   string `json:"org_legal_address_line2,omitempty"`
	OrgLegalAddressPostal  string `json:"org_legal_address_postal_code,omitempty"`
	OrgLegalAddressCity    string `json:"org_legal_address_city,omitempty"`
	OrgLegalAddressCountry string `json:"org_legal_address_country,omitempty"`
	OrgContactEmail        string `json:"org_contact_email,omitempty"`
	// ContactFormURL is the hosted page's "Write to the organizer" link,
	// printed instead of an address when the ticket was sold through a hosted
	// page without a public e-mail (ContactRoute). Set when the letter is
	// rendered; an enqueuer never needs to.
	ContactFormURL string `json:"contact_form_url,omitempty"`
	// OrgRegistrationNumber, OrgTaxID and OrgTaxIDScheme identify the seller
	// in the letter footer and on the PDF (HP-4b); empty prints nothing.
	OrgRegistrationNumber string `json:"org_registration_number,omitempty"`
	OrgTaxID              string `json:"org_tax_id,omitempty"`
	OrgTaxIDScheme        string `json:"org_tax_id_scheme,omitempty"`
	// SenderEmail is used only while SenderVerificationStatus is "verified".
	// It is populated from the organization record by the enqueueing path.
	SenderEmail              string `json:"sender_email,omitempty"`
	SenderVerificationStatus string `json:"sender_verification_status,omitempty"`
	// FromName names the sender in the From header. Only a shop letter sets
	// it: the shop's own name (shop_settings.shop_name, migration 0200).
	FromName string `json:"from_name,omitempty"`
}

// HandlerOptions bundles the dependencies required by the delivery handler.
type HandlerOptions struct {
	// TicketQueries provides access to the tickets table.
	TicketQueries *gen.Queries
	// DeliveryJobQueries provides access to the delivery_jobs table.
	DeliveryJobQueries *gen.Queries
	// CredentialQueries provides access to the ticket_credentials table.
	// Used to lazily generate the PDF credential for the ticket.
	CredentialQueries *gen.Queries
	// Sender delivers the transactional email.
	//
	// IMPORTANT (PR-03): only a real SMTP sender (SMTPSender) is permitted in
	// production. If Sender is nil or implements email.DevOnlySender, the handler
	// updates delivery_jobs to StatusDisabled and returns nil — it NEVER updates
	// to StatusSent without a real SMTP acceptance.
	Sender email.Sender
	// FromAddress is the envelope and header From address for outgoing emails.
	// Example: "ArenaSoldOut.com <tickets@arena.example.com>"
	FromAddress string
	// TicketFromAddress is the dedicated bare address ticket and invitation
	// letters go out from (TICKET_EMAIL_FROM). Empty keeps the SMTP default.
	// An organization's verified own sender still wins over it.
	TicketFromAddress string
	// Templates renders the localized email bodies (feature #289, T-2).
	// When nil, NewHandler lazy-constructs a default Renderer from the
	// embedded templates so callers that haven't migrated still work.
	Templates *templates.Renderer
	// Media resolves an organisation logo_media_id to (bytes, signed URL)
	// for both PDF embedding and the email <img src> (feature #290, T-3).
	// When nil, every email/PDF falls back to the platform logo.
	Media MediaResolver
	// TicketsBaseURL is PUBLIC_TICKETS_BASE_URL, the origin of the hosted
	// pages. A letter about a ticket sold through a hosted page without a
	// public e-mail links that page's contact form (ContactRoute); empty
	// prints no link.
	TicketsBaseURL string
	// ContactFormEnabled is config.ContactFormReady: the hosted page shows its
	// contact form. When false a letter never links the form (the page would
	// open without it); a public e-mail is still printed.
	ContactFormEnabled bool
	// APIBaseURL is the public API origin (config.APIPublicBaseURL). The ticket
	// e-mail links each ticket's PDF on it (download_links.go); empty prints
	// no links.
	APIBaseURL string
	// Logger receives structured log entries. Defaults to slog.Default() when nil.
	Logger *slog.Logger
}

// MediaResolver is the narrow interface the delivery handler uses to
// resolve a media id (a UUID string) into the bytes that go into the PDF
// and the signed URL used by the email <img src> tag.
//
// Two media ids go through it: the organisation logo_media_id (the signed
// URL is used by the e-mail header, the bytes by the PDF header band) and
// the event/session poster (bytes only — see resolvePoster). The method
// name predates the second caller; it resolves any media object.
//
// Implementations are expected to:
//   - Return an error wrapping ErrLogoNotFound when the media id does
//     not exist or has been soft-deleted, so the handler can fall back
//     to the platform logo without retrying.
//   - Never block the delivery pipeline on a media-store outage: a
//     transient error logs a warning and the handler falls back to the
//     platform logo for that email only.
type MediaResolver interface {
	// ResolveLogo returns the logo image bytes and a fully-qualified
	// download URL (typically a signed media URL valid for several
	// minutes — long enough that the recipient's MUA can fetch the
	// inline <img> on display).
	ResolveLogo(ctx context.Context, mediaID string) (bytes []byte, signedURL string, err error)
}

// ErrLogoNotFound is the canonical error a MediaResolver returns when
// the requested logo_media_id does not exist. Wrap with %w so the
// handler can use errors.Is to distinguish "fall back to platform
// logo" (not-found) from "real outage" (everything else).
var ErrLogoNotFound = errors.New("delivery: org logo not found")

// NewHandler constructs a worker.HandlerFunc for ticket.deliver jobs.
//
// The returned HandlerFunc is safe for concurrent calls from the worker pool.
// It closes over the provided HandlerOptions — all dependencies must remain
// valid for the lifetime of the worker process.
func NewHandler(opts HandlerOptions) worker.HandlerFunc {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	renderer := opts.Templates
	if renderer == nil {
		// Best-effort lazy construction. If the embedded templates fail
		// to parse, fall back to nil so the hard-coded renderers below
		// take over — never block delivery on a template-load error.
		if r, err := templates.New(); err == nil {
			renderer = r
		} else {
			logger.Warn("delivery: failed to initialise embedded templates; falling back to legacy renderers",
				slog.String("error", err.Error()),
			)
		}
	}

	var pool *pgxpool.Pool
	var lockSlots chan struct{}
	if opts.DeliveryJobQueries != nil {
		pool, _ = opts.DeliveryJobQueries.DB().(*pgxpool.Pool)
		if pool != nil {
			// Leave room for handler queries even when several workers hold
			// or are waiting for an advisory lock.
			if maxConns := pool.Stat().MaxConns(); maxConns >= 2 {
				lockSlots = make(chan struct{}, maxConns-1)
			}
		}
	}

	return func(ctx context.Context, payload []byte) error {
		// ── 1. Parse payload ──────────────────────────────────────────────────
		var p Payload
		if err := json.Unmarshal(payload, &p); err != nil {
			// Malformed payload: do not retry (permanent failure).
			logger.Error("delivery: malformed job payload",
				slog.String("payload", string(payload)),
				slog.String("error", err.Error()),
			)
			return nil // return nil to prevent infinite retries on bad payload
		}
		ticketID, err := uuid.Parse(p.TicketID)
		if err != nil {
			logger.Error("delivery: invalid ticket_id in payload",
				slog.String("ticket_id", p.TicketID),
				slog.String("error", err.Error()),
			)
			return nil // permanent failure — bad UUID
		}
		if opts.DeliveryJobQueries != nil {
			if lockSlots == nil {
				return errors.New("delivery: order letter requires a connection pool with at least two connections")
			}
			select {
			case lockSlots <- struct{}{}:
				defer func() { <-lockSlots }()
			case <-ctx.Done():
				return ctx.Err()
			}
			unlock, err := lockOrderLetter(ctx, pool, ticketID)
			if err != nil {
				return fmt.Errorf("delivery: lock letter for ticket %s: %w", ticketID, err)
			}
			defer unlock()
		}

		// Settle an earlier handoff before checking the conditions for a new send.
		var deliveryJobID uuid.UUID
		var recipientEmail, currentStatus string
		if q := opts.DeliveryJobQueries; q != nil {
			dj, err := q.GetDeliveryJobByTicketID(ctx, ticketID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("delivery: get delivery_job for ticket %s: %w", ticketID, err)
			}
			if err == nil {
				deliveryJobID, currentStatus = dj.ID, dj.Status
				if dj.RecipientEmail != nil {
					recipientEmail = *dj.RecipientEmail
				}
			}
			if currentStatus == StatusProcessing {
				settled, err := settleRecordedLetter(ctx, q, logger, deliveryJobID)
				if err != nil || settled {
					return err
				}
				if err := failUnconfirmedLetter(ctx, q, logger, deliveryJobID); err != nil {
					return fmt.Errorf("delivery: letter of ticket %s: %w", ticketID, err)
				}
			}
		}

		// ── 1b. Guard: only an ACTIVE ticket gets a letter ────────────────────
		// The ticket may have been cancelled after this job was queued (or the
		// job was queued by a resend that raced the cancel). Re-check right
		// before anything is rendered or sent; a non-active ticket ends the job
		// as skipped, permanently, and no PDF is made. A review_hold is a flag
		// on an active ticket and does not stop the letter.
		if opts.TicketQueries != nil {
			tk, tkErr := opts.TicketQueries.GetTicketByID(ctx, ticketID)
			if tkErr != nil && !errors.Is(tkErr, pgx.ErrNoRows) {
				return fmt.Errorf("delivery: get ticket %s: %w", ticketID, tkErr)
			}
			if tkErr != nil {
				return worker.Permanent(fmt.Errorf("delivery: ticket %s not found", ticketID))
			}
			if tk.Status != "active" {
				logger.Info("delivery: ticket is not active; skipping",
					slog.String("ticket_id", ticketID.String()),
					slog.String("ticket_status", tk.Status),
				)
				if deliveryJobID != uuid.Nil && (currentStatus == StatusPending || currentStatus == StatusProcessing) {
					reason := "ticket is not active (" + tk.Status + ")"
					_, _ = opts.DeliveryJobQueries.UpdateDeliveryJobStatus(ctx, deliveryJobID, StatusSkipped, &reason)
				}
				return nil
			}
		}
		// The organizer contact follows the owner rule at render time
		// (ContactRoute): before the letter's other tickets copy the payload.
		applyContactRoute(ctx, queriesOrNil(opts.TicketQueries), formLink{opts.TicketsBaseURL, opts.ContactFormEnabled}, ticketID, &p, logger)
		// The organizer's own address (promoter, else organization) wins over
		// the route: every buyer letter tells the buyer not to reply and
		// where to write, and that address is the Reply-To.
		if opts.TicketQueries != nil {
			applyBuyerContact(ctx, opts.TicketQueries.DB(), ticketID, &p, logger)
		}

		// ── 2. Guard: honest sender required (PR-03) ──────────────────────────
		// If Sender is nil or is a dev-only sender (e.g. LogSender), we cannot
		// honestly report that the message was delivered. Mark the delivery_jobs
		// row as 'disabled' and return nil (terminal, non-retryable).
		// Production config validation (PR-00) already blocks EMAIL_MODE≠smtp in
		// APP_ENV=production; this guard ensures the handler is also honest at
		// the domain level regardless of config.
		// Resolve sender identity immediately before delivery. A queued email
		// cannot retain an address that Brevo has since revoked.
		if opts.TicketQueries != nil {
			senderEmail, senderStatus, senderErr := opts.TicketQueries.GetSenderIdentityByTicketID(ctx, ticketID)
			if senderErr == nil && senderEmail != nil {
				p.SenderEmail, p.SenderVerificationStatus = *senderEmail, senderStatus
			} else if senderErr != nil && !errors.Is(senderErr, pgx.ErrNoRows) {
				logger.Warn("delivery: sender identity lookup failed; using platform sender", slog.String("ticket_id", ticketID.String()), slog.String("error", senderErr.Error()))
			}
		}

		if opts.Sender == nil || email.IsDevOnly(opts.Sender) {
			logger.Warn("delivery: no production email sender configured; marking delivery disabled",
				slog.String("ticket_id", ticketID.String()),
				slog.Bool("sender_nil", opts.Sender == nil),
				slog.Bool("sender_dev_only", opts.Sender != nil && email.IsDevOnly(opts.Sender)),
			)
			if deliveryJobID != uuid.Nil && !isTerminalOrProcessing(currentStatus) {
				reason := "no production email sender configured (EMAIL_MODE is not smtp)"
				_, _ = opts.DeliveryJobQueries.UpdateDeliveryJobStatus(ctx, deliveryJobID, StatusDisabled, &reason)
			}
			return nil
		}

		// ── 4. Guard: idempotency — skip if already terminal ──────────────────
		// If a previous handler invocation already reached a terminal status
		// (sent, disabled, skipped, failed) for this delivery_job, skip.
		if deliveryJobID != uuid.Nil && isTerminalStatus(currentStatus) {
			logger.Info("delivery: delivery_job already in terminal status; skipping",
				slog.String("ticket_id", ticketID.String()),
				slog.String("delivery_job_id", deliveryJobID.String()),
				slog.String("status", currentStatus),
			)
			return nil
		}

		// ── 4b. Guard: a one-time recipient address that has expired ─────────
		// (EC-13) The operator chose an address for ONE resend; once its
		// deadline has passed the job is skipped, never sent to a stale address.
		if p.RecipientExpiresAt != nil && time.Now().After(*p.RecipientExpiresAt) {
			logger.Info("delivery: one-time recipient address expired; skipping",
				slog.String("ticket_id", ticketID.String()),
			)
			if opts.DeliveryJobQueries != nil && deliveryJobID != uuid.Nil && currentStatus == StatusPending {
				reason := "one-time recipient address expired before delivery"
				_, _ = opts.DeliveryJobQueries.UpdateDeliveryJobStatus(ctx, deliveryJobID, StatusSkipped, &reason)
			}
			return nil
		}

		// ── 5. Resolve recipient email ────────────────────────────────────────
		if recipientEmail == "" && opts.TicketQueries != nil {
			ticket, tErr := opts.TicketQueries.GetTicketByID(ctx, ticketID)
			if tErr != nil && !errors.Is(tErr, pgx.ErrNoRows) {
				return fmt.Errorf("delivery: get ticket %s: %w", ticketID, tErr)
			}
			if tErr == nil && ticket.HolderEmail != nil {
				recipientEmail = *ticket.HolderEmail
			}
		}

		// ── 6. Guard: no email address → skipped (not sent) ──────────────────
		if recipientEmail == "" {
			// No email address available — terminal skip; no retry.
			logger.Warn("delivery: no email address for ticket; marking delivery skipped",
				slog.String("ticket_id", ticketID.String()),
			)
			if opts.DeliveryJobQueries != nil && deliveryJobID != uuid.Nil {
				skipReason := "no email address available at delivery time"
				_, _ = opts.DeliveryJobQueries.UpdateDeliveryJobStatus(
					ctx, deliveryJobID, StatusSkipped, &skipReason,
				)
			}
			return nil
		}

		// ── 7. Claim the order and recipient's eligible jobs ─────────────────
		members := []*letterMember{{ticketID: ticketID, jobID: deliveryJobID, p: p}}
		if opts.DeliveryJobQueries != nil && deliveryJobID != uuid.Nil {
			claimed, claimErr := claimLetterMembers(ctx, opts.DeliveryJobQueries, ticketID, deliveryJobID, p)
			if claimErr != nil {
				// Transient DB error claiming the job — let worker retry.
				return fmt.Errorf("delivery: claim delivery_job %s for processing: %w",
					deliveryJobID, claimErr)
			}
			if claimed == nil {
				if currentStatus == StatusProcessing {
					// A webhook may have confirmed the letter between the
					// first settlement check and the claim.
					_, err := settleRecordedLetter(ctx, opts.DeliveryJobQueries, logger, deliveryJobID)
					return err
				}
				logger.Info("delivery: delivery_job not claimable; skipping",
					slog.String("ticket_id", ticketID.String()),
					slog.String("delivery_job_id", deliveryJobID.String()),
				)
				return nil
			}
			members = claimed
		}
		// fail hands every claimed job back to 'pending' before the error is
		// returned, so the worker's retry claims the whole letter again.
		fail := func(err error) error {
			if opts.DeliveryJobQueries != nil {
				releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), letterRecordTimeout)
				defer cancel()
				releaseLetterMembers(releaseCtx, opts.DeliveryJobQueries, members, err.Error(), logger)
			}
			return err
		}

		// ── 8. Resolve organisation branding ─────────────────────────────────
		// Feature #290 (T-3). Pulls the org logo bytes + signed URL via
		// the media adapter (when configured and OrgLogoMediaID is set),
		// falling back to no logo otherwise. Also assembles
		// the EU "commercial communications" minimum-identification
		// block from the legal_name + legal_address_* + contact_email
		// fields carried on the payload, substituting platform defaults
		// for any blank fields.
		brand := resolveBranding(ctx, opts.Media, p, logger)
		branding := brand.Branding
		// The seller is the organization; the provider only processed the
		// payment (spec 51 section 2). An invitation names no provider.
		if p.Template != TemplateInvitation {
			branding.PaymentProvider = ticketPaymentProvider(ctx, opts.TicketQueries, ticketID, logger)
		}

		// ── 8b–9. Every ticket of the letter ─────────────────────────────────
		// The EAN-13 credential, the presentation values the buyer reads and
		// the PDF credential, per ticket (order_letter.go). Prefer the T-1 PDF
		// renderer so the attached document carries the QR code and full
		// ticket detail; a ticket whose PDF credential already exists costs
		// nothing to render again.
		for _, m := range members {
			if err := prepareLetterTicket(ctx, opts, logger, m, m.ticketID == ticketID, branding, brand.LogoBytes, p); err != nil {
				return fail(err)
			}
		}
		sortLetterMembers(members)
		var own *letterMember
		for _, m := range members {
			if m.ticketID == ticketID {
				own = m
				break
			}
		}
		// The event, session and holder the letter speaks about are the own
		// ticket's: the tickets of one order belong to one purchase.
		p = own.p

		// ── 10. Build email ───────────────────────────────────────────────────
		// Localized templates from the templates package (feature #289, T-2).
		// Falls back to the legacy hard-coded English renderers only when the
		// embedded templates failed to load at process start.
		kind := templates.TemplateKindTicket
		if p.Template == TemplateInvitation {
			kind = templates.TemplateKindInvitation
		}

		// The buyer-facing number, never the internal UUID — the body's ticket
		// line and the attachment filename are what a buyer quotes back to
		// support, and the PDF prints the same value.
		ticketNumber := own.number

		// The payment block: the order's money, only when this letter carries
		// every ticket of a paid order.
		var payment *templates.PaymentData
		complimentaryOrder := false
		if kind == templates.TemplateKindTicket && opts.DeliveryJobQueries != nil {
			summary, sErr := opts.DeliveryJobQueries.GetDeliveryPaymentSummaryByTicketID(ctx, ticketID)
			switch {
			case sErr == nil:
				payment = buildPaymentData(summary, p.SessionTZ, len(members))
				payment = addGoodsToPayment(payment, summary, own.pickup)
				complimentaryOrder = summary.OrderSource != nil && *summary.OrderSource == "complimentary"
			case !errors.Is(sErr, pgx.ErrNoRows):
				logger.Warn("delivery: payment summary lookup failed; sending without the payment block",
					slog.String("ticket_id", ticketID.String()),
					slog.String("error", sErr.Error()),
				)
			}
		}

		withdrawalNotice := withdrawalNoticeFor(ctx, opts, logger, ticketID, kind, complimentaryOrder)
		whiteLabel := whiteLabelForTicket(ctx, whiteLabelQueries(opts.DeliveryJobQueries), logger, ticketID.String())

		lines := ticketLinesFor(kind, members, p.Locale, payment == nil)
		attachDownloadLinks(ctx, opts, logger, kind, members, lines)
		reissue := reissueDataFor(ctx, opts, logger, kind, ticketID)

		var htmlBody, textBody, subject string
		if renderer != nil {
			out, rErr := renderer.Render(kind, p.Locale, templates.Data{
				TicketID:       ticketNumber,
				RecipientEmail: recipientEmail,
				HolderName:     p.HolderName,
				EventName:      defaultStr(p.EventName, "ArenaSoldOut.com Event"),
				SessionStart:   formatSessionForEmail(p.SessionStart, p.SessionTZ),
				DoorsOpen:      formatClockForEmail(p.DoorsOpenAt, p.SessionTZ),
				VenueName:      joinNonEmpty(", ", p.VenueName, p.VenueCity),
				Directions:     directions.Build(p.VenueLat, p.VenueLng, p.VenueAddress, p.VenueCity),
				TierName:       p.TierName,
				SeatSector:     p.SeatSector,
				SeatRow:        p.SeatRow,
				SeatNumber:     p.SeatNumber,
				Branding:       branding,
				Contact:        templates.BuyerContact{Email: p.OrgContactEmail, OrderNumber: p.OrderNumber},
				Tickets:        lines,
				Payment:        payment,

				WithdrawalNotice: withdrawalNotice,
				WhiteLabel:       whiteLabel,
				EventNote:        ticketEventNote(kind, p.EventEmailNote, p.EventEmailNoteFormat),
				Reissue:          reissue,
			})
			if rErr != nil {
				return fail(fmt.Errorf("delivery: render templates for ticket %s: %w",
					ticketID, rErr))
			}
			subject, htmlBody, textBody = out.Subject, out.HTMLBody, out.TextBody
		} else {
			switch p.Template {
			case TemplateInvitation:
				htmlBody = renderInvitationEmailHTML(ticketNumber, recipientEmail)
				textBody = renderInvitationEmailText(ticketNumber, recipientEmail)
				subject = "You're invited — ArenaSoldOut.com"
			default:
				htmlBody = renderTicketEmailHTML(ticketNumber, recipientEmail)
				textBody = renderTicketEmailText(ticketNumber, recipientEmail)
				subject = "Your ticket — ArenaSoldOut.com"
			}
		}

		msg := ticketEmailMessage(p, recipientEmail, subject, htmlBody, textBody)
		applyTicketFromAddress(&msg, opts.TicketFromAddress)
		applyBrandSender(&msg, brandSenderName(p))
		attachmentBytes := 0
		for _, m := range members {
			if len(m.pdf) == 0 {
				continue
			}
			msg.Attachments = append(msg.Attachments, email.Attachment{
				Filename:    fmt.Sprintf("ticket-%s.pdf", m.number),
				ContentType: "application/pdf",
				Data:        m.pdf,
			})
			attachmentBytes += len(m.pdf)
		}

		// ── 11. Record the handoff and send via SMTP ───────────────────────────
		var letterDB emailstatus.DB
		letter := emailstatus.NewLetter{Kind: emailstatus.KindTicket, Recipient: recipientEmail,
			TemplateVersion: templateVersionFor(renderer, kind, p.Locale, !ticketEventNote(kind, p.EventEmailNote, p.EventEmailNoteFormat).Empty())}
		if kind == templates.TemplateKindInvitation {
			letter.Kind = emailstatus.KindInvitation
		}
		ticketIDs := make([]uuid.UUID, 0, len(members))
		for _, m := range members {
			ticketIDs = append(ticketIDs, m.ticketID)
			letter.TicketNumbers = append(letter.TicketNumbers, m.number)
		}
		var letterJobs []uuid.UUID
		if opts.DeliveryJobQueries != nil {
			letterDB = opts.DeliveryJobQueries.DB()
			orgID, orderID, lErr := ticketLetterContext(ctx, letterDB, ticketID)
			if lErr != nil {
				return fail(fmt.Errorf("delivery: find letter context: %w", lErr))
			}
			letter.OrgID, letter.OrderID = orgID, orderID
			for _, m := range members {
				if m.jobID != uuid.Nil {
					letterJobs = append(letterJobs, m.jobID)
				}
			}
		}
		if sendErr := sendRecorded(ctx, opts.Sender, letterDB, logger, letter, msg, letterJobs); sendErr != nil {
			recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), letterRecordTimeout)
			defer cancel()
			if deliveryJobID != uuid.Nil {
				settled, err := settleRecordedLetter(recordCtx, opts.DeliveryJobQueries, logger, deliveryJobID)
				if err != nil {
					err = errors.Join(sendErr, err)
					if email.IsOutcomeUnknown(sendErr) {
						return worker.Permanent(err)
					}
					return err
				}
				if settled {
					return nil
				}
			}
			permanent := worker.IsPermanent(sendErr)
			if permanent && opts.DeliveryJobQueries != nil {
				// Refused for good, or the relay has the letter and never
				// answered: no job of this letter sends it again. A person can
				// still resend the ticket.
				setLetterMembers(recordCtx, opts.DeliveryJobQueries, members, StatusFailed, sendErr.Error(), logger)
			} else {
				_ = fail(sendErr)
			}
			if err := afterReissueLetter(recordCtx, opts.DeliveryJobQueries, logger, ticketIDs, recipientEmail, false); err != nil {
				logger.Error("delivery: reissue journal update failed after the letter", slog.String("error", err.Error()))
			}
			logger.Warn("delivery: SMTP send failed; worker will retry",
				slog.String("ticket_id", ticketID.String()),
				slog.String("to", recipientEmail),
				slog.Bool("permanent", permanent),
				slog.String("error", sendErr.Error()),
			)
			return fmt.Errorf("delivery: send email to %s: %w", recipientEmail, sendErr)
		}

		// Apply the reissue before marking the jobs terminal so a retry can
		// finish the bookkeeping using the recorded acceptance.
		reissueCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), letterRecordTimeout)
		defer cancel()
		if err := afterReissueLetter(reissueCtx, opts.DeliveryJobQueries, logger, ticketIDs, recipientEmail, true); err != nil {
			if deliveryJobID != uuid.Nil {
				return fmt.Errorf("delivery: apply reissue after the letter: %w", err)
			}
			logger.Error("delivery: reissue journal update failed after the letter", slog.String("error", err.Error()))
		}

		// ── 12. Update every delivery_jobs row of the letter to 'sent' ───────
		// On a retry, the recorded acceptance can settle the remaining rows.
		var statusErr error
		if opts.DeliveryJobQueries != nil {
			statusCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), letterRecordTimeout)
			defer cancel()
			for _, m := range members {
				if m.jobID == uuid.Nil {
					continue
				}
				if _, updErr := opts.DeliveryJobQueries.UpdateDeliveryJobStatus(
					statusCtx, m.jobID, StatusSent, nil,
				); updErr != nil {
					logger.Warn("delivery: update delivery_job to 'sent' failed after SMTP success; reconciliation required",
						slog.String("delivery_job_id", m.jobID.String()),
						slog.String("ticket_id", m.ticketID.String()),
						slog.String("error", updErr.Error()),
					)
					statusErr = errors.Join(statusErr, updErr)
				}
			}
		}

		// ── 13. Audit log ─────────────────────────────────────────────────────
		// SMTP credentials, barcodes, QR payloads, and signed URLs are not
		// included in log fields (PR-03 redaction requirement).
		// "delivery: email sent" is the canonical audit-log marker checked by
		// TestDelivery141_Step9_HandlerGoHasAuditLogSent.
		logger.Info("delivery: email sent",
			slog.String("ticket_id", ticketID.String()),
			slog.String("delivery_job_id", deliveryJobID.String()),
			slog.Int("tickets", len(members)),
			slog.Int("attachment_bytes", attachmentBytes),
		)

		return statusErr
	}
}

// ticketEmailMessage constructs the ticket-delivery message after the handler
// has resolved its recipient and rendered its localized content. Replies go to
// the organiser contact when one was supplied in the durable job payload;
// delivery still originates from the platform's configured SMTP sender. A
// letter that points to the hosted page's contact form (ContactRoute) has no
// Reply-To and goes from the platform address, never the organization's own
// sender: the owner rule is that no organizer address is published there.
func ticketEmailMessage(p Payload, recipientEmail, subject, htmlBody, textBody string) email.Message {
	from := ""
	viaForm := strings.TrimSpace(p.OrgContactEmail) == "" && strings.TrimSpace(p.ContactFormURL) != ""
	if p.SenderVerificationStatus == "verified" && !viaForm {
		from = strings.TrimSpace(p.SenderEmail)
	}
	return email.Message{
		From:     from,
		FromName: strings.TrimSpace(p.FromName),
		To:       recipientEmail,
		Subject:  subject,
		ReplyTo:  strings.TrimSpace(p.OrgContactEmail),
		HTMLBody: htmlBody,
		TextBody: textBody,
	}
}

// applyTicketFromAddress sends a ticket or invitation letter from the
// dedicated ticket address when one is configured. An organization's verified
// own sender (already in msg.From) wins; other letters never call this.
func applyTicketFromAddress(msg *email.Message, ticketFrom string) {
	if msg.From == "" {
		msg.From = strings.TrimSpace(ticketFrom)
	}
}

// isTerminalStatus reports whether status is a final, non-retryable state.
func isTerminalStatus(status string) bool {
	switch status {
	case StatusSent, StatusFailed, StatusDisabled, StatusSkipped:
		return true
	}
	return false
}

// isTerminalOrProcessing reports whether status is terminal or already being
// processed. Used in the disabled-sender guard to avoid clobbering a row that
// another worker path has already claimed.
func isTerminalOrProcessing(status string) bool {
	return isTerminalStatus(status) || status == StatusProcessing
}

// ──────────────────────────────────────────────────────────────────────────────
// Email renderers
// ──────────────────────────────────────────────────────────────────────────────

// renderTicketEmailHTML returns a minimal HTML body for the ticket delivery email.
func renderTicketEmailHTML(ticketNumber, recipientEmail string) string {
	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="en">
<head><meta charset="UTF-8"><title>Your Ticket</title></head>
<body style="font-family:sans-serif;max-width:600px;margin:0 auto;padding:20px">
  <h1 style="color:#1a1a2e">Your ticket is ready</h1>
  <p>Hello,</p>
  <p>Your ticket has been issued. Please find the PDF attached to this email.</p>
  <p style="font-size:12px;color:#666">Ticket ID: %s</p>
  <p style="font-size:12px;color:#666">Delivered to: %s</p>
  <hr>
  <p style="font-size:11px;color:#999">ArenaSoldOut.com — automated delivery</p>
</body>
</html>`, ticketNumber, recipientEmail)
}

// renderTicketEmailText returns a plain-text fallback body for the ticket delivery email.
func renderTicketEmailText(ticketNumber, recipientEmail string) string {
	return fmt.Sprintf(
		"Your ticket is ready\n\nHello,\n\n"+
			"Your ticket has been issued. Please find the PDF attached to this email.\n\n"+
			"Ticket ID: %s\n"+
			"Delivered to: %s\n\n"+
			"ArenaSoldOut.com — automated delivery\n",
		ticketNumber, recipientEmail,
	)
}

// renderInvitationEmailHTML returns the HTML body for complimentary invitation emails.
// Used when Payload.Template == TemplateInvitation (feature #149).
func renderInvitationEmailHTML(ticketNumber, recipientEmail string) string {
	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="en">
<head><meta charset="UTF-8"><title>You're Invited</title></head>
<body style="font-family:sans-serif;max-width:600px;margin:0 auto;padding:20px">
  <h1 style="color:#1a1a2e">You're invited!</h1>
  <p>Hello,</p>
  <p>You have been issued a complimentary invitation ticket. Please find the PDF attached to this email.</p>
  <p>This ticket has been provided to you as a complimentary invitation — no payment is required.</p>
  <p style="font-size:12px;color:#666">Ticket ID: %s</p>
  <p style="font-size:12px;color:#666">Delivered to: %s</p>
  <hr>
  <p style="font-size:11px;color:#999">ArenaSoldOut.com — automated invitation delivery</p>
</body>
</html>`, ticketNumber, recipientEmail)
}

// renderInvitationEmailText returns the plain-text fallback body for complimentary
// invitation emails. Used when Payload.Template == TemplateInvitation (feature #149).
func renderInvitationEmailText(ticketNumber, recipientEmail string) string {
	return fmt.Sprintf(
		"You're invited!\n\nHello,\n\n"+
			"You have been issued a complimentary invitation ticket. "+
			"Please find the PDF attached to this email.\n\n"+
			"This ticket has been provided to you as a complimentary invitation — "+
			"no payment is required.\n\n"+
			"Ticket ID: %s\n"+
			"Delivered to: %s\n\n"+
			"ArenaSoldOut.com — automated invitation delivery\n",
		ticketNumber, recipientEmail,
	)
}

// renderTicketPDF tries the T-1 PDF renderer first (full QR + layout) and
// falls back to the legacy minimal PDF generator on any error so a missing
// font / IO issue does not block delivery.
//
// branding carries the EU-required header/footer text; logoBytes is the
// optional resolved org-logo image. It is the caller's responsibility
// (the worker handler) to apply the platform-logo fallback when the
// organisation has no logo_media_id. When logoBytes is empty the PDF
// header simply omits the image slot and prints the OrgName wordmark.
//
// posterBytes is the optional event/session poster, already fetched and
// validated by resolvePoster. Empty means the date/venue block spans the
// full page width — no placeholder, no reserved gutter.
func renderTicketPDF(ctx context.Context, ticketID uuid.UUID, p Payload, branding templates.Branding, logoBytes, posterBytes []byte) ([]byte, error) {
	t := buildPDFTicket(ticketID, p, branding, logoBytes, posterBytes)
	bytesOut, err := pdf.Render(ctx, t)
	if err == nil {
		return bytesOut, nil
	}
	// On any validation/render failure, keep delivery moving with the
	// legacy minimal PDF — the worker is not the right place to block on
	// a missing event name. It prints the same buyer-facing number as the
	// real layout, never the internal UUID.
	return renderMinimalPDF(pdf.DisplayNumber(p.TicketNumber, ticketID.String()), time.Now().UTC()), nil
}

// buildPDFTicket maps a resolved payload onto the PDF layout's input.
func buildPDFTicket(ticketID uuid.UUID, p Payload, branding templates.Branding, logoBytes, posterBytes []byte) pdf.Ticket {
	// NOTE: Payload.QRPayload is no longer passed through. The PDF's QR code
	// now carries the ticket's EAN-13 digits — the same value as the printed
	// barcode, and the only value entrance control can resolve. It used to
	// encode the ticket UUID, which nothing could scan into anything.
	dir := directions.Build(p.VenueLat, p.VenueLng, p.VenueAddress, p.VenueCity)
	t := pdf.Ticket{
		TicketID:               ticketID.String(),
		TicketNumber:           p.TicketNumber,
		OrderNumber:            p.OrderNumber,
		Locale:                 p.Locale,
		EventName:              defaultStr(p.EventName, "ArenaSoldOut.com Event"),
		SessionStart:           defaultTime(p.SessionStart),
		SessionTZ:              p.SessionTZ,
		DoorsOpenAt:            p.DoorsOpenAt,
		DirectionsGoogleURL:    dir.GoogleURL,
		DirectionsWazeURL:      dir.WazeURL,
		VenueName:              p.VenueName,
		VenueAddress:           p.VenueAddress,
		VenueCity:              p.VenueCity,
		TierName:               p.TierName,
		HolderName:             p.HolderName,
		SeatSector:             p.SeatSector,
		SeatRow:                p.SeatRow,
		SeatNumber:             p.SeatNumber,
		PriceMinor:             p.PriceMinor,
		Currency:               p.Currency,
		Invitation:             p.Template == TemplateInvitation,
		EAN13:                  p.EAN13,
		OrgLogo:                logoBytes,
		PosterImage:            posterBytes,
		OrgName:                branding.OrgName,
		AccentColor:            branding.Accent,
		OrganizerName:          p.PromoterName,
		OrgWebsiteURL:          branding.WebsiteURL,
		LegalName:              branding.LegalName,
		LegalAddressLine1:      branding.LegalAddressLine1,
		LegalAddressLine2:      branding.LegalAddressLine2,
		LegalAddressPostalCode: branding.LegalAddressPostalCode,
		LegalAddressCity:       branding.LegalAddressCity,
		LegalAddressCountry:    branding.LegalAddressCountry,
		ContactEmail:           branding.ContactEmail,
		ContactFormURL:         branding.ContactFormURL,
		RegistrationNumber:     branding.RegistrationNumber,
		TaxID:                  branding.TaxID,
		TaxIDScheme:            branding.TaxIDScheme,
	}
	return t
}

// resolveBrandingResult bundles the branding fields and the optional
// org-logo bytes resolved from the media adapter. The bytes are kept
// separate from templates.Branding because that struct is intentionally
// strings-only (every field is rendered verbatim into HTML / text
// bodies).
type resolveBrandingResult struct {
	Branding  templates.Branding
	LogoBytes []byte
}

// resolveBranding builds the templates.Branding value used to render
// both the email body and the PDF e-ticket for a single ticket.deliver
// job. Behaviour:
//
//   - When OrgLogoMediaID is set and the MediaResolver returns bytes +
//     URL, the email header uses the signed URL and the PDF embeds the
//     bytes.
//   - When OrgLogoMediaID is unset, OR the resolver returns
//     ErrLogoNotFound, the email header substitutes the platform logo
//     URL and the PDF simply skips the logo image slot (the wordmark
//     in drawHeader still prints the OrgName / "Arena E-Ticket").
//   - On a non-not-found resolver error (e.g. media-store outage), the
//     handler logs a warning and falls back to the platform logo URL
//     too — never blocks delivery on a media failure.
//   - An empty legal name falls back to the organization's display name
//     (the seller), and only an organization without any name to the
//     platform default, so the footer always names the seller. An
//     empty contact e-mail does NOT: no contact line is printed rather
//     than a placeholder address nobody reads.
//
// Returns a resolveBrandingResult carrying the branding strings and
// the optional org-logo bytes for PDF embedding.
func resolveBranding(ctx context.Context, m MediaResolver, p Payload, logger *slog.Logger) resolveBrandingResult {
	b := templates.Branding{
		OrgName:    defaultStr(p.OrgName, templates.PlatformOrgName),
		WebsiteURL: p.OrgWebsiteURL,
		// The seller is the organization: without a legal name its display
		// name stands in, never the platform's (spec 51 section 2).
		LegalName:              defaultStr(p.OrgLegalName, defaultStr(p.OrgName, templates.PlatformLegalName)),
		LegalAddressLine1:      p.OrgLegalAddressLine1,
		LegalAddressLine2:      p.OrgLegalAddressLine2,
		LegalAddressPostalCode: p.OrgLegalAddressPostal,
		LegalAddressCity:       p.OrgLegalAddressCity,
		LegalAddressCountry:    p.OrgLegalAddressCountry,
		ContactEmail:           strings.TrimSpace(p.OrgContactEmail),
		ContactFormURL:         strings.TrimSpace(p.ContactFormURL),
		RegistrationNumber:     strings.TrimSpace(p.OrgRegistrationNumber),
		TaxID:                  strings.TrimSpace(p.OrgTaxID),
		TaxIDScheme:            strings.TrimSpace(p.OrgTaxIDScheme),
	}
	b.LogoAlt = b.OrgName
	b.Accent = hexAccent(p.OrgAccentColor)

	logoID := strings.TrimSpace(p.OrgLogoMediaID)
	if logoID == "" || m == nil {
		// No org logo configured — substitute platform logo URL.
		b.LogoURL = templates.PlatformLogoURL
		return resolveBrandingResult{Branding: b}
	}

	logoBytes, signedURL, err := m.ResolveLogo(ctx, logoID)
	switch {
	case err == nil:
		b.LogoURL = signedURL
		return resolveBrandingResult{Branding: b, LogoBytes: logoBytes}
	case errors.Is(err, ErrLogoNotFound):
		// Org has a logo_media_id but the row vanished — fall back.
		if logger != nil {
			logger.Warn("delivery: org logo_media_id not found; using platform fallback",
				slog.String("logo_media_id", logoID),
			)
		}
		b.LogoURL = templates.PlatformLogoURL
	default:
		if logger != nil {
			logger.Warn("delivery: media resolver failed; using platform fallback",
				slog.String("logo_media_id", logoID),
				slog.String("error", err.Error()),
			)
		}
		b.LogoURL = templates.PlatformLogoURL
	}
	return resolveBrandingResult{Branding: b}
}

// defaultStr returns fallback when s is empty after trimming.
func defaultStr(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

// defaultTime returns now (UTC) when t is the zero value. The T-1 renderer
// refuses to print a ticket whose session timestamp is zero; this lets the
// worker still deliver something useful when the enqueuer omits the field.
func defaultTime(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now().UTC()
	}
	return t
}

// formatSessionForEmail produces the "YYYY-MM-DD HH:MM (zone)" string used
// in the email body. Empty input → empty string (the template's {{with}}
// guard then suppresses the row entirely).
func formatSessionForEmail(t time.Time, tz string) string {
	if t.IsZero() {
		return ""
	}
	loc := time.UTC
	zoneLabel := "UTC"
	if tz != "" {
		if l, err := time.LoadLocation(tz); err == nil {
			loc = l
			zoneLabel = tz
		}
	}
	// Human-facing email body rendered in the venue-local timezone;
	// allow:timeformat: deliberately not an RFC3339 API timestamp.
	return fmt.Sprintf("%s (%s)", t.In(loc).Format("2006-01-02 15:04"), zoneLabel)
}

// formatClockForEmail is the doors-open time as "HH:MM" on the venue's wall
// clock, or "" when there is none.
func formatClockForEmail(t *time.Time, tz string) string {
	if t == nil || t.IsZero() {
		return ""
	}
	loc := time.UTC
	if l, err := time.LoadLocation(tz); tz != "" && err == nil {
		loc = l
	}
	// allow:timeformat: human-facing wall-clock time in an e-mail body.
	return t.In(loc).Format("15:04")
}

// joinNonEmpty joins the non-empty arguments with sep.
func joinNonEmpty(sep string, parts ...string) string {
	kept := parts[:0]
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	out := ""
	for i, p := range kept {
		if i > 0 {
			out += sep
		}
		out += p
	}
	return out
}

// renderMinimalPDF generates a minimal valid PDF/1.4 document for the ticket.
// This is a lightweight alternative to loading the full credential generation
// code; the worker uses this when CredentialQueries is nil or when generating
// on-the-fly without a DB write.
func renderMinimalPDF(ticketNumber string, issuedAt time.Time) []byte {
	cs := fmt.Sprintf(
		"BT\n/F1 14 Tf\n72 720 Td\n(ArenaSoldOut.com Ticket) Tj\n"+
			"/F1 10 Tf\n0 -30 Td\n(Ticket ID: %s) Tj\n"+
			"0 -20 Td\n(Issued: %s) Tj\nET",
		ticketNumber,
		issuedAt.Format(time.RFC3339),
	)

	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")

	offsets := make([]int, 6)
	offsets[1] = buf.Len()
	buf.WriteString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n")
	offsets[2] = buf.Len()
	buf.WriteString("2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n")
	offsets[3] = buf.Len()
	buf.WriteString("3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792]\n" +
		"   /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>\nendobj\n")
	offsets[4] = buf.Len()
	fmt.Fprintf(&buf, "4 0 obj\n<< /Length %d >>\nstream\n%s\nendstream\nendobj\n",
		len(cs)+1, cs)
	offsets[5] = buf.Len()
	buf.WriteString("5 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n")

	xref := buf.Len()
	buf.WriteString("xref\n0 6\n0000000000 65535 f \n")
	for i := 1; i <= 5; i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size 6 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref)
	return buf.Bytes()
}
