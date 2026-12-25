// letter_status.go — every buyer letter the delivery jobs send is recorded
// in email_letters (internal/platform/emailstatus) so the organizer can see
// whether it was delivered, opened or bounced.
//
// The letter row is written BEFORE the relay sees the message (its id goes
// into the X-Mailin-custom header, which Brevo echoes on every webhook
// event), marked sent with the relay's message id once accepted, and deleted
// when the send returns an error and the letter is still unconfirmed. The one
// exception is an unknown outcome (email.OutcomeUnknownError: the relay has the
// whole message and never answered): the record stays, and neither this job nor
// a later run of it sends the letter again.
// Ticket delivery requires the record before handoff.
package delivery

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/email"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery/pdf"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery/templates"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/emailstatus"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// letterRecordTimeout bounds each bookkeeping statement around a send.
const letterRecordTimeout = 5 * time.Second

// acceptedRetryDelay separates the two attempts to record an accepted letter.
const acceptedRetryDelay = 500 * time.Millisecond

// sendRecorded sends msg through sender and records it as letter l. db may
// be nil (no recording). jobIDs are the delivery_jobs rows the letter
// carries; they are linked just before the relay can accept it. The subject,
// the body hash and the attachment hashes are taken from msg itself, so the
// stored record is exactly what went out (dispute evidence).
func sendRecorded(ctx context.Context, sender email.Sender, db emailstatus.DB, logger *slog.Logger,
	l emailstatus.NewLetter, msg email.Message, jobIDs []uuid.UUID) error {
	l.Subject = msg.Subject
	l.FromAddress = msg.From
	if h, ok := sender.(interface{ HeaderFromFor(email.Message) string }); ok {
		l.FromAddress = h.HeaderFromFor(msg) // exactly the header the buyer saw
	} else {
		if l.FromAddress == "" {
			if d, ok := sender.(interface{ DefaultFrom() string }); ok {
				l.FromAddress = d.DefaultFrom()
			}
		}
		if l.FromAddress != "" && msg.FromName != "" {
			l.FromAddress = email.HeaderFrom(l.FromAddress, msg.FromName) // what the buyer saw
		}
	}
	l.ReplyTo = msg.ReplyTo
	l.BodySHA256 = emailstatus.BodyDigest(msg.HTMLBody, msg.TextBody)
	l.Attachments = nil
	for _, a := range msg.Attachments {
		l.Attachments = append(l.Attachments, emailstatus.AttachmentDigest{
			Filename: a.Filename, Bytes: len(a.Data), SHA256: emailstatus.FileDigest(a.Data),
		})
	}
	if db != nil && len(jobIDs) == 0 {
		// A job that runs again after its worker died must not repeat a letter
		// the relay already has. Ticket letters are found through their
		// delivery jobs instead (settleRecordedLetter).
		jobID := worker.JobIDFromContext(ctx)
		if attempt, _, ok := worker.AttemptFromContext(ctx); ok && jobID != "" {
			earlier, err := emailstatus.EarlierHandoff(ctx, db, jobID, attempt)
			if err != nil {
				return err
			}
			switch earlier {
			case emailstatus.HandoffAccepted:
				logger.Info("delivery: an earlier run of this job already sent the letter", slog.String("kind", l.Kind))
				return nil
			case emailstatus.HandoffUnconfirmed:
				return errStoppedWaiting()
			}
			l.ID = emailstatus.JobLetterID(jobID, attempt)
		}
	}
	var letterID uuid.UUID
	if len(jobIDs) > 0 && (db == nil || l.OrgID == uuid.Nil || l.Recipient == "") {
		return errors.New("delivery: missing context for ticket letter record")
	}
	if db != nil && l.OrgID != uuid.Nil && l.Recipient != "" {
		bctx, cancel := context.WithTimeout(ctx, letterRecordTimeout)
		id, err := emailstatus.Begin(bctx, db, l)
		cancel()
		if err != nil {
			if len(jobIDs) > 0 {
				return err
			}
			logger.Warn("delivery: could not record the letter; sending without a delivery status",
				slog.String("kind", l.Kind), slog.String("error", err.Error()))
		} else {
			letterID = id
			msg.TrackingID = emailstatus.TrackingID(id)
		}
	}

	var receipt email.Receipt
	var err error
	switch {
	case letterID == uuid.Nil:
		receipt, err = email.SendWithReceipt(ctx, sender, msg)
	case len(jobIDs) == 0:
		receipt, err = email.SendWithReceiptBeforeHandoff(ctx, sender, msg, func() error {
			hctx, cancel := context.WithTimeout(ctx, letterRecordTimeout)
			defer cancel()
			if err := emailstatus.MarkHandedOver(hctx, db, letterID); err != nil {
				logger.Warn("delivery: could not record the hand-over", slog.String("kind", l.Kind), slog.String("error", err.Error()))
			}
			return nil
		})
	default:
		receipt, err = email.SendWithReceiptBeforeHandoff(ctx, sender, msg, func() error {
			hctx, cancel := context.WithTimeout(ctx, letterRecordTimeout)
			defer cancel()
			tag, err := db.Exec(hctx, `UPDATE delivery_jobs SET email_letter_id = $1
				WHERE id = ANY($2) AND status = 'processing'`, letterID, jobIDs)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != int64(len(jobIDs)) {
				return fmt.Errorf("delivery: linked %d of %d jobs to letter %s", tag.RowsAffected(), len(jobIDs), letterID)
			}
			return emailstatus.MarkHandedOver(hctx, db, letterID)
		})
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), letterRecordTimeout)
	defer cancel()
	if err != nil {
		if letterID != uuid.Nil && !email.IsOutcomeUnknown(err) {
			if aerr := emailstatus.Abandon(rctx, db, letterID); aerr != nil {
				logger.Warn("delivery: could not drop the unsent letter", slog.String("error", aerr.Error()))
			}
		}
		return err
	}
	if letterID != uuid.Nil {
		aerr := emailstatus.Accepted(rctx, db, letterID, receipt.MessageID, jobIDs)
		if aerr != nil {
			// One more try: the letter is out, and the record is evidence.
			// If this fails too, the stale-letter sweep still settles the
			// letter as sent from its delivery job or notice.
			time.Sleep(acceptedRetryDelay)
			aerr = emailstatus.Accepted(rctx, db, letterID, receipt.MessageID, jobIDs)
		}
		if aerr != nil {
			logger.Warn("delivery: could not mark the letter sent",
				slog.String("letter_id", letterID.String()), slog.String("error", aerr.Error()))
		}
	}
	return nil
}

// errStoppedWaiting is the outcome of a letter whose worker stopped between the
// hand-over and the relay's answer: unknown, so it is not sent again.
func errStoppedWaiting() error {
	return &email.OutcomeUnknownError{Err: errors.New("the worker stopped while waiting for the answer")}
}

// fanOutError is what a job that mails several people returns when nobody got
// the letter. An address whose letter may be out decides for the whole job: a
// retry would mail it again.
func fanOutError(errs []error) error {
	for _, err := range errs {
		if email.IsOutcomeUnknown(err) {
			return worker.Permanent(err)
		}
	}
	return errors.Join(errs...)
}

// ticketLetterContext finds the organization and the order of a ticket for
// its letter. An invitation has no order (nil).
func ticketLetterContext(ctx context.Context, db emailstatus.DB, ticketID uuid.UUID) (uuid.UUID, *uuid.UUID, error) {
	var orgID, orderID *uuid.UUID
	err := db.QueryRow(ctx, `SELECT COALESCE(cs.org_id, ci.org_id, e.org_id),
	       (SELECT oi.order_id FROM order_items oi WHERE oi.ticket_id = t.id LIMIT 1)
	FROM   tickets t
	LEFT JOIN checkout_sessions cs       ON cs.id = t.checkout_session_id
	LEFT JOIN complimentary_issuances ci ON ci.id = t.complimentary_issuance_id
	LEFT JOIN sessions s                 ON s.id = t.session_id
	LEFT JOIN events e                   ON e.id = s.event_id
	WHERE  t.id = $1`, ticketID).Scan(&orgID, &orderID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && orgID == nil) {
		return uuid.Nil, nil, nil
	}
	if err != nil {
		return uuid.Nil, nil, err
	}
	return *orgID, orderID, nil
}

// letterTicketNumbers returns the buyer-facing numbers of tickets (the same
// value the PDF and the letter print) for the letter record. A failed
// lookup returns nil: the letter goes out regardless.
func letterTicketNumbers(ctx context.Context, db emailstatus.DB, ids []uuid.UUID) []string {
	if db == nil || len(ids) == 0 {
		return nil
	}
	rows, err := db.Query(ctx, `SELECT id, COALESCE(system_ticket_id, 0) FROM tickets WHERE id = ANY($1)`, ids)
	if err != nil {
		return nil
	}
	defer rows.Close()
	byID := make(map[uuid.UUID]string, len(ids))
	for rows.Next() {
		var id uuid.UUID
		var n int64
		if err := rows.Scan(&id, &n); err != nil {
			return nil
		}
		num := ""
		if n > 0 {
			num = strconv.FormatInt(n, 10)
		}
		byID[id] = pdf.DisplayNumber(num, id.String())
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if n, ok := byID[id]; ok {
			out = append(out, n)
		}
	}
	return out
}

// templateVersionFor is templateVersion for a letter that may carry the
// organizer's event note: the stored version then ends in
// templates.NoteVersionSuffix.
func templateVersionFor(r *templates.Renderer, kind, locale string, hasNote bool) string {
	if r == nil {
		return ""
	}
	return r.VersionFor(kind, locale, hasNote)
}

// templateVersion is the renderer's version of (kind, locale); empty
// without a renderer.
func templateVersion(r *templates.Renderer, kind, locale string) string {
	if r == nil {
		return ""
	}
	return r.Version(kind, locale)
}
