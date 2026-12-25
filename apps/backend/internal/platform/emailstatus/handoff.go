package emailstatus

import (
	"context"
	"fmt"
	"strconv"

	"github.com/google/uuid"
)

// handedOverReason is failure_reason of a letter still 'sending' whose whole
// message is being handed to the relay. A letter that keeps it was cut off
// between the hand-over and the relay's answer: it may have gone out. A
// refusal deletes the letter, an acceptance or a webhook event moves it on.
const handedOverReason = "handed over to the mail server, no answer recorded"

// jobLetterNamespace makes the letter ids of worker jobs (JobLetterID).
var jobLetterNamespace = uuid.MustParse("6f0d8c1e-52b7-4c39-9a53-0f6f5f1c7d21")

// JobLetterID is the id of the letter a worker job records on its attempt
// (1-based): a later run of the same job finds it without a stored link.
func JobLetterID(jobID string, attempt int) uuid.UUID {
	return uuid.NewSHA1(jobLetterNamespace, []byte(jobID+":"+strconv.Itoa(attempt)))
}

// Handoff is how far an earlier run got with its letter.
type Handoff int

const (
	// HandoffNone: no earlier letter reached the relay in full.
	HandoffNone Handoff = iota
	// HandoffUnconfirmed: a letter was handed over and nobody knows the answer.
	HandoffUnconfirmed
	// HandoffAccepted: the relay accepted a letter (or reported an event on it).
	HandoffAccepted
)

// EarlierHandoff looks at the letters the earlier attempts of a job recorded,
// so a job that runs again after a crash does not send its letter twice.
func EarlierHandoff(ctx context.Context, db DB, jobID string, attempt int) (Handoff, error) {
	if jobID == "" || attempt <= 1 {
		return HandoffNone, nil
	}
	ids := make([]uuid.UUID, 0, attempt-1)
	for a := 1; a < attempt; a++ {
		ids = append(ids, JobLetterID(jobID, a))
	}
	var accepted, unconfirmed bool
	if err := db.QueryRow(ctx, `SELECT COALESCE(bool_or(status <> 'sending'), false),
		       COALESCE(bool_or(status = 'sending' AND failure_reason = $2), false)
		FROM email_letters WHERE id = ANY($1)`, ids, handedOverReason).Scan(&accepted, &unconfirmed); err != nil {
		return HandoffNone, fmt.Errorf("emailstatus: look for an earlier letter of the job: %w", err)
	}
	switch {
	case accepted:
		return HandoffAccepted, nil
	case unconfirmed:
		return HandoffUnconfirmed, nil
	}
	return HandoffNone, nil
}

// MarkHandedOver records, just before the message is completed, that the
// letter is about to be in the relay's hands.
func MarkHandedOver(ctx context.Context, db DB, letterID uuid.UUID) error {
	if _, err := db.Exec(ctx, `UPDATE email_letters SET failure_reason = $2, updated_at = now()
		WHERE id = $1 AND status = 'sending'`, letterID, handedOverReason); err != nil {
		return fmt.Errorf("emailstatus: mark letter handed over: %w", err)
	}
	return nil
}

// TicketLetterUnconfirmed reports whether the current attempt of a ticket
// delivery job handed its letter over and never learned the answer.
func TicketLetterUnconfirmed(ctx context.Context, db DB, deliveryJobID uuid.UUID) (bool, error) {
	var found bool
	if err := db.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM delivery_jobs dj JOIN email_letters l ON l.id = dj.email_letter_id
		WHERE  dj.id = $1 AND l.status = 'sending' AND l.failure_reason = $2
		  AND  l.sent_at >= COALESCE(dj.processing_at, dj.queued_at))`, deliveryJobID, handedOverReason).Scan(&found); err != nil {
		return false, fmt.Errorf("emailstatus: read the letter of a delivery job: %w", err)
	}
	return found, nil
}
