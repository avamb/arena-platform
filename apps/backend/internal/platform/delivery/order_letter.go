// order_letter.go — ONE e-mail per order.
//
// Until 2026-10-07 every ticket of an order had its own delivery_jobs row, its
// own ticket.deliver worker job and its own e-mail, so a buyer of three seats
// got three letters. The sites the platform replaces (Lampyris, Vino&Co) send
// one letter with every PDF attached, and so does the ticket e-mail now: the
// first worker job of an order claims every eligible delivery job of that order
// and recipient in one statement (gen.ClaimPendingDeliveryJobsForOrder), builds
// all the PDFs, sends one message and marks all the jobs sent. The worker jobs
// of the other tickets find their delivery job already taken and end without
// sending.
//
// An invitation is NOT grouped (its letter describes one ticket), and a resend
// of a single ticket stays a single-ticket letter, because only that ticket's
// job is pending again.
package delivery

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery/pdf"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery/templates"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/emailstatus"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/withdrawal"
)

// withdrawalNoticeFor decides whether the ticket e-mail prints the sentence
// that tickets for an event on a specific date carry no right of withdrawal:
// only for a purchase letter (never an invitation or a complimentary order)
// of a seller in the EU/EEA. A failed lookup leaves the sentence out and is
// logged, the e-mail still goes out.
func withdrawalNoticeFor(
	ctx context.Context,
	opts HandlerOptions,
	logger *slog.Logger,
	ticketID uuid.UUID,
	kind string,
	complimentaryOrder bool,
) bool {
	if kind != templates.TemplateKindTicket || complimentaryOrder || opts.DeliveryJobQueries == nil {
		return false
	}
	c, err := opts.DeliveryJobQueries.GetTicketSellerCountries(ctx, ticketID)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			logger.Warn("delivery: seller country lookup failed; sending without the withdrawal notice",
				slog.String("ticket_id", ticketID.String()),
				slog.String("error", err.Error()),
			)
		}
		return false
	}
	return withdrawal.ForSeller(c.LegalAddressCountry, c.Country)
}

// letterMember is one ticket of the e-mail being built.
type letterMember struct {
	pickup   *templates.EventPickup
	ticketID uuid.UUID
	jobID    uuid.UUID
	p        Payload
	pdf      []byte
	number   string
}

// lockOrderLetter serializes ticket workers for the order (or a single
// orderless ticket) across the claim, rendering, and SMTP handoff.
func lockOrderLetter(ctx context.Context, pool *pgxpool.Pool, ticketID uuid.UUID) (func(), error) {
	var key int64
	if err := pool.QueryRow(ctx, `
		SELECT hashtextextended('ticket.deliver:' || COALESCE(
			(SELECT order_id FROM tickets WHERE id = $1), $1)::text, 0)`, ticketID).Scan(&key); err != nil {
		return nil, err
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	closeConn := func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), letterRecordTimeout)
		defer cancel()
		_ = conn.Hijack().Close(closeCtx)
	}
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", key); err != nil {
		closeConn()
		return nil, err
	}
	unlock := func() {
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), letterRecordTimeout)
		defer cancel()
		if _, err := conn.Exec(unlockCtx, "SELECT pg_advisory_unlock($1)", key); err != nil {
			closeConn()
			return
		}
		conn.Release()
	}
	return unlock, nil
}

// settleRecordedLetter handles a previous handoff of the current attempt.
// A relay acknowledgement or webhook permits the whole group to be marked
// sent. An unconfirmed letter remains eligible for another send.
// email_letters sets sent_at when the record is created, before handoff.
func settleRecordedLetter(ctx context.Context, q *gen.Queries, logger *slog.Logger, jobID uuid.UUID) (bool, error) {
	var letterID uuid.UUID
	var recipient string
	var ticketIDs []uuid.UUID
	err := q.DB().QueryRow(ctx, `
		SELECT l.id, l.recipient, ARRAY(
			SELECT member.ticket_id FROM delivery_jobs member
			WHERE member.email_letter_id = l.id AND member.status IN ('processing', 'sent')
			  AND l.sent_at >= COALESCE(member.processing_at, member.queued_at)
		)
		FROM delivery_jobs dj JOIN email_letters l ON l.id = dj.email_letter_id
		WHERE dj.id = $1 AND dj.status = 'processing'
		  AND l.status <> 'sending'
		  AND l.sent_at >= COALESCE(dj.processing_at, dj.queued_at)`, jobID).Scan(&letterID, &recipient, &ticketIDs)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// Keep the jobs recoverable until the reissue updates have committed.
	if err := afterReissueLetter(ctx, q, logger, ticketIDs, recipient, true); err != nil {
		return true, err
	}
	_, err = q.DB().Exec(ctx, `
		UPDATE delivery_jobs dj SET status = 'sent', sent_at = COALESCE(dj.sent_at, now()),
			attempts = dj.attempts + 1, last_error = NULL, updated_at = now()
		FROM email_letters l
		WHERE l.id = $1 AND dj.email_letter_id = l.id AND dj.status = 'processing'
		  AND l.sent_at >= COALESCE(dj.processing_at, dj.queued_at)`, letterID)
	return true, err
}

// failUnconfirmedLetter ends the jobs of a letter that an earlier run handed
// over in full without learning the relay's answer (its worker died): the
// letter may have gone out, so nobody sends it again. nil means there is no
// such letter and the job goes on.
func failUnconfirmedLetter(ctx context.Context, q *gen.Queries, logger *slog.Logger, jobID uuid.UUID) error {
	unconfirmed, err := emailstatus.TicketLetterUnconfirmed(ctx, q.DB(), jobID)
	if err != nil || !unconfirmed {
		return err
	}
	outcome := errStoppedWaiting()
	var recipient string
	var ticketIDs []uuid.UUID
	if err := q.DB().QueryRow(ctx, `
		WITH ended AS (
			UPDATE delivery_jobs dj SET status = 'failed', attempts = dj.attempts + 1, last_error = $2, updated_at = now()
			FROM   delivery_jobs own
			WHERE  own.id = $1 AND dj.email_letter_id = own.email_letter_id AND dj.status = 'processing'
			RETURNING dj.ticket_id
		)
		SELECT COALESCE((SELECT l.recipient FROM email_letters l JOIN delivery_jobs dj ON dj.email_letter_id = l.id WHERE dj.id = $1), ''),
		       ARRAY(SELECT ticket_id FROM ended)`, jobID, outcome.Error()).Scan(&recipient, &ticketIDs); err != nil {
		return fmt.Errorf("delivery: end the jobs of an unconfirmed letter: %w", err)
	}
	if err := afterReissueLetter(ctx, q, logger, ticketIDs, recipient, false); err != nil {
		logger.Error("delivery: reissue journal update failed after the letter", slog.String("error", err.Error()))
	}
	return outcome
}

// claimLetterMembers claims the eligible jobs for one e-mail, own job first.
func claimLetterMembers(
	ctx context.Context,
	q *gen.Queries,
	ticketID, jobID uuid.UUID,
	p Payload,
) ([]*letterMember, error) {
	claimed, err := q.ClaimPendingDeliveryJobsForOrder(ctx, ticketID)
	if err != nil {
		return nil, err
	}
	var members []*letterMember
	ownSeen := false
	for _, j := range claimed {
		m := &letterMember{ticketID: j.TicketID, jobID: j.ID}
		if j.TicketID == ticketID {
			ownSeen = true
			m.p = p
			members = append([]*letterMember{m}, members...) // own first
			continue
		}
		members = append(members, m)
	}
	if !ownSeen {
		// Defensive: the statement only claims anything on behalf of an eligible
		// own job. Hand back whatever came with it rather than strand it.
		releaseLetterMembers(ctx, q, toMembers(claimed), "own delivery job was not part of the claim", nil)
		return nil, nil
	}
	return members, nil
}

func toMembers(jobs []gen.DeliveryJobRow) []*letterMember {
	out := make([]*letterMember, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, &letterMember{ticketID: j.TicketID, jobID: j.ID})
	}
	return out
}

// releaseLetterMembers hands every claimed job back to 'pending' with the
// reason, so the worker's retry can claim the whole letter again. Best effort:
// a failure here is logged. The retry can reclaim an unconfirmed attempt.
func releaseLetterMembers(ctx context.Context, q *gen.Queries, members []*letterMember, reason string, logger *slog.Logger) {
	setLetterMembers(ctx, q, members, StatusPending, reason, logger)
}

// setLetterMembers writes one status with its reason on every claimed job.
func setLetterMembers(ctx context.Context, q *gen.Queries, members []*letterMember, status, reason string, logger *slog.Logger) {
	if q == nil {
		return
	}
	for _, m := range members {
		if m.jobID == uuid.Nil {
			continue
		}
		if _, err := q.UpdateDeliveryJobStatus(ctx, m.jobID, status, &reason); err != nil && logger != nil {
			logger.Error("delivery: could not release delivery_job",
				slog.String("status", status),
				slog.String("delivery_job_id", m.jobID.String()),
				slog.String("ticket_id", m.ticketID.String()),
				slog.String("error", err.Error()),
			)
		}
	}
}

// siblingPayload is the payload for another ticket of the same e-mail: the
// letter-level fields of p (template, language, organisation branding, sender)
// and none of its ticket-specific ones, which are resolved from the sibling's
// own rows.
func siblingPayload(p Payload, ticketID uuid.UUID) Payload {
	sp := p
	sp.TicketID = ticketID.String()
	sp.EventName = ""
	sp.SessionStart = time.Time{}
	sp.SessionTZ = ""
	sp.DoorsOpenAt = nil
	sp.VenueLat, sp.VenueLng = nil, nil
	sp.VenueName = ""
	sp.VenueAddress = ""
	sp.VenueCity = ""
	sp.TierName = ""
	sp.HolderName = ""
	sp.TicketNumber = ""
	sp.OrderNumber = ""
	sp.PriceMinor = nil
	sp.Currency = ""
	sp.PosterMediaID = ""
	sp.PromoterName = ""
	sp.SeatSector, sp.SeatRow, sp.SeatNumber = "", "", ""
	sp.QRPayload = ""
	sp.HumanCode = ""
	sp.EAN13 = ""
	return sp
}

// prepareLetterTicket resolves everything one ticket of the letter needs (its
// seat, EAN-13, presentation values) and its PDF, and stores the PDF and the
// buyer-facing number on the member. The PDF credential is read when it exists
// and created otherwise, exactly as the single-ticket path always did.
func prepareLetterTicket(
	ctx context.Context,
	opts HandlerOptions,
	logger *slog.Logger,
	m *letterMember,
	own bool,
	branding templates.Branding,
	logoBytes []byte,
	template Payload,
) error {
	if !own {
		m.p = siblingPayload(template, m.ticketID)
		if opts.TicketQueries != nil {
			t, err := opts.TicketQueries.GetTicketByID(ctx, m.ticketID)
			switch {
			case err == nil:
				if t.SeatSector != nil {
					m.p.SeatSector = *t.SeatSector
				}
				if t.SeatRow != nil {
					m.p.SeatRow = *t.SeatRow
				}
				if t.SeatNumber != nil {
					m.p.SeatNumber = *t.SeatNumber
				}
			case !errors.Is(err, pgx.ErrNoRows):
				return fmt.Errorf("delivery: get ticket %s: %w", m.ticketID, err)
			}
		}
	}
	p := &m.p
	if own && p.Template != TemplateInvitation && opts.DeliveryJobQueries != nil && m.jobID != uuid.Nil {
		pickup, err := loadEventPickup(ctx, opts.DeliveryJobQueries, m.jobID)
		if err != nil {
			return fmt.Errorf("delivery: load event pickup: %w", err)
		}
		m.pickup = pickup
	}

	// EAN-13 (feature #503): best effort, never fatal.
	if p.EAN13 == "" && opts.CredentialQueries != nil {
		eanCred, eanErr := opts.CredentialQueries.GetCredentialByTicketID(ctx, m.ticketID, "ean13")
		if eanErr != nil {
			if !errors.Is(eanErr, pgx.ErrNoRows) {
				logger.Warn("delivery: get ean13 credential failed; rendering pdf without it",
					slog.String("ticket_id", m.ticketID.String()),
					slog.String("error", eanErr.Error()),
				)
			}
		} else {
			p.EAN13 = eanCred.Payload
		}
	}

	if opts.TicketQueries != nil {
		resolvePresentation(ctx, opts.TicketQueries, m.ticketID, p, logger)
	}

	pdfBytes, err := ticketPDFBytes(ctx, opts, logger, m.ticketID, *p, branding, logoBytes)
	if err != nil {
		return err
	}
	m.pdf = pdfBytes
	m.number = pdf.DisplayNumber(p.TicketNumber, m.ticketID.String())
	return nil
}

// sortLetterMembers puts the tickets in number order, so the list and the
// attachments read 253, 254, 255 whatever order the database answered in.
func sortLetterMembers(members []*letterMember) {
	sort.SliceStable(members, func(i, j int) bool {
		a, aErr := strconv.ParseInt(members[i].p.TicketNumber, 10, 64)
		b, bErr := strconv.ParseInt(members[j].p.TicketNumber, 10, 64)
		if aErr == nil && bErr == nil {
			return a < b
		}
		return members[i].number < members[j].number
	})
}

// ticketLines turns the members into the e-mail's ticket list. withPrice adds
// each ticket's own price; the ticket e-mail leaves it off when it prints the
// payment block, which already says what was paid.
func ticketLines(members []*letterMember, locale string, withPrice bool) []templates.TicketLine {
	lines := make([]templates.TicketLine, 0, len(members))
	for _, m := range members {
		l := templates.TicketLine{
			Pickup: m.pickup,
			Number: m.number,
			Tier:   m.p.TierName,
			Seat:   templates.FormatSeat(locale, m.p.SeatSector, m.p.SeatRow, m.p.SeatNumber),
		}
		if withPrice && m.p.PriceMinor != nil && *m.p.PriceMinor > 0 {
			l.Price = formatMoney(*m.p.PriceMinor, m.p.Currency)
		}
		lines = append(lines, l)
	}
	return lines
}

// formatMoney prints minor units as "25.25 EUR". The platform stores every
// amount in hundredths of the currency.
func formatMoney(minor int64, currency string) string {
	sign := ""
	if minor < 0 {
		sign, minor = "-", -minor
	}
	out := fmt.Sprintf("%s%d.%02d", sign, minor/100, minor%100)
	if c := strings.TrimSpace(currency); c != "" {
		out += " " + strings.ToUpper(c)
	}
	return out
}

// buildPaymentData makes the e-mail's "Payment" block from the purchase's
// money, or returns nil when there is nothing honest to show: no order, a free
// order without paid goods, a complimentary order, an order that is not paid, or a letter that does not
// carry every ticket of the order (a resend of one ticket must not print the
// whole order's total next to a single seat).
//
// The breakdown rows are printed only when they add up to the total; if they
// do not (tax or provider fee the platform never explained to the buyer) the
// block shows the order number, the time and the total alone.
func buildPaymentData(s gen.DeliveryPaymentSummary, tz string, ticketsInLetter int) *templates.PaymentData {
	if s.OrderNumber == nil || *s.OrderNumber <= 0 {
		return nil
	}
	if s.OrderStatus == nil || *s.OrderStatus != "paid" {
		return nil
	}
	if s.OrderSource != nil && *s.OrderSource == "complimentary" {
		return nil
	}
	// Free tickets with paid goods still get the block: the goods were charged
	// (addGoodsToPayment drops it when they cannot be shown).
	if s.Total < 0 || (s.Total == 0 && !s.HasPaidGoods) || int64(ticketsInLetter) != s.TicketCount {
		return nil
	}
	d := &templates.PaymentData{
		OrderNumber: strconv.FormatInt(*s.OrderNumber, 10),
		Total:       formatMoney(s.Total, s.Currency),
	}
	if s.PaidAt != nil {
		d.PaidAt = formatSessionForEmail(*s.PaidAt, tz)
	}
	if s.Subtotal-s.Discount+s.PlatformFee == s.Total {
		d.Subtotal = formatMoney(s.Subtotal, s.Currency)
		if s.Discount > 0 {
			d.Discount = formatMoney(s.Discount, s.Currency)
		}
		if s.PlatformFee > 0 {
			d.ServiceFee = formatMoney(s.PlatformFee, s.Currency)
		}
	}
	return d
}

// addGoodsToPayment adds the shop order bought with the tickets to the
// "Payment" block. When charged goods cannot be shown (e.g. late payment
// awaiting stock review), omit the block to avoid a ticket-only paid total.
func addGoodsToPayment(d *templates.PaymentData, s gen.DeliveryPaymentSummary, pickup *templates.EventPickup) *templates.PaymentData {
	if d == nil || pickup == nil || pickup.TotalMinor <= 0 ||
		!strings.EqualFold(strings.TrimSpace(pickup.Currency), strings.TrimSpace(s.Currency)) {
		if s.HasPaidGoods {
			return nil
		}
		return d
	}
	d.Goods = formatMoney(pickup.TotalMinor, s.Currency)
	d.Total = formatMoney(s.Total+pickup.TotalMinor, s.Currency)
	return d
}

// ticketLinesFor is the ticket list of the letter: every ticket for a ticket
// e-mail, and for an invitation letter that carries several (a single one is
// described in the template's own words). An invitation never prints a price.
func ticketLinesFor(kind string, members []*letterMember, locale string, withPrice bool) []templates.TicketLine {
	switch kind {
	case templates.TemplateKindTicket:
		return ticketLines(members, locale, withPrice)
	case templates.TemplateKindInvitation:
		return ticketLines(members, locale, false)
	}
	return nil
}

// ticketPDFBytes returns the PDF of one ticket: the stored credential when
// there is one, otherwise a fresh render that is stored for next time. Without
// a credential store it renders on the fly. A failed render is an error: the
// letter is not sent without its PDF.
func ticketPDFBytes(
	ctx context.Context,
	opts HandlerOptions,
	logger *slog.Logger,
	ticketID uuid.UUID,
	p Payload,
	branding templates.Branding,
	logoBytes []byte,
) ([]byte, error) {
	if opts.CredentialQueries == nil {
		// No credential store — render on the fly so we still attach a PDF.
		poster := resolvePoster(ctx, opts.Media, p.PosterMediaID, logger)
		pdfPayload, prErr := renderTicketPDF(ctx, logger, ticketID, p, branding, logoBytes, poster)
		if prErr != nil {
			return nil, fmt.Errorf("delivery: render pdf for ticket %s: %w", ticketID, prErr)
		}
		return pdfPayload, nil
	}

	cred, credErr := opts.CredentialQueries.GetCredentialByTicketID(ctx, ticketID, "pdf")
	if credErr == nil && cred.RevokedAt != nil {
		// A revoked PDF carries a barcode that no longer admits (spec 63, R-1):
		// it is never attached again. The ticket is drawn afresh with its
		// current EAN-13; only an active ticket gets the fresh PDF stored (the
		// upsert clears the revocation), so a letter about a cancelled ticket
		// never revives its PDF on the public routes.
		return freshTicketPDF(ctx, opts, logger, ticketID, p, branding, logoBytes)
	}
	if credErr != nil || isBareSheet(cred.Payload) {
		if credErr != nil && !errors.Is(credErr, pgx.ErrNoRows) {
			return nil, fmt.Errorf("delivery: get pdf credential for ticket %s: %w", ticketID, credErr)
		}
		// Generate and store a new PDF credential. The poster bytes are
		// fetched only on this path, so a ticket whose credential already
		// exists costs the media store nothing; a poster that is missing, too
		// large, slow or not a drawable image yields nil and the page simply
		// has no poster column (see resolvePoster).
		poster := resolvePoster(ctx, opts.Media, p.PosterMediaID, logger)
		pdfPayload, prErr := renderTicketPDF(ctx, logger, ticketID, p, branding, logoBytes, poster)
		if prErr != nil {
			return nil, fmt.Errorf("delivery: render pdf for ticket %s: %w", ticketID, prErr)
		}
		encoded := base64.StdEncoding.EncodeToString(pdfPayload)
		cred, credErr = opts.CredentialQueries.InsertTicketCredential(ctx, ticketID, "pdf", encoded)
		if credErr != nil {
			return nil, fmt.Errorf("delivery: insert pdf credential for ticket %s: %w", ticketID, credErr)
		}
	}
	pdfBytes, decErr := base64.StdEncoding.DecodeString(cred.Payload)
	if decErr != nil {
		return nil, fmt.Errorf("delivery: decode pdf payload for ticket %s: %w", ticketID, decErr)
	}
	return pdfBytes, nil
}

// isBareSheet reports a stored text-only substitute page written by an earlier
// version: it has no codes, so it counts as no PDF at all.
func isBareSheet(encoded string) bool {
	if len(encoded) > 4096 {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	// Only the text sheets use the built-in font; the ticket embeds its own.
	return err == nil && bytes.Contains(raw, []byte("/BaseFont /Helvetica"))
}

// freshTicketPDF renders the ticket again in place of a revoked PDF
// credential and stores the render only when the ticket is active.
func freshTicketPDF(
	ctx context.Context,
	opts HandlerOptions,
	logger *slog.Logger,
	ticketID uuid.UUID,
	p Payload,
	branding templates.Branding,
	logoBytes []byte,
) ([]byte, error) {
	poster := resolvePoster(ctx, opts.Media, p.PosterMediaID, logger)
	pdfPayload, err := renderTicketPDF(ctx, logger, ticketID, p, branding, logoBytes, poster)
	if err != nil {
		return nil, fmt.Errorf("delivery: render pdf for ticket %s: %w", ticketID, err)
	}
	if opts.TicketQueries == nil {
		return pdfPayload, nil
	}
	t, err := opts.TicketQueries.GetTicketByID(ctx, ticketID)
	if err != nil {
		return nil, fmt.Errorf("delivery: get ticket %s: %w", ticketID, err)
	}
	if t.Status == "active" {
		encoded := base64.StdEncoding.EncodeToString(pdfPayload)
		if _, err := opts.CredentialQueries.InsertTicketCredential(ctx, ticketID, "pdf", encoded); err != nil {
			return nil, fmt.Errorf("delivery: store pdf credential for ticket %s: %w", ticketID, err)
		}
	}
	return pdfPayload, nil
}
