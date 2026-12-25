// delivery_enqueue.go — post-issuance delivery job enqueueing (feature #141, #149).
//
// IssueTicketsForCheckout queues the letters of the tickets it mints inside
// its own transaction (enqueueDeliveryJobsTx, task 23): a delivery_jobs row
// and a worker_jobs row (type "ticket.deliver") per ticket, and a failure
// rolls the issuance back so the worker's retry issues tickets and letters
// together. EnqueueDeliveryJobs is the best-effort variant for callers
// outside the issuance: errors are logged and the ticket skipped.
//
// EnqueueComplimentaryDeliveryJobs (feature #149) works the same way but for
// complimentary (invitation) tickets. It sets Template="invitation" in the
// worker job payload so the delivery handler uses the invitation email template.
//
// Dependencies (no-op when absent):
//   - h.deliveryJobQueries — delivery_jobs DB access
//   - h.workerPool         — worker_jobs INSERT
package htickets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// buyerLocaleCache memoises checkout-session → buyer locale lookups for one
// enqueue batch. Every ticket of a purchase shares its checkout session, so
// this turns one query per TICKET into one per PURCHASE.
type buyerLocaleCache map[uuid.UUID]string

// BuyerLocaleFor returns the language the buyer checked out in, or "" when
// the purchase never stated one.
//
// "" is the normal answer for anything sold through the Bil24 gateway, and
// for every ticket issued before migration 0105 — the renderer then falls
// back to English, exactly as it always did. A lookup failure degrades to ""
// as well: the wrong language on an e-mail is a cosmetic miss, refusing to
// send the ticket is not.
func (h *Handler) BuyerLocaleFor(ctx context.Context, cache buyerLocaleCache, checkoutSessionID uuid.UUID) string {
	return h.buyerLocaleWith(ctx, h.deliveryJobQueries, cache, checkoutSessionID)
}

// buyerLocaleWith is BuyerLocaleFor on the given queries, so the issuance
// transaction can read through itself instead of a pool-bound connection.
func (h *Handler) buyerLocaleWith(ctx context.Context, dq *gen.Queries, cache buyerLocaleCache, checkoutSessionID uuid.UUID) string {
	if dq == nil || checkoutSessionID == uuid.Nil {
		return ""
	}
	if cache != nil {
		if cached, ok := cache[checkoutSessionID]; ok {
			return cached
		}
	}
	locale := ""
	cs, err := dq.GetCheckoutSessionByID(ctx, checkoutSessionID)
	switch {
	case err != nil:
		h.logger.Warn("delivery: buyer locale lookup failed; falling back to the default language",
			slog.String("checkout_session_id", checkoutSessionID.String()),
			slog.String("error", err.Error()),
		)
	case cs.BuyerLocale != nil:
		locale = *cs.BuyerLocale
	}
	if cache != nil {
		cache[checkoutSessionID] = locale
	}
	return locale
}

// BuyerLocaleForTicket is the by-ticket variant, for the delivery paths that
// hold a ticket id but not its checkout session — the complimentary enqueue
// (gen.ComplimentaryTicketRow does not carry one) and the admin resend.
//
// Degrades to "" on any failure, for the same reason as BuyerLocaleFor: the
// wrong language is a cosmetic miss, a ticket that never leaves is not.
func (h *Handler) BuyerLocaleForTicket(ctx context.Context, ticketID uuid.UUID) string {
	if h.deliveryJobQueries == nil || ticketID == uuid.Nil {
		return ""
	}
	locale, err := h.deliveryJobQueries.GetCheckoutBuyerLocaleByTicketID(ctx, ticketID)
	if err != nil {
		h.logger.Warn("delivery: buyer locale lookup by ticket failed; falling back to the default language",
			slog.String("ticket_id", ticketID.String()),
			slog.String("error", err.Error()),
		)
		return ""
	}
	if locale == nil {
		return ""
	}
	return *locale
}

// EnqueueDeliveryJobs creates one delivery_jobs row and one ticket.deliver
// worker_jobs row for each ticket in the slice.
//
// Best-effort: an error is logged and the ticket skipped. Ticket issuance
// does NOT use this any more (it queues the letters in its own transaction,
// enqueueDeliveryJobsTx); this stays for callers outside the issuance.
//
// Idempotent per ticket: the delivery_jobs INSERT will be skipped or
// produce a duplicate row if the caller retries — the idempotency of the
// delivery pipeline is enforced at the worker handler level
// (see delivery.NewHandler).
func (h *Handler) EnqueueDeliveryJobs(ctx context.Context, tickets []gen.TicketRow) {
	if h.deliveryJobQueries == nil || h.workerPool == nil {
		return
	}
	_ = h.enqueueDeliveryJobs(ctx, h.deliveryJobQueries, h.workerPool, tickets, false)
}

// enqueueDeliveryJobsTx queues the letters of freshly issued tickets inside
// the issuance transaction tx (task 23). Any failure is returned, so the
// caller rolls the issuance back and the worker's retry issues the tickets
// again together with their letters: a ticket never exists without its
// letter, and a retry never queues a second one.
func (h *Handler) enqueueDeliveryJobsTx(ctx context.Context, tx pgx.Tx, tickets []gen.TicketRow) error {
	if h.deliveryJobQueries == nil || h.workerPool == nil {
		return nil
	}
	return h.enqueueDeliveryJobs(ctx, h.deliveryJobQueries.WithTx(tx), tx, tickets, true)
}

// rowQuerier is the QueryRow of a pool or a transaction.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// enqueueDeliveryJobs writes the letters through dq and db. strict returns
// the first error; otherwise errors are logged and the ticket skipped.
func (h *Handler) enqueueDeliveryJobs(ctx context.Context, dq *gen.Queries, db rowQuerier, tickets []gen.TicketRow, strict bool) error {
	// Every ticket of one purchase shares its checkout session, so the
	// buyer-locale lookup happens once per purchase, not once per ticket.
	localeCache := buyerLocaleCache{}

	orderCache := invitationDeliveryCache{}

	for _, t := range tickets {
		ticketID := t.ID

		// A staff invitation (a complimentary order) goes out with the
		// invitation template to the address its delivery mode names, or not
		// at all (spec 46, section 3.4). Every other order is unchanged.
		route := h.deliveryRouteFor(ctx, dq, orderCache, t.CheckoutSessionID)
		if route.skip {
			h.logger.Info("delivery: invitation is pdf_only; no letter queued",
				slog.String("ticket_id", ticketID.String()),
			)
			continue
		}
		recipient := t.HolderEmail
		if route.recipient != "" {
			recipient = &route.recipient
		}

		// Insert delivery_jobs row (recipient_email = ticket.holder_email or nil).
		dj, err := dq.InsertDeliveryJob(ctx, ticketID, recipient)
		if err != nil {
			if strict {
				return fmt.Errorf("delivery: insert delivery_job for ticket %s: %w", ticketID, err)
			}
			h.logger.Warn("delivery: insert delivery_job failed",
				slog.String("ticket_id", ticketID.String()),
				slog.String("error", err.Error()),
			)
			continue
		}

		// Build the worker job payload. SEAT-C3 (feature #311): copy the
		// denormalized seat coordinates into the payload so the delivery
		// worker can render Sector / Row / Seat into the PDF and email
		// without re-joining session_seats at delivery time.
		// The buyer's own language (migration 0105). Empty means "not
		// stated" — a gateway sale, or a ticket issued before the widget
		// started sending it — and the renderer falls back to English.
		p := delivery.Payload{
			TicketID: ticketID.String(),
			Locale:   h.buyerLocaleWith(ctx, dq, localeCache, t.CheckoutSessionID),
			Template: route.template,
		}
		if t.SeatSector != nil {
			p.SeatSector = *t.SeatSector
		}
		if t.SeatRow != nil {
			p.SeatRow = *t.SeatRow
		}
		if t.SeatNumber != nil {
			p.SeatNumber = *t.SeatNumber
		}

		// AB-45: populate org branding fields from the owning organization
		// so the delivery worker renders branded emails and PDFs without
		// re-joining at send time. Best-effort: branding failure must not
		// block ticket delivery.
		if dq != nil {
			if branding, bErr := dq.GetOrgBrandingByTicketID(ctx, ticketID); bErr == nil {
				p.OrgName = branding.Name
				if branding.WebsiteURL != nil {
					p.OrgWebsiteURL = *branding.WebsiteURL
				}
				if branding.LegalName != nil {
					p.OrgLegalName = *branding.LegalName
				}
				if branding.LegalAddressLine1 != nil {
					p.OrgLegalAddressLine1 = *branding.LegalAddressLine1
				}
				if branding.LegalAddressLine2 != nil {
					p.OrgLegalAddressLine2 = *branding.LegalAddressLine2
				}
				if branding.LegalAddressPostalCode != nil {
					p.OrgLegalAddressPostal = *branding.LegalAddressPostalCode
				}
				if branding.LegalAddressCity != nil {
					p.OrgLegalAddressCity = *branding.LegalAddressCity
				}
				if branding.LegalAddressCountry != nil {
					p.OrgLegalAddressCountry = *branding.LegalAddressCountry
				}
				if branding.ContactEmail != nil {
					p.OrgContactEmail = *branding.ContactEmail
				}
				if branding.RegistrationNumber != nil {
					p.OrgRegistrationNumber = *branding.RegistrationNumber
				}
				if branding.TaxID != nil {
					p.OrgTaxID = *branding.TaxID
				}
				if branding.TaxIDScheme != nil {
					p.OrgTaxIDScheme = *branding.TaxIDScheme
				}
				if branding.LogoMediaID != nil {
					p.OrgLogoMediaID = branding.LogoMediaID.String()
				}
				if branding.SenderEmail != nil {
					p.SenderEmail = *branding.SenderEmail
				}
				p.SenderVerificationStatus = branding.SenderVerificationStatus
			} else {
				h.logger.Warn("delivery: org branding lookup failed — using platform defaults",
					slog.String("ticket_id", ticketID.String()),
					slog.String("error", bErr.Error()),
				)
			}
		}

		body, jsonErr := json.Marshal(p)
		if jsonErr != nil {
			if strict {
				return fmt.Errorf("delivery: marshal payload for ticket %s: %w", ticketID, jsonErr)
			}
			h.logger.Warn("delivery: marshal payload failed",
				slog.String("ticket_id", ticketID.String()),
				slog.String("error", jsonErr.Error()),
			)
			continue
		}

		// Enqueue the ticket.deliver worker job.
		const insertJobSQL = `
			INSERT INTO worker_jobs (job_type, payload, max_attempts, status, scheduled_at)
			VALUES ($1, $2::jsonb, $3, 'pending', now())
			RETURNING id::text`
		var jobID string
		if qErr := db.QueryRow(ctx, insertJobSQL,
			delivery.JobType, body, worker.LetterMaxAttempts,
		).Scan(&jobID); qErr != nil {
			if strict {
				return fmt.Errorf("delivery: enqueue worker_job for ticket %s: %w", ticketID, qErr)
			}
			h.logger.Warn("delivery: enqueue worker_job failed",
				slog.String("ticket_id", ticketID.String()),
				slog.String("error", qErr.Error()),
			)
			continue
		}

		h.logger.Info("delivery: job enqueued",
			slog.String("ticket_id", ticketID.String()),
			slog.String("delivery_job_id", dj.ID.String()),
			slog.String("worker_job_id", jobID),
		)
	}
	return nil
}

// EnqueueComplimentaryDeliveryJobs creates one delivery_jobs row and one
// ticket.deliver worker_jobs row (with template="invitation") for each
// complimentary ticket in the slice. (feature #149)
//
// The invitation template flag causes the delivery handler to send an
// invitation-style email rather than the standard ticket delivery email.
//
// Best-effort: individual errors are logged and skipped so delivery issues
// never roll back a committed complimentary issuance.
func (h *Handler) EnqueueComplimentaryDeliveryJobs(ctx context.Context, tickets []gen.ComplimentaryTicketRow) {
	if h.deliveryJobQueries == nil || h.workerPool == nil {
		return
	}

	for _, t := range tickets {
		ticketID := t.ID

		// Insert delivery_jobs row.
		dj, err := h.deliveryJobQueries.InsertDeliveryJob(ctx, ticketID, t.HolderEmail)
		if err != nil {
			h.logger.Warn("complimentary delivery: insert delivery_job failed",
				slog.String("ticket_id", ticketID.String()),
				slog.String("error", err.Error()),
			)
			continue
		}

		// Build the worker job payload with invitation template flag.
		p := delivery.Payload{
			TicketID: ticketID.String(),
			Template: delivery.TemplateInvitation,
			// gen.ComplimentaryTicketRow carries no checkout session, so
			// this resolves by ticket instead. An invitation issued by an
			// operator usually has no buyer locale at all and stays English.
			Locale: h.BuyerLocaleForTicket(ctx, ticketID),
		}
		body, jsonErr := json.Marshal(p)
		if jsonErr != nil {
			h.logger.Warn("complimentary delivery: marshal payload failed",
				slog.String("ticket_id", ticketID.String()),
				slog.String("error", jsonErr.Error()),
			)
			continue
		}

		// Enqueue the ticket.deliver worker job.
		const insertJobSQL = `
			INSERT INTO worker_jobs (job_type, payload, max_attempts, status, scheduled_at)
			VALUES ($1, $2::jsonb, $3, 'pending', now())
			RETURNING id::text`
		var jobID string
		if qErr := h.workerPool.QueryRow(ctx, insertJobSQL,
			delivery.JobType, body, worker.LetterMaxAttempts,
		).Scan(&jobID); qErr != nil {
			h.logger.Warn("complimentary delivery: enqueue worker_job failed",
				slog.String("ticket_id", ticketID.String()),
				slog.String("error", qErr.Error()),
			)
			continue
		}

		h.logger.Info("complimentary delivery: invitation job enqueued",
			slog.String("ticket_id", ticketID.String()),
			slog.String("delivery_job_id", dj.ID.String()),
			slog.String("worker_job_id", jobID),
			slog.String("template", delivery.TemplateInvitation),
		)
	}
}

// invitationDeliveryCache memoises checkout-session -> delivery route for one
// enqueue batch (every ticket of a purchase shares its checkout session).
type invitationDeliveryCache map[uuid.UUID]deliveryRoute

// deliveryRoute says how the first letter of a checkout's tickets goes out.
type deliveryRoute struct {
	// template is the Payload.Template ("" = the ticket template).
	template string
	// recipient overrides the ticket holder's address when non-empty.
	recipient string
	// skip means no letter at all (a pdf_only invitation, or a my_email one
	// whose issuer has no address).
	skip bool
}

// deliveryRouteFor decides the template and the recipient of a checkout's
// first letter from its order: a complimentary order uses the invitation
// template (orders.source), and a staff invitation also honours its delivery
// mode (orders.metadata.invitation.delivery): guest_email -> the guest,
// my_email -> the issuer, pdf_only -> nobody. A failed lookup degrades to the
// ordinary ticket letter, as every other best-effort lookup here does.
func (h *Handler) deliveryRouteFor(ctx context.Context, dq *gen.Queries, cache invitationDeliveryCache, checkoutSessionID uuid.UUID) deliveryRoute {
	if checkoutSessionID == uuid.Nil || dq == nil {
		return deliveryRoute{}
	}
	if r, ok := cache[checkoutSessionID]; ok {
		return r
	}
	var route deliveryRoute
	info, err := dq.GetInvitationDeliveryByCheckoutSession(ctx, checkoutSessionID)
	switch {
	case err != nil:
		if !errors.Is(err, pgx.ErrNoRows) {
			h.logger.Warn("delivery: order lookup failed; using the ticket letter",
				slog.String("checkout_session_id", checkoutSessionID.String()),
				slog.String("error", err.Error()),
			)
		}
	default:
		route = routeForOrder(info)
	}
	cache[checkoutSessionID] = route
	return route
}

// routeForOrder is the route of an order by its source: only a complimentary
// order leaves the ordinary ticket letter.
func routeForOrder(info gen.InvitationDeliveryRow) deliveryRoute {
	if info.Source == "complimentary" {
		return invitationRoute(info)
	}
	return deliveryRoute{}
}

// invitationRoute maps the delivery facts of a complimentary order onto its
// route.
func invitationRoute(info gen.InvitationDeliveryRow) deliveryRoute {
	route := deliveryRoute{template: delivery.TemplateInvitation}
	switch info.Delivery {
	case "pdf_only":
		route.skip = true
	case "my_email":
		route.recipient = info.IssuerEmail
		route.skip = info.IssuerEmail == ""
	default:
		// guest_email, and a complimentary order issued another way (the
		// gateway's invitations carry no delivery mode): the holder's address
		// the ticket already carries.
	}
	return route
}
