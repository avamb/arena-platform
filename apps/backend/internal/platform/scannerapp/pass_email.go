package scannerapp

// pass_email.go — the letter with the pairing link of a pass (spec 75
// section 4). SendPassEmail checks the code and the hourly limits and queues
// the worker job; authemail.HandleScannerPassEmail writes and sends the
// letter. The address and the code are in the job only, never in a log.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// JobTypePassEmail is the worker_jobs.job_type of a letter with the pairing
// link of a pass.
const JobTypePassEmail = "scanner.pass_email"

// The limits of the letters, counted in the database.
const (
	PassEmailWindow       = time.Hour
	MaxPassEmailsPerOrg   = 20
	MaxPassEmailsPerEmail = 5
	// passEmailRetention: older records of an organization are deleted on
	// its next letter.
	passEmailRetention   = 24 * time.Hour
	passEmailMaxAttempts = 5
	// PassEmailDates is how many dates of a pass the letter lists.
	PassEmailDates = 10
)

// PassEmailPayload is the JSON payload of a scanner.pass_email job. Email
// and Code are never logged.
type PassEmailPayload struct {
	PassID         string `json:"pass_id"`
	Email          string `json:"email"`
	Code           string `json:"code"`
	OrgName        string `json:"org_name"`
	ControllerName string `json:"controller_name,omitempty"`
	// Standing: every event of the organization, Dates is empty.
	Standing bool            `json:"standing,omitempty"`
	Dates    []PassEmailDate `json:"dates,omitempty"`
	// MoreDates is how many dates of the pass are not in Dates.
	MoreDates int `json:"more_dates,omitempty"`
	// ValidUntil is nil for a pass that works until it is turned off.
	ValidUntil *time.Time `json:"valid_until,omitempty"`
	// Timezone is the zone ValidUntil is shown in; empty: UTC.
	Timezone string `json:"timezone,omitempty"`
	Locale   string `json:"locale,omitempty"`
}

// PassEmailDate is one date in the letter.
type PassEmailDate struct {
	EventName string    `json:"event_name"`
	StartAt   time.Time `json:"start_at"`
	Timezone  string    `json:"timezone,omitempty"`
	VenueName string    `json:"venue_name,omitempty"`
}

// EmailLimitError is a letter refused by the hourly limit. RetryAfter is at
// least one second. errors.Is(err, ErrEmailLimit) holds.
type EmailLimitError struct {
	RetryAfter time.Duration
}

func (e *EmailLimitError) Error() string {
	return fmt.Sprintf("scannerapp: too many letters with a pairing link, retry after %s", e.RetryAfter)
}

// Is makes errors.Is(err, ErrEmailLimit) true.
func (e *EmailLimitError) Is(target error) bool { return target == ErrEmailLimit }

// SendPassEmailParams describe one letter. Email is a checked, normalized
// address; Locale may be empty (the language of the organization).
type SendPassEmailParams struct {
	OrgID  uuid.UUID
	PassID uuid.UUID
	Email  string
	Code   string
	Locale string
}

// SendPassEmail queues the letter with the pairing link of a pass of
// params.OrgID in ONE nested transaction. Refused: ErrPassNotFound (not of
// the organization), ErrInvalidPassCode (the code is not the live pairing
// code of exactly this pass, or the pass is closed) and *EmailLimitError
// (MaxPassEmailsPerOrg letters of the organization or MaxPassEmailsPerEmail
// to the address in the last PassEmailWindow). A refusal is not counted.
func SendPassEmail(ctx context.Context, db TxDB, params SendPassEmailParams, now time.Time) error {
	return inTx(ctx, db, func(tx pgx.Tx) error {
		q := gen.New(tx)
		p, err := q.GetScannerPassFull(ctx, params.PassID, params.OrgID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrPassNotFound
		}
		if err != nil {
			return fmt.Errorf("scannerapp: read pass: %w", err)
		}
		code, ok := NormalizeCode(params.Code)
		if !ok {
			return ErrInvalidPassCode
		}
		c, err := q.GetScannerPairingCode(ctx, HashCode(code))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInvalidPassCode
		}
		if err != nil {
			return fmt.Errorf("scannerapp: read code: %w", err)
		}
		_, closed := ClosureOf(p.Kind, p.ValidUntil, p.RevokedAt, now)
		if c.PassID == nil || *c.PassID != p.ID || c.OrgID != p.OrgID || c.OrgArchived || !c.ExpiresAt.After(now) || closed {
			return ErrInvalidPassCode
		}
		if err := takePassEmailPlace(ctx, q, p.OrgID, p.ID, params.Email, now); err != nil {
			return err
		}
		payload, err := passEmailPayload(ctx, q, p, now)
		if err != nil {
			return err
		}
		payload.Email, payload.Code = params.Email, code
		if l := strings.TrimSpace(params.Locale); l != "" {
			payload.Locale = l
		}
		if _, err := worker.EnqueueInTx(ctx, tx, JobTypePassEmail, payload, passEmailMaxAttempts); err != nil {
			return fmt.Errorf("scannerapp: queue the letter: %w", err)
		}
		return nil
	})
}

// takePassEmailPlace counts the letters of the last hour and records a new
// one. Both keys are locked first (the organization, then the address), so
// parallel letters cannot all pass the count.
func takePassEmailPlace(ctx context.Context, q *gen.Queries, orgID, passID uuid.UUID, email string, now time.Time) error {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(email))))
	hash := hex.EncodeToString(sum[:])
	for _, key := range []string{"org:" + orgID.String(), "to:" + hash} {
		if err := q.LockScannerPassEmailLimit(ctx, key); err != nil {
			return fmt.Errorf("scannerapp: lock letters: %w", err)
		}
	}
	since := now.Add(-PassEmailWindow)
	ofOrg, oldestOrg, err := q.CountScannerPassEmailsOfOrg(ctx, orgID, since)
	if err != nil {
		return fmt.Errorf("scannerapp: count letters of the organization: %w", err)
	}
	toEmail, oldestTo, err := q.CountScannerPassEmailsTo(ctx, hash, since)
	if err != nil {
		return fmt.Errorf("scannerapp: count letters to the address: %w", err)
	}
	var wait time.Duration
	if ofOrg >= MaxPassEmailsPerOrg {
		wait = leavesWindow(oldestOrg, PassEmailWindow, now)
	}
	if toEmail >= MaxPassEmailsPerEmail {
		wait = max(wait, leavesWindow(oldestTo, PassEmailWindow, now))
	}
	if wait > 0 {
		return &EmailLimitError{RetryAfter: wait}
	}
	if err := q.DeleteOldScannerPassEmails(ctx, orgID, now.Add(-passEmailRetention)); err != nil {
		return fmt.Errorf("scannerapp: delete old letters: %w", err)
	}
	if err := q.InsertScannerPassEmail(ctx, orgID, passID, hash, now); err != nil {
		return fmt.Errorf("scannerapp: record the letter: %w", err)
	}
	return nil
}

// passEmailPayload is what the letter says about the pass.
func passEmailPayload(ctx context.Context, q *gen.Queries, p gen.ScannerPassFullRow, now time.Time) (PassEmailPayload, error) {
	name, locale, err := q.GetScannerPassEmailOrg(ctx, p.OrgID)
	if err != nil {
		return PassEmailPayload{}, fmt.Errorf("scannerapp: read organization: %w", err)
	}
	out := PassEmailPayload{
		PassID: p.ID.String(), OrgName: name, ControllerName: deref(p.ControllerName),
		Standing: p.Kind == PassKindStanding, ValidUntil: utcPtr(p.ValidUntil), Locale: locale,
	}
	if out.Standing {
		// The end is shown in the zone of the nearest date.
		near, err := q.ListScannerAppSessions(ctx, p.OrgID, &p.ID, now.Add(-OrganizerSessionsPast), now, 1)
		if err != nil {
			return PassEmailPayload{}, fmt.Errorf("scannerapp: read the nearest date: %w", err)
		}
		if len(near) > 0 {
			out.Timezone = deref(near[0].VenueTimezone)
		}
		return out, nil
	}
	dates, err := q.ListScannerPassEmailDates(ctx, p.ID, p.OrgID)
	if err != nil {
		return PassEmailPayload{}, fmt.Errorf("scannerapp: read the dates of the pass: %w", err)
	}
	for i, d := range dates {
		if i == 0 {
			out.Timezone = deref(d.VenueTimezone)
		}
		if i >= PassEmailDates {
			out.MoreDates = len(dates) - PassEmailDates
			break
		}
		out.Dates = append(out.Dates, PassEmailDate{
			EventName: d.EventName, StartAt: d.StartAt.UTC(), Timezone: deref(d.VenueTimezone), VenueName: deref(d.VenueName),
		})
	}
	return out, nil
}
