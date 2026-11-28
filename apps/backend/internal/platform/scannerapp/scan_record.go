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

func recordOne(ctx context.Context, db TxDB, dc deviceCtx, in ScanInput, sinks ScanSinks, received time.Time) (ScanResult, error) {
	q := gen.New(db)
	if prev, err := q.GetScannerScan(ctx, dc.d.ID, in.ScanID); err == nil {
		return replay(ctx, db, dc, in, prev)
	} else if !noRows(err) {
		return ScanResult{}, fmt.Errorf("scannerapp: read scan: %w", err)
	}

	offline := in.Offline != nil
	eff, suspect := RecordTime(offline, in.ClockSynced, in.ScannedAt.UTC(), received, dc.createdAt)
	id, err := uuid.NewV7()
	if err != nil {
		return ScanResult{}, fmt.Errorf("scannerapp: new record id: %w", err)
	}
	rec := gen.ScannerScanRow{
		ID: id, OrgID: dc.d.OrgID, DeviceID: dc.d.ID, PassID: dc.passID, ScanID: in.ScanID, Kind: in.Kind,
		Code: strPtr(strings.TrimSpace(in.Code)), Decision: strPtr(in.Decision),
		ScannedAt: in.ScannedAt.UTC(), ReceivedAt: received, EffectiveAt: eff,
		ClockSynced: in.ClockSynced, TimeSuspect: suspect, Offline: offline,
		Gate: dc.gate, ControllerName: dc.controller,
	}
	if in.Kind != ScanEntry && in.Kind != ScanExit && in.Kind != ScanCheck {
		rec.Code = nil
	}
	if offline {
		rec.OfflineVerdict, rec.OfflineReason = &in.Offline.Verdict, strPtr(in.Offline.Reason)
	}

	// A question of a closed pass is not looked at.
	if dc.d.State == StateUploadOnly && !offline {
		return insertBare(ctx, db, dc, in, rec, VerdictRefused, ScanReasonPassClosed, sinks)
	}

	r, reason, err := resolve(ctx, q, dc, in)
	if err != nil {
		return ScanResult{}, err
	}
	if reason != "" {
		return insertBare(ctx, db, dc, in, rec, VerdictRefused, reason, sinks)
	}
	if in.Kind == ScanOverride {
		rec.TargetID = &r.target.ID
		if !OverrideAllowed(deref(r.target.OfflineVerdict)) {
			rec.TicketID, rec.SessionID = r.target.TicketID, r.target.SessionID
			return insertBare(ctx, db, dc, in, rec, VerdictRefused, ScanReasonOverrideNotAllowed, sinks)
		}
		if in.Decision == DecisionDeny || r.target.TicketID == nil {
			// The decision is saved; the state of the ticket does not change.
			rec.TicketID, rec.SessionID = r.target.TicketID, r.target.SessionID
			return insertBare(ctx, db, dc, in, rec, VerdictAdmitted, "", sinks)
		}
	}
	return recordLocked(ctx, db, dc, in, rec, r, sinks)
}

// resolve finds the ticket (or target) of a record; a non-empty reason is a
// refusal answered without a ticket lock.
func resolve(ctx context.Context, q *gen.Queries, dc deviceCtx, in ScanInput) (resolved, string, error) {
	var r resolved
	inScope := func(ticketID uuid.UUID) (bool, error) {
		s, err := q.ScannerTicketInScope(ctx, ticketID, dc.d.OrgID, in.SessionIDs, dc.passID)
		if noRows(err) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("scannerapp: check ticket scope: %w", err)
		}
		r.ticketID, r.sessionID, r.found = ticketID, s, true
		return true, nil
	}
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
			ok, err := inScope(*in.TicketID)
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
		r.target, r.ticketID, r.sessionID, r.found = &t, *t.TicketID, *t.SessionID, true
	case ScanOverride:
		t, err := q.GetScannerScan(ctx, dc.d.ID, *in.TargetScanID)
		if noRows(err) {
			return r, ScanReasonNotFound, nil
		}
		if err != nil {
			return r, "", fmt.Errorf("scannerapp: read override target: %w", err)
		}
		r.target = &t
		if t.TicketID != nil && t.SessionID != nil {
			r.ticketID, r.sessionID, r.found = *t.TicketID, *t.SessionID, true
		}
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
		return replayStored(ctx, db, dc, in)
	}
	res := ScanResult{ScanID: in.ScanID, Kind: in.Kind, Verdict: verdict, Reason: reason, TimeSuspect: rec.TimeSuspect}
	if rec.TicketID == nil {
		return res, nil
	}
	return finishResult(ctx, db, dc, res, *rec.TicketID, rec.ReceivedAt, rec.ReceivedAt)
}

func replayStored(ctx context.Context, db TxDB, dc deviceCtx, in ScanInput) (ScanResult, error) {
	prev, err := gen.New(db).GetScannerScan(ctx, dc.d.ID, in.ScanID)
	if err != nil {
		return ScanResult{}, fmt.Errorf("scannerapp: read repeated scan: %w", err)
	}
	return replay(ctx, db, dc, in, prev)
}

// errRepeat leaves the transaction of a record that turned out to be a
// repeat; the stored record is answered after the rollback.
var errRepeat = errors.New("scannerapp: repeated scan")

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
		return replayStored(ctx, db, dc, in)
	}
	if err != nil {
		return ScanResult{}, err
	}
	res := ScanResult{
		ScanID: in.ScanID, Kind: in.Kind, Verdict: out.rec.Verdict, Reason: deref(out.rec.Reason),
		Marked: out.rec.Marked, Conflict: out.conflict, TimeSuspect: out.rec.TimeSuspect,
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

func decideLocked(ctx context.Context, tx pgx.Tx, dc deviceCtx, in ScanInput, rec gen.ScannerScanRow, r resolved, sinks ScanSinks) (lockedOutcome, error) {
	q := gen.New(tx)
	out := lockedOutcome{ruleAt: rec.ReceivedAt}
	if rec.Offline {
		out.ruleAt = rec.EffectiveAt
	}
	if err := q.KeyShareScannerSession(ctx, r.sessionID); err != nil {
		return out, fmt.Errorf("scannerapp: lock session: %w", err)
	}
	t, err := q.LockScannerTicket(ctx, r.ticketID)
	if err != nil {
		return out, fmt.Errorf("scannerapp: lock ticket: %w", err)
	}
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
	rec.TicketID, rec.SessionID = &t.ID, &t.SessionID
	before := Fold(h.foldRecords(nil), h.legacyAt)
	facts := TicketFacts{Status: t.Status, Refunded: t.Refunded, CodeRevoked: r.codeRevoked}
	g, err := gateFacts(ctx, q, dc, t.SessionID, t.TierID)
	if err != nil {
		return out, err
	}
	// ruleReason is rules 3 to 5 (status, category, window).
	ruleReason := func() string {
		if s := StatusReason(facts); s != "" {
			return s
		}
		s, _ := GateReason(g, out.ruleAt)
		return s
	}
	refuse := func(reason string) { rec.Verdict, rec.Reason = VerdictRefused, &reason }
	admit := func(marked bool) { rec.Verdict, rec.Reason, rec.Marked = VerdictAdmitted, nil, marked }
	// asEntryFact judges a record that counts as an entry whatever the
	// rules say (a fact of entry, or an admitting override): a double pass
	// is already_used and a conflict; otherwise it changed the state and a
	// broken rule is still answered.
	asEntryFact := func() {
		rec.CountsAsEntry = true
		after := Fold(append(h.foldRecords(nil), FoldRecord{ID: rec.ID, At: rec.EffectiveAt, Entry: true}), h.legacyAt)
		if after.Conflicts[rec.ID] {
			refuse(ScanReasonAlreadyUsed)
			rec.Conflict = true
			out.firstEntry = h.firstEntry(after, &rec)
			return
		}
		rec.Marked = true
		if s := ruleReason(); s != "" {
			rec.Verdict, rec.Reason = VerdictRefused, &s
			return
		}
		rec.Verdict = VerdictAdmitted
	}
	var undoTarget *uuid.UUID

	switch in.Kind {
	case ScanEntry, ScanManual, ScanCheck:
		if rec.Offline && in.Offline.Verdict == OfflineAdmitted && in.Kind != ScanCheck {
			asEntryFact()
			break
		}
		switch s := ruleReason(); {
		case s != "":
			refuse(s)
		case before.Inside:
			refuse(ScanReasonAlreadyUsed)
			out.firstEntry = h.firstEntry(before, nil)
		default:
			// A question of entry or manual mark changes the state; a check
			// and a fact the phone refused do not.
			changes := in.Kind != ScanCheck && !rec.Offline
			admit(changes)
			rec.CountsAsEntry = changes
		}
	case ScanExit:
		exitRules, err := q.ScannerSessionRules(ctx, t.SessionID, nil, nil)
		if err != nil {
			return out, fmt.Errorf("scannerapp: read session rules: %w", err)
		}
		switch s := StatusReason(facts); {
		case !exitRules.ScanExitEnabled:
			refuse(ScanReasonExitDisabled)
		case s != "":
			refuse(s)
		case !before.Inside:
			refuse(ScanReasonNotInside)
		default:
			admit(true)
		}
	case ScanUndo:
		target := pickUndoTarget(h, dc, r)
		switch {
		case target == nil:
			refuse(ScanReasonNothingToUndo)
		case dc.d.Kind == KindPass && out.ruleAt.Sub(target.EffectiveAt) > PassUndoWindow:
			refuse(ScanReasonUndoTooLate)
		default:
			admit(true)
			id := target.ID
			rec.TargetID, undoTarget = &id, &id
		}
	case ScanOverride:
		asEntryFact()
	}

	inserted, err := q.InsertScannerScan(ctx, rec)
	if err != nil {
		return out, fmt.Errorf("scannerapp: insert scan: %w", err)
	}
	if !inserted {
		return out, errRepeat
	}

	// Fold again with the new record and write the state.
	skip := map[uuid.UUID]bool{}
	if undoTarget != nil {
		skip[*undoTarget] = true
	}
	final := h.foldRecords(skip)
	if rec.CountsAsEntry || (rec.Kind == ScanExit && rec.Verdict == VerdictAdmitted) {
		final = append(final, FoldRecord{ID: rec.ID, At: rec.EffectiveAt, Entry: rec.CountsAsEntry,
			Exit: rec.Kind == ScanExit && rec.Verdict == VerdictAdmitted})
	}
	st := Fold(final, h.legacyAt)
	out.conflict = st.Conflicts[rec.ID]
	if err := q.SetScannerScanConflicts(ctx, t.ID, st.ConflictIDs()); err != nil {
		return out, fmt.Errorf("scannerapp: write conflicts: %w", err)
	}
	var appFirst *uuid.UUID
	if st.AppFirstAt != nil {
		v := st.AppFirstID
		appFirst = &v
	}
	if err := q.UpdateScannerTicketState(ctx, t.ID, appFirst, st.AppFirstAt, st.Inside, rec.ReceivedAt); err != nil {
		return out, fmt.Errorf("scannerapp: write ticket state: %w", err)
	}
	used := ProjectUsedAt(h.legacyAt, st)
	if _, err := q.SetScannerTicketUsedAt(ctx, t.ID, used, rec.ReceivedAt); err != nil {
		return out, fmt.Errorf("scannerapp: write used_at: %w", err)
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

// pickUndoTarget is the entry an undo takes back, nil when there is none:
// for a pass device its own named record, when it is a live entry; for an
// organizer device the LATEST live app entry of the ticket, of any device.
func pickUndoTarget(h ticketHistory, dc deviceCtx, r resolved) *gen.ScannerTicketScanRow {
	if dc.d.Kind == KindPass {
		if r.target == nil {
			return nil
		}
		for i := range h.recs {
			x := &h.recs[i]
			if x.ID == r.target.ID && x.CountsAsEntry && !x.Undone {
				return x
			}
		}
		return nil
	}
	for i := len(h.recs) - 1; i >= 0; i-- {
		x := &h.recs[i]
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
