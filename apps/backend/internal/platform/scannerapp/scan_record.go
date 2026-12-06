package scannerapp

// scan_record.go — the write of one record (spec 69 section 5.7, MA-14).
//
//  1. A record the device already stored under its scan_id is a repeat: the
//     stored answer comes back, nothing is written.
//  2. The code, ticket or target is resolved inside the organization of the
//     device and the dates of the request and of the device (no lock).
//  3. A record about a ticket is written under the ticket row lock (FOR NO
//     KEY UPDATE, after a key-share lock of its date, so sessions are locked
//     first like on every other path). The lock serializes two devices on
//     one ticket. Under it: the repeat check again, the state row (created
//     with legacy_used_at = the current used_at before the app writes
//     anything), the verdict from the folded state, the insert, the fold
//     again, the conflict flags, the state and the projection into
//     tickets.used_at. A first entry (used_at empty -> set) writes the
//     v1.ticket.scanned outbox event and the v1.ticket.admitted audit row in
//     the same transaction; an undo and an override write their audit row.
//  4. A record without a ticket is inserted without a lock.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/humancode"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/outbox"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ticketreissue"
)

// resolved is what step 2 found.
type resolved struct {
	ticketID    uuid.UUID
	sessionID   uuid.UUID
	found       bool
	codeRevoked bool
	// target is the record an undo or an override names.
	target *gen.ScannerScanRow
}

var errScannerFreezePending = errors.New("scannerapp: online decisions frozen")

func recordOne(ctx context.Context, db TxDB, dc deviceCtx, in ScanInput, sinks ScanSinks, received time.Time) (ScanResult, error) {
	var result ScanResult
	err := inTx(ctx, db, func(tx pgx.Tx) error {
		var frozen bool
		if err := tx.QueryRow(ctx, `SELECT public.scanner_freeze_scan_state($1)`, dc.d.OrgID).Scan(&frozen); err != nil {
			return fmt.Errorf("scannerapp: online freeze barrier: %w", err)
		}
		if frozen && in.Offline == nil {
			return errScannerFreezePending
		}
		var err error
		result, err = recordOneAfterBarrier(ctx, tx, dc, in, sinks, received, frozen)
		return err
	})
	return result, err
}

func recordOneAfterBarrier(ctx context.Context, db TxDB, dc deviceCtx, in ScanInput, sinks ScanSinks, received time.Time, frozen bool) (ScanResult, error) {
	q := gen.New(db)
	if prev, err := q.GetScannerScan(ctx, dc.d.ID, in.ScanID); err == nil {
		if frozen && !prev.Offline {
			return ScanResult{}, errScannerFreezePending
		}
		return replay(ctx, db, dc, in, prev, received)
	} else if !noRows(err) {
		return ScanResult{}, fmt.Errorf("scannerapp: read scan: %w", err)
	}

	offline := in.Offline != nil
	scannedAt := in.ScannedAt.UTC().Truncate(time.Microsecond)
	eff, suspect := RecordTime(offline, in.ClockSynced, scannedAt, received, dc.createdAt, dc.validFrom)
	id, err := uuid.NewV7()
	if err != nil {
		return ScanResult{}, fmt.Errorf("scannerapp: new record id: %w", err)
	}
	rec := gen.ScannerScanRow{
		ID: id, OrgID: dc.d.OrgID, DeviceID: dc.d.ID, PassID: dc.passID, ScanID: in.ScanID, Kind: in.Kind,
		ScannedAt: scannedAt, ReceivedAt: received, EffectiveAt: eff,
		ClockSynced: in.ClockSynced, TimeSuspect: suspect, Offline: offline,
		Gate: dc.gate, ControllerName: dc.controller,
	}
	// Only the fields the kind reads are stored: a stray decision on an
	// entry would otherwise break the decision check of the table.
	codeOK := true
	if in.Kind == ScanEntry || in.Kind == ScanExit || in.Kind == ScanCheck {
		rec.Code, codeOK = StoredScanCode(in.Code)
	}
	if in.Kind == ScanOverride {
		rec.Decision = strPtr(in.Decision)
	}
	if offline {
		rec.OfflineVerdict, rec.OfflineReason = &in.Offline.Verdict, strPtr(in.Offline.Reason)
	}

	// A question of a closed pass is not looked at, nor a fact read after
	// the close: both change nothing.
	if dc.d.State == StateUploadOnly && (!offline || FactAfterPassClosed(scannedAt, dc.d.PassClosedAt)) {
		return insertBare(ctx, db, dc, in, rec, VerdictRefused, ScanReasonPassClosed, sinks)
	}
	// A code that cannot be looked up is answered not_found; its record is
	// stored and the batch goes on.
	if !codeOK {
		return insertBare(ctx, db, dc, in, rec, VerdictRefused, ScanReasonNotFound, sinks)
	}

	r, reason, err := resolve(ctx, q, dc, in, received)
	if err != nil {
		return ScanResult{}, err
	}
	if reason != "" {
		return insertBare(ctx, db, dc, in, rec, VerdictRefused, reason, sinks)
	}
	if in.Kind == ScanOverride {
		rec.TargetID = &r.target.ID
		if !OverrideAllowed(deref(r.target.OfflineVerdict), r.target.Kind, in.Decision) {
			rec.TicketID, rec.SessionID = r.target.TicketID, r.target.SessionID
			return insertTargetBare(ctx, db, dc, in, rec, r, VerdictRefused, ScanReasonOverrideNotAllowed, sinks)
		}
		if in.Decision == DecisionDeny || r.target.TicketID == nil {
			// The decision is saved; the state of the ticket does not change.
			rec.TicketID, rec.SessionID = r.target.TicketID, r.target.SessionID
			return insertTargetBare(ctx, db, dc, in, rec, r, VerdictAdmitted, "", sinks)
		}
	}
	return recordLocked(ctx, db, dc, in, rec, r, sinks)
}

// resolve finds the ticket (or target) of a record; a non-empty reason is a
// refusal answered without a ticket lock. received is the server time of
// the record (the dates an organizer device sees end at most
// OrganizerSessionsPast before it).
func resolve(ctx context.Context, q *gen.Queries, dc deviceCtx, in ScanInput, received time.Time) (resolved, string, error) {
	var r resolved
	scope := func(ticketID uuid.UUID, needTier bool) (bool, error) {
		s, err := q.ScannerTicketInScope(ctx, ticketID, dc.d.OrgID, in.SessionIDs, dc.passID, received.Add(-OrganizerSessionsPast))
		if noRows(err) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("scannerapp: check ticket scope: %w", err)
		}
		if needTier && !s.TierInPass {
			return false, nil
		}
		r.ticketID, r.sessionID, r.found = ticketID, s.SessionID, true
		return true, nil
	}
	// An entry, a check and a manual mark of a category the pass does not
	// take are found and refused wrong_gate by the rules.
	inScope := func(ticketID uuid.UUID) (bool, error) { return scope(ticketID, false) }
	// An undo and an override act on a stored record: the ticket of the
	// record must be in the scope of the device NOW, the category of the
	// pass included, or the record is not_found.
	targetInScope := func(ticketID uuid.UUID) (bool, error) { return scope(ticketID, true) }
	switch in.Kind {
	case ScanEntry, ScanExit, ScanCheck:
		tid, revoked, sample, found, err := resolveCode(ctx, q, dc.d.OrgID, in.Code)
		if err != nil {
			return r, "", err
		}
		if sample {
			return r, ScanReasonSample, nil
		}
		if !found {
			return r, ScanReasonNotFound, nil
		}
		ok, err := inScope(tid)
		if err != nil || !ok {
			return r, ScanReasonNotFound, err
		}
		r.codeRevoked = revoked
	case ScanManual:
		ok, err := inScope(*in.TicketID)
		if err != nil || !ok {
			return r, ScanReasonNotFound, err
		}
	case ScanUndo:
		if dc.d.Kind != KindPass && in.TicketID != nil && *in.TicketID != uuid.Nil {
			ok, err := targetInScope(*in.TicketID)
			if err != nil || !ok {
				return r, ScanReasonNotFound, err
			}
			return r, "", nil
		}
		t, err := q.GetScannerScan(ctx, dc.d.ID, *in.TargetScanID)
		if noRows(err) {
			if dc.d.Kind == KindPass {
				other, err := q.ScannerScanIDOfOtherDevice(ctx, dc.d.OrgID, *in.TargetScanID, dc.d.ID)
				if err != nil {
					return r, "", fmt.Errorf("scannerapp: read scan of another device: %w", err)
				}
				if other {
					return r, ScanReasonUndoNotYours, nil
				}
			}
			return r, ScanReasonNothingToUndo, nil
		}
		if err != nil {
			return r, "", fmt.Errorf("scannerapp: read undo target: %w", err)
		}
		if t.TicketID == nil || t.SessionID == nil {
			return r, ScanReasonNothingToUndo, nil
		}
		// The ticket of the target must be in the dates of the request and of
		// the device now, like any other.
		ok, err := targetInScope(*t.TicketID)
		if err != nil || !ok {
			return r, ScanReasonNotFound, err
		}
		r.target = &t
	case ScanOverride:
		t, err := q.GetScannerScan(ctx, dc.d.ID, *in.TargetScanID)
		if noRows(err) {
			return r, ScanReasonNotFound, nil
		}
		if err != nil {
			return r, "", fmt.Errorf("scannerapp: read override target: %w", err)
		}
		if t.TicketID != nil && t.SessionID != nil {
			ok, err := targetInScope(*t.TicketID)
			if err != nil || !ok {
				return r, ScanReasonNotFound, err
			}
		}
		r.target = &t
	}
	return r, "", nil
}

// resolveCode looks for a read code in the organization: a stored barcode
// of any authority (in its EAN-13 forms), a static QR payload or human code,
// the retired platform formula, and last a sample code.
func resolveCode(ctx context.Context, q *gen.Queries, orgID uuid.UUID, code string) (ticketID uuid.UUID, revoked, sample, found bool, err error) {
	code = strings.TrimSpace(code)
	cands := CodeCandidates(code)
	if len(cands) == 0 {
		return uuid.Nil, false, false, false, nil
	}
	tid, rev, err := q.ResolveScannerCodeByBarcode(ctx, cands, orgID)
	if err == nil {
		return tid, rev, false, true, nil
	}
	if !noRows(err) {
		return uuid.Nil, false, false, false, fmt.Errorf("scannerapp: resolve barcode: %w", err)
	}
	human, ok := humancode.Normalize(code)
	if !ok {
		human = ""
	}
	tid, rev, err = q.ResolveScannerCodeByCredential(ctx, code, human, orgID)
	if err == nil {
		return tid, rev, false, true, nil
	}
	if !noRows(err) {
		return uuid.Nil, false, false, false, fmt.Errorf("scannerapp: resolve credential: %w", err)
	}
	if ids := legacySystemIDs(cands); len(ids) > 0 {
		tid, err = q.ResolveScannerCodeBySystemID(ctx, ids, orgID)
		if err == nil {
			return tid, false, false, true, nil
		}
		if !noRows(err) {
			return uuid.Nil, false, false, false, fmt.Errorf("scannerapp: resolve ticket number: %w", err)
		}
	}
	sample, err = q.ScannerCodeIsSample(ctx, cands, orgID)
	if err != nil {
		return uuid.Nil, false, false, false, fmt.Errorf("scannerapp: resolve sample: %w", err)
	}
	return uuid.Nil, false, sample, false, nil
}

// insertBare stores a record that changes no ticket state, without a lock,
// and answers it. A concurrent repeat answers the stored record.
func insertBare(ctx context.Context, db TxDB, dc deviceCtx, in ScanInput, rec gen.ScannerScanRow, verdict, reason string, sinks ScanSinks) (ScanResult, error) {
	rec.Verdict, rec.Reason = verdict, strPtr(reason)
	var inserted bool
	err := inTx(ctx, db, func(tx pgx.Tx) error {
		var err error
		if inserted, err = gen.New(tx).InsertScannerScan(ctx, rec); err != nil {
			return fmt.Errorf("scannerapp: insert scan: %w", err)
		}
		if inserted && in.Kind == ScanOverride {
			return writeAudit(ctx, tx, sinks, dc, AuditActionOverride, rec, nil)
		}
		return nil
	})
	if err != nil {
		return ScanResult{}, err
	}
	if !inserted {
		return replayStored(ctx, db, dc, in, rec.ReceivedAt)
	}
	res := ScanResult{ScanID: in.ScanID, Kind: in.Kind, Verdict: verdict, Reason: reason, DecisionMismatch: exitDecisionMismatch(rec), TimeSuspect: rec.TimeSuspect}
	if rec.TicketID == nil {
		return res, nil
	}
	return finishResult(ctx, db, dc, res, *rec.TicketID, rec.ReceivedAt, rec.ReceivedAt)
}

func replayStored(ctx context.Context, db TxDB, dc deviceCtx, in ScanInput, now time.Time) (ScanResult, error) {
	prev, err := gen.New(db).GetScannerScan(ctx, dc.d.ID, in.ScanID)
	if err != nil {
		return ScanResult{}, fmt.Errorf("scannerapp: read repeated scan: %w", err)
	}
	return replay(ctx, db, dc, in, prev, now)
}

// errRepeat leaves the transaction of a record that turned out to be a
// repeat; the stored record is answered after the rollback.
var errRepeat = errors.New("scannerapp: repeated scan")
var errScopeChanged = errors.New("scannerapp: target scope changed")

func insertTargetBare(ctx context.Context, db TxDB, dc deviceCtx, in ScanInput, rec gen.ScannerScanRow, r resolved, verdict, reason string, sinks ScanSinks) (ScanResult, error) {
	if !r.found {
		return insertBare(ctx, db, dc, in, rec, verdict, reason, sinks)
	}
	var result ScanResult
	err := inTx(ctx, db, func(tx pgx.Tx) error {
		if err := lockTargetPass(ctx, tx, dc); err != nil {
			return err
		}
		q := gen.New(tx)
		if err := q.KeyShareScannerSession(ctx, r.sessionID); err != nil {
			return err
		}
		t, err := q.LockScannerTicket(ctx, r.ticketID)
		if err != nil {
			return err
		}
		if t.SessionID != r.sessionID {
			return errScopeChanged
		}
		scope, err := q.ScannerTicketInScope(ctx, t.ID, dc.d.OrgID, in.SessionIDs, dc.passID, rec.ReceivedAt.Add(-OrganizerSessionsPast))
		if noRows(err) || (err == nil && !scope.TierInPass) {
			return errScopeChanged
		}
		if err != nil {
			return err
		}
		result, err = insertBare(ctx, tx, dc, in, rec, verdict, reason, sinks)
		return err
	})
	if errors.Is(err, errScopeChanged) {
		rec.TargetID, rec.TicketID, rec.SessionID = nil, nil, nil
		return insertBare(ctx, db, dc, in, rec, VerdictRefused, ScanReasonNotFound, sinks)
	}
	return result, err
}

// lockedOutcome is what the locked step decided, for the answer.
type lockedOutcome struct {
	rec        gen.ScannerScanRow
	conflict   bool
	firstEntry *FirstEntry
	ruleAt     time.Time
}

func recordLocked(ctx context.Context, db TxDB, dc deviceCtx, in ScanInput, rec gen.ScannerScanRow, r resolved, sinks ScanSinks) (ScanResult, error) {
	var out lockedOutcome
	err := inTx(ctx, db, func(tx pgx.Tx) error {
		var err error
		out, err = decideLocked(ctx, tx, dc, in, rec, r, sinks)
		return err
	})
	if errors.Is(err, errRepeat) {
		return replayStored(ctx, db, dc, in, rec.ReceivedAt)
	}
	if errors.Is(err, errScopeChanged) {
		rec.TargetID, rec.TicketID, rec.SessionID = nil, nil, nil
		return insertBare(ctx, db, dc, in, rec, VerdictRefused, ScanReasonNotFound, sinks)
	}
	if err != nil {
		return ScanResult{}, err
	}
	res := ScanResult{
		ScanID: in.ScanID, Kind: in.Kind, Verdict: out.rec.Verdict, Reason: deref(out.rec.Reason),
		Marked: out.rec.Marked, Conflict: out.conflict, DecisionMismatch: exitDecisionMismatch(out.rec), TimeSuspect: out.rec.TimeSuspect,
	}
	res, err = finishResult(ctx, db, dc, res, r.ticketID, out.ruleAt, out.rec.ReceivedAt)
	if err != nil {
		return res, err
	}
	if out.firstEntry != nil {
		// The first entry the verdict was judged by, not a later one.
		res.FirstEntry = out.firstEntry
	}
	return res, nil
}

// verdictInput is what the verdict of a record about a found ticket reads,
// all of it read under the ticket lock.
type verdictInput struct {
	kind string
	// offlineVerdict is what the phone decided, "" for a question.
	offlineVerdict string
	strictExit     bool
	// recID and at are the id and the order time (effective_at) of the new
	// record; ruleAt is the time the rules judge it at (ruleTime).
	recID  uuid.UUID
	at     time.Time
	ruleAt time.Time
	// receivedAt is the server time of the record: the undo term of a pass
	// is counted to it, also for an undo from the queue.
	receivedAt time.Time
	facts      TicketFacts
	gate       GateFacts
	// exitMode is sessions.scan_exit_enabled of the ticket's date.
	exitMode bool
	isPass   bool
	// undoTarget is the record a pass device names in its undo (resolved to
	// its own record of this ticket); nil otherwise.
	undoTarget *uuid.UUID
	h          ticketHistory
}

// verdictOutput is the verdict of a record and the state after it.
type verdictOutput struct {
	verdict       string
	reason        string
	marked        bool
	countsAsEntry bool
	// target is the record an admitted undo takes back.
	target *uuid.UUID
	// firstEntry is the first entry an already_used answer names.
	firstEntry *FirstEntry
	// state is the fold of the ticket with the new record; conflict tells
	// whether the new record is a double pass in it.
	state    FoldState
	conflict bool
}

// decide is the verdict of a record about a found ticket (spec 69 section
// 5.7, appendix C): rules 3 to 6 for entry, manual and check, the exit
// rules, the undo rules and the admitting override. It is pure: the caller
// reads the facts under the ticket lock and writes the result.
//
// A fact of entry from the queue (entry or manual the phone admitted) and an
// admitting override count as an entry whatever the rules say: the server
// cannot refuse an entry after the fact. Such a record is already_used and a
// conflict when it is a double pass by time; otherwise it changed the state
// (marked). An entry fact with a broken rule 3 to 5 is still refused with
// that reason; a manual fact and an override are admitted (their effect is
// saved).
func decide(v verdictInput) verdictOutput {
	var o verdictOutput
	base := v.h.foldRecords(nil, v.exitMode)
	before := Fold(base, v.h.legacyAt)
	// ruleReason is rules 3 to 5 (status, category, window).
	ruleReason := func() string {
		if s := StatusReason(v.facts); s != "" {
			return s
		}
		s, _ := GateReason(v.gate, v.ruleAt)
		return s
	}
	refuse := func(reason string) { o.verdict, o.reason, o.marked = VerdictRefused, reason, false }
	admit := func(marked bool) { o.verdict, o.reason, o.marked = VerdictAdmitted, "", marked }
	entryFact := func() {
		o.countsAsEntry = true
		withRec := append(append([]FoldRecord(nil), base...), FoldRecord{ID: v.recID, At: v.at, Entry: true})
		after := Fold(withRec, v.h.legacyAt)
		if after.Conflicts[v.recID] {
			refuse(ScanReasonAlreadyUsed)
			o.firstEntry = v.h.firstEntry(after, nil)
			return
		}
		if s := ruleReason(); s != "" && v.kind == ScanEntry {
			refuse(s)
			o.marked = true
			return
		}
		admit(true)
	}

	switch v.kind {
	case ScanEntry, ScanManual, ScanCheck:
		if v.offlineVerdict == OfflineAdmitted && v.kind != ScanCheck {
			entryFact()
			break
		}
		switch s := ruleReason(); {
		case s != "":
			refuse(s)
		case before.Inside:
			refuse(ScanReasonAlreadyUsed)
			o.firstEntry = v.h.firstEntry(before, nil)
		default:
			// A question of entry or manual mark changes the state; a check
			// and a fact the phone refused or could not decide do not.
			changes := v.kind != ScanCheck && v.offlineVerdict == ""
			admit(changes)
			o.countsAsEntry = changes
		}
	case ScanExit:
		// A queued admission is an already completed action. Judge it at its
		// effective position, not against later records received first.
		if v.strictExit && v.offlineVerdict == OfflineAdmitted {
			prior := make([]FoldRecord, 0, len(base))
			for _, r := range base {
				if r.At.Before(v.at) || r.At.Equal(v.at) && bytes.Compare(r.ID[:], v.recID[:]) < 0 {
					prior = append(prior, r)
				}
			}
			legacy := v.h.legacyAt
			if legacy != nil && legacy.After(v.at) {
				legacy = nil
			}
			before = Fold(prior, legacy)
		}
		switch s := StatusReason(v.facts); {
		case !v.exitMode:
			refuse(ScanReasonExitDisabled)
		case s != "":
			refuse(s)
		case !before.Inside:
			refuse(ScanReasonNotInside)
		default:
			admit(!v.strictExit || v.offlineVerdict == "" || v.offlineVerdict == OfflineAdmitted)
		}
		if v.strictExit && v.offlineVerdict == OfflineAdmitted {
			// The physical action stays in the history even when the server's
			// evaluation disagrees; its response preserves that disagreement.
			o.marked = true
		}
	case ScanUndo:
		target := pickUndoTarget(v.h.recs, v.isPass, v.undoTarget)
		switch {
		case target == nil:
			refuse(ScanReasonNothingToUndo)
		case v.isPass && v.receivedAt.Sub(target.EffectiveAt) > PassUndoWindow:
			refuse(ScanReasonUndoTooLate)
		default:
			admit(true)
			id := target.ID
			o.target = &id
		}
	case ScanOverride:
		entryFact()
	}

	// The fold with the new record, an undone target left out.
	skip := map[uuid.UUID]bool{}
	if o.target != nil {
		skip[*o.target] = true
	}
	final := v.h.foldRecords(skip, v.exitMode)
	exit := v.kind == ScanExit && o.marked && v.exitMode
	if o.countsAsEntry || exit {
		final = append(final, FoldRecord{ID: v.recID, At: v.at, Entry: o.countsAsEntry, Exit: exit})
	}
	o.state = Fold(final, v.h.legacyAt)
	o.conflict = o.conflict || o.state.Conflicts[v.recID]
	return o
}

func decideLocked(ctx context.Context, tx pgx.Tx, dc deviceCtx, in ScanInput, rec gen.ScannerScanRow, r resolved, sinks ScanSinks) (lockedOutcome, error) {
	q := gen.New(tx)
	out := lockedOutcome{ruleAt: ruleTime(rec.Offline, rec.ReceivedAt, rec.EffectiveAt)}
	if in.Kind == ScanUndo || in.Kind == ScanOverride {
		if err := lockTargetPass(ctx, tx, dc); err != nil {
			return out, err
		}
	}
	// The key-share lock the foreign keys of the new rows take on the date
	// anyway, taken before the ticket lock so the date is locked first, as
	// on every other path. The ticket row is the one lock this transaction
	// takes for itself.
	if err := q.KeyShareScannerSession(ctx, r.sessionID); err != nil {
		return out, fmt.Errorf("scannerapp: lock session: %w", err)
	}
	var exitRevision int64
	if in.StrictExitReplay {
		// Hold the session against mode changes until the fact and its
		// revision-bound receipt commit together.
		if err := tx.QueryRow(ctx, `SELECT scanner_exit_revision FROM sessions WHERE id=$1 FOR SHARE`, r.sessionID).Scan(&exitRevision); err != nil {
			return out, fmt.Errorf("scannerapp: lock exit revision: %w", err)
		}
	}
	t, err := q.LockScannerTicket(ctx, r.ticketID)
	if err != nil {
		return out, fmt.Errorf("scannerapp: lock ticket: %w", err)
	}
	if in.Kind == ScanUndo || in.Kind == ScanOverride {
		if t.SessionID != r.sessionID {
			return out, errScopeChanged
		}
		scope, err := q.ScannerTicketInScope(ctx, t.ID, dc.d.OrgID, in.SessionIDs, dc.passID, rec.ReceivedAt.Add(-OrganizerSessionsPast))
		if noRows(err) || (err == nil && !scope.TierInPass) {
			return out, errScopeChanged
		}
		if err != nil {
			return out, fmt.Errorf("scannerapp: recheck target scope: %w", err)
		}
	}
	// The repeat check again: a copy of this record may have been written
	// while this one waited for the lock.
	if _, err := q.GetScannerScan(ctx, dc.d.ID, in.ScanID); err == nil {
		return out, errRepeat
	} else if !noRows(err) {
		return out, fmt.Errorf("scannerapp: read scan: %w", err)
	}
	if err := q.EnsureScannerTicketState(ctx, t.ID, dc.d.OrgID, rec.ReceivedAt); err != nil {
		return out, fmt.Errorf("scannerapp: create ticket state: %w", err)
	}
	h, err := loadHistory(ctx, q, t.ID, dc.d.OrgID)
	if err != nil {
		return out, err
	}
	if h.absorbLegacy != nil {
		if err := q.SetScannerTicketLegacyUsedAt(ctx, t.ID, h.absorbLegacy); err != nil {
			return out, fmt.Errorf("scannerapp: write legacy entry: %w", err)
		}
	}
	rules, err := q.ScannerSessionRules(ctx, t.SessionID, dc.passID, t.TierID, t.ID)
	if err != nil {
		return out, fmt.Errorf("scannerapp: read session rules: %w", err)
	}
	rec.TicketID, rec.SessionID = &t.ID, &t.SessionID
	v := verdictInput{
		kind: in.Kind, recID: rec.ID, at: rec.EffectiveAt, ruleAt: out.ruleAt, receivedAt: rec.ReceivedAt,
		strictExit: in.StrictExitReplay,
		facts:      TicketFacts{Status: t.Status, Refunded: t.Refunded, CodeRevoked: r.codeRevoked},
		gate:       gateFactsOf(dc, rules),
		exitMode:   rules.ScanExitEnabled,
		isPass:     dc.d.Kind == KindPass,
		h:          h,
	}
	if rec.Offline {
		v.offlineVerdict = in.Offline.Verdict
	}
	if r.target != nil && in.Kind == ScanUndo {
		id := r.target.ID
		v.undoTarget = &id
	}
	o := decide(v)
	rec.Verdict, rec.Reason, rec.Marked, rec.CountsAsEntry = o.verdict, strPtr(o.reason), o.marked, o.countsAsEntry
	rec.Conflict = o.conflict
	if o.target != nil {
		rec.TargetID = o.target
	}
	out.firstEntry = o.firstEntry

	inserted, err := q.InsertScannerScan(ctx, rec)
	if err != nil {
		return out, fmt.Errorf("scannerapp: insert scan: %w", err)
	}
	if !inserted {
		return out, errRepeat
	}

	// The conflict flags of every record of the ticket, the state and the
	// projection into tickets.used_at.
	st := o.state
	out.conflict = o.conflict
	if err := q.SetScannerScanConflicts(ctx, t.ID, st.ConflictIDs()); err != nil {
		return out, fmt.Errorf("scannerapp: write conflicts: %w", err)
	}
	if err := appendConflictEvents(ctx, tx, sinks, dc, t, h, st.ConflictIDs()); err != nil {
		return out, err
	}
	var appFirst *uuid.UUID
	if st.AppFirstAt != nil {
		id := st.AppFirstID
		appFirst = &id
	}
	if err := q.UpdateScannerTicketState(ctx, t.ID, appFirst, st.AppFirstAt, st.Inside, rec.ReceivedAt); err != nil {
		return out, fmt.Errorf("scannerapp: write ticket state: %w", err)
	}
	// Only an active ticket carries the projection: the used_at of a
	// cancelled, refunded or replaced ticket is never changed by the app
	// (its records and its state row are written all the same).
	used := t.UsedAt
	if t.Status == "active" {
		used = ProjectUsedAt(h.legacyAt, st)
		if _, err := q.SetScannerTicketUsedAt(ctx, t.ID, used, rec.ReceivedAt); err != nil {
			return out, fmt.Errorf("scannerapp: write used_at: %w", err)
		}
	}
	if in.StrictExitReplay && in.Kind == ScanExit && rec.Marked {
		// Even when the projected ticket state is unchanged, emit a journal
		// position for this fact. The receipt is written in this transaction:
		// a failure rolls the entire fact back, leaving the phone's retry safe.
		if _, err := tx.Exec(ctx, `SELECT scanner_copy_journal_note($1, $2)`, t.SessionID, t.ID); err != nil {
			return out, fmt.Errorf("scannerapp: note exit receipt: %w", err)
		}
		tag, err := tx.Exec(ctx, `INSERT INTO scanner_exit_receipts (scan_record_id, journal_xid, journal_id, session_revision)
			SELECT $1, xid, id, $4 FROM scanner_copy_journal
			WHERE xid = pg_current_xact_id() AND session_id = $2 AND ticket_id = $3`, rec.ID, t.SessionID, t.ID, exitRevision)
		if err != nil {
			return out, fmt.Errorf("scannerapp: store exit receipt: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return out, errors.New("scannerapp: exit receipt journal position missing")
		}
	}

	if t.Status == "transferred" && (in.Kind == ScanEntry || in.Kind == ScanManual || in.Kind == ScanOverride) {
		// The code of a replaced ticket (spec 63 section 4.8), told to the
		// organizer once by the sales alert watch, as the old scanner does.
		result := ticketreissue.AttemptDenied
		if rec.CountsAsEntry {
			result = ticketreissue.AttemptAdmitted
		}
		if _, err := ticketreissue.RecordOldCodeAttempt(ctx, tx, t.ID, rec.EffectiveAt,
			ticketreissue.AttemptSourceArena, result, dc.gate); err != nil {
			return out, err
		}
	}
	if t.UsedAt == nil && used != nil {
		if err := writeFirstEntry(ctx, tx, sinks, dc, t, rec, *used); err != nil {
			return out, err
		}
	}
	switch {
	case in.Kind == ScanUndo && rec.Verdict == VerdictAdmitted:
		if err := writeAudit(ctx, tx, sinks, dc, AuditActionUndo, rec, map[string]any{
			"used_at_before": timeOrNil(t.UsedAt), "used_at_after": timeOrNil(used),
		}); err != nil {
			return out, err
		}
	case in.Kind == ScanOverride:
		if err := writeAudit(ctx, tx, sinks, dc, AuditActionOverride, rec, nil); err != nil {
			return out, err
		}
	}
	out.rec = rec
	return out, nil
}

func lockTargetPass(ctx context.Context, tx pgx.Tx, dc deviceCtx) error {
	if dc.passID == nil {
		return nil
	}
	_, err := tx.Exec(ctx, `SELECT 1 FROM scanner_passes WHERE id=$1 AND org_id=$2 FOR SHARE`, *dc.passID, dc.d.OrgID)
	return err
}

// pickUndoTarget is the entry an undo takes back, nil when there is none:
// for a pass device its own named record (named), when it is a live entry;
// for an organizer device the LATEST live app entry of the ticket, of any
// device. recs are in fold order (effective_at, id).
func pickUndoTarget(recs []gen.ScannerTicketScanRow, isPass bool, named *uuid.UUID) *gen.ScannerTicketScanRow {
	if isPass {
		if named == nil {
			return nil
		}
		for i := range recs {
			x := &recs[i]
			if x.ID == *named && x.CountsAsEntry && !x.Undone {
				return x
			}
		}
		return nil
	}
	for i := len(recs) - 1; i >= 0; i-- {
		x := &recs[i]
		if x.CountsAsEntry && !x.Undone {
			return x
		}
	}
	return nil
}

func timeOrNil(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func credentialCode(rec gen.ScannerScanRow) string {
	if rec.Code != nil {
		return *rec.Code
	}
	if rec.TicketID != nil {
		return "ticket_id:" + rec.TicketID.String()
	}
	return ""
}

// writeFirstEntry writes the outbox event and the audit row of the first
// entry of a ticket, as the old scanner and MACS do.
func writeFirstEntry(ctx context.Context, tx pgx.Tx, sinks ScanSinks, dc deviceCtx, t gen.ScannerLockedTicketRow, rec gen.ScannerScanRow, usedAt time.Time) error {
	if sinks.Outbox != nil {
		if err := sinks.Outbox.Append(ctx, tx, outbox.Event{
			AggregateType: "ticket",
			AggregateID:   t.ID.String(),
			EventType:     TicketScannedEventType,
			Payload: map[string]any{
				"ticket_id":        t.ID.String(),
				"session_id":       t.SessionID.String(),
				"event_id":         t.EventID.String(),
				"org_id":           dc.d.OrgID.String(),
				"credential_code":  credentialCode(rec),
				"scanned_at":       usedAt.UTC().Format(time.RFC3339),
				"result":           "admitted",
				"gate":             dc.gate,
				"device_id":        dc.d.ID.String(),
				"scan_record_id":   rec.ID.String(),
				"source":           ScanSource,
				"scanner_label":    dc.controller,
				"external_scan_id": rec.ScanID.String(),
				"system_ticket_id": t.SystemTicketID,
				"first_admission":  true,
				"vip":              t.VIP,
			},
		}); err != nil {
			return fmt.Errorf("scannerapp: outbox: %w", err)
		}
	}
	return writeAudit(ctx, tx, sinks, dc, AuditActionAdmitted, rec, map[string]any{
		"scanned_at": usedAt.UTC().Format(time.RFC3339),
	})
}

// writeAudit writes one audit row of the scan path in tx, the device as the
// actor and the ticket as the resource.
func writeAudit(ctx context.Context, tx pgx.Tx, sinks ScanSinks, dc deviceCtx, action string, rec gen.ScannerScanRow, extra map[string]any) error {
	if sinks.Audit == nil {
		return nil
	}
	md := map[string]any{
		"org_id":          dc.d.OrgID.String(),
		"source":          ScanSource,
		"scan_record_id":  rec.ID.String(),
		"scan_id":         rec.ScanID.String(),
		"kind":            rec.Kind,
		"verdict":         rec.Verdict,
		"reason":          deref(rec.Reason),
		"offline":         rec.Offline,
		"gate":            dc.gate,
		"controller_name": dc.controller,
	}
	if rec.Decision != nil {
		md["decision"] = *rec.Decision
	}
	if rec.TargetID != nil {
		md["target_record_id"] = rec.TargetID.String()
	}
	for k, v := range extra {
		md[k] = v
	}
	resType, resID := "scanner_device", dc.d.ID.String()
	if rec.TicketID != nil {
		resType, resID = "ticket", rec.TicketID.String()
	}
	if err := sinks.Audit.WriteTx(ctx, tx, audit.Event{
		OccurredAt:   rec.ReceivedAt.UTC(),
		ActorType:    auditActorDevice,
		ActorID:      dc.d.ID.String(),
		Action:       action,
		ResourceType: resType,
		ResourceID:   resID,
		RequestID:    sinks.RequestID,
		TraceID:      sinks.TraceID,
		IP:           sinks.IP,
		Metadata:     md,
	}); err != nil {
		return fmt.Errorf("scannerapp: audit: %w", err)
	}
	return nil
}

// appendConflictEvents writes the outbox event of every record that became a
// conflict with this write: a record that was not flagged before (the new
// record itself, or an earlier entry that arrived late and pushed a stored
// one to second place). The Telegram leg sends the message after the commit
// and claims it once per record, so the scan answer never waits for it.
func appendConflictEvents(ctx context.Context, tx pgx.Tx, sinks ScanSinks, dc deviceCtx, t gen.ScannerLockedTicketRow, h ticketHistory, conflicts []uuid.UUID) error {
	if sinks.Outbox == nil || len(conflicts) == 0 {
		return nil
	}
	already := map[uuid.UUID]bool{}
	for _, r := range h.recs {
		if r.Conflict {
			already[r.ID] = true
		}
	}
	for _, id := range conflicts {
		if already[id] {
			continue
		}
		if err := sinks.Outbox.Append(ctx, tx, outbox.Event{
			AggregateType: "ticket",
			AggregateID:   t.ID.String(),
			EventType:     ScanConflictEventType,
			Payload: map[string]any{
				"ticket_id":      t.ID.String(),
				"session_id":     t.SessionID.String(),
				"event_id":       t.EventID.String(),
				"org_id":         dc.d.OrgID.String(),
				"scan_record_id": id.String(),
				"source":         ScanSource,
			},
		}); err != nil {
			return fmt.Errorf("scannerapp: outbox: %w", err)
		}
	}
	return nil
}
