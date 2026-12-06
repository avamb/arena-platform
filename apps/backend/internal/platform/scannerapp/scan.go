package scannerapp

// scan.go — the records of the door-control app (spec 69 appendix C, MA-14):
// the input, its validation, the answer and the batch.
//
// Every record of a batch is written in its own transaction and answered in
// request order, one result per record with the same scan_id: a repeat of a
// stored scan_id, a pass_closed and a not_found answer too. A database
// failure stops the batch (the caller answers 500); what was written stays
// and is answered as a repeat when the phone sends the batch again.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/outbox"
)

// ErrInvalidScan: a record of a batch lacks a field its kind needs or
// carries a value of the wrong shape. The whole batch is refused and
// nothing is written.
var ErrInvalidScan = errors.New("scannerapp: invalid scan record")

// ErrScanIdentityMismatch means a scan id was reused for another exit fact.
// It must never be treated as an acknowledgement of that fact.
var ErrScanIdentityMismatch = errors.New("scannerapp: scan identity mismatch")

// ScanInput is one record of a batch.
type ScanInput struct {
	ScanID     uuid.UUID
	Kind       string
	SessionIDs []uuid.UUID
	// Code is the read string, for entry, exit and check.
	Code string
	// TicketID is for manual, and for undo of an organizer device.
	TicketID *uuid.UUID
	// TargetScanID is for undo (the own entry) and override (the record the
	// decision is about).
	TargetScanID *uuid.UUID
	// Decision is admit or deny, for override.
	Decision  string
	ScannedAt time.Time
	// ClockSynced is false when the phone never synced its clock.
	ClockSynced bool
	// Offline is set for a fact from the queue: what the phone decided.
	Offline *OfflineDecision
	// StrictExitReplay is set only by the versioned offline-exit route.
	StrictExitReplay bool
}

// OfflineDecision is the decision a phone took without the server.
type OfflineDecision struct {
	Verdict string // OfflineAdmitted | OfflineRefused | OfflineNeedsDecision
	Reason  string
}

// ValidateScan checks one record for a device of kind deviceKind
// (KindOrganizer or KindPass). Any problem of the record's structure is
// ErrInvalidScan. The read code is not checked here: a record whose only
// fault is its code is stored and answered not_found (StoredScanCode), so
// one bad read never blocks the queue of a phone.
func ValidateScan(in ScanInput, deviceKind string) error {
	bad := func(what string) error { return fmt.Errorf("%w: %s", ErrInvalidScan, what) }
	if in.ScanID == uuid.Nil {
		return bad("scan_id")
	}
	if len(in.SessionIDs) == 0 || len(in.SessionIDs) > MaxScanSessions {
		return bad("session_ids")
	}
	for _, s := range in.SessionIDs {
		if s == uuid.Nil {
			return bad("session_ids")
		}
	}
	if in.ScannedAt.IsZero() {
		return bad("scanned_at")
	}
	switch in.Kind {
	case ScanEntry, ScanExit, ScanCheck:
		// The code is judged by StoredScanCode when the record is written.
	case ScanManual:
		if in.TicketID == nil || *in.TicketID == uuid.Nil {
			return bad("ticket_id")
		}
	case ScanUndo:
		hasTarget := in.TargetScanID != nil && *in.TargetScanID != uuid.Nil
		hasTicket := in.TicketID != nil && *in.TicketID != uuid.Nil
		if deviceKind == KindPass && !hasTarget {
			return bad("target_scan_id")
		}
		if deviceKind != KindPass && !hasTarget && !hasTicket {
			return bad("ticket_id or target_scan_id")
		}
	case ScanOverride:
		if in.TargetScanID == nil || *in.TargetScanID == uuid.Nil {
			return bad("target_scan_id")
		}
		if in.Decision != DecisionAdmit && in.Decision != DecisionDeny {
			return bad("decision")
		}
	default:
		return bad("kind")
	}
	if o := in.Offline; o != nil {
		switch o.Verdict {
		case OfflineAdmitted, OfflineRefused, OfflineNeedsDecision:
		default:
			return bad("offline.verdict")
		}
		if utf8.RuneCountInString(o.Reason) > MaxScanReasonLen || !utf8.ValidString(o.Reason) || strings.ContainsRune(o.Reason, 0) {
			return bad("offline.reason")
		}
	}
	return nil
}

// ScanResult is the answer to one record.
type ScanResult struct {
	ScanID           uuid.UUID
	Kind             string
	Verdict          string
	Reason           string
	Marked           bool
	Replayed         bool
	Conflict         bool
	DecisionMismatch bool
	TimeSuspect      bool
	Ticket           *TicketCard
	// FirstEntry is set for already_used.
	FirstEntry *FirstEntry
	// AllowedGates is set for wrong_gate (never nil then).
	AllowedGates []string
	// OpensAt is set for doors_not_open.
	OpensAt *time.Time
	// Counters are the counters of the ticket's date after the record.
	Counters *Counters
}

// TicketCard is the ticket as the controller sees it. HolderName is nil
// when the device may not see names (a pass without show_guest_names); the
// e-mail and the phone of a guest are never on it.
type TicketCard struct {
	TicketID        uuid.UUID
	Number          string
	OrderNumber     *string
	SessionID       uuid.UUID
	Category        *string
	Seat            *string
	VIP             bool
	Message         *string
	OrderPosition   *OrderPosition
	OrderNotEntered *int64
	HolderName      *string
}

// OrderPosition is "ticket Index of Total" of the order.
type OrderPosition struct {
	Index int64
	Total int64
}

// FirstEntry is the first pass of a ticket.
type FirstEntry struct {
	At             time.Time
	Gate           string
	ControllerName string
}

// ScanSinks are where a scan writes besides its tables: the outbox event of
// a first entry and the audit rows. A nil writer switches that part off.
// RequestID, TraceID and IP go into the audit rows.
type ScanSinks struct {
	Outbox    outbox.Writer
	Audit     audit.Writer
	RequestID string
	TraceID   string
	IP        string
	Logger    *slog.Logger
}

// Audit and outbox names of the scan path.
const (
	// ScanSource is the source of the app in the outbox payload, the audit
	// metadata and the session summary.
	ScanSource = "arena_app"
	// TicketScannedEventType is the outbox event of a first entry, the one
	// the old scanner and MACS emit.
	TicketScannedEventType = "v1.ticket.scanned"
	// ScanConflictEventType is the outbox event of an entry that is not the
	// first of its ticket (spec 69 MA-18); one per record that became a
	// conflict.
	ScanConflictEventType = "v1.scanner.double_entry"
	// AuditActionAdmitted is the audit action of a first entry.
	AuditActionAdmitted = "v1.ticket.admitted"
	// AuditActionUndo is the audit action of an undo of a mark.
	AuditActionUndo = "v1.scanner_app.scan_undo"
	// AuditActionOverride is the audit action of a controller decision.
	AuditActionOverride = "v1.scanner_app.scan_override"
	auditActorDevice    = "device"
)

// deviceCtx is what the scan path knows about the device, read once.
type deviceCtx struct {
	d          Device
	createdAt  time.Time
	gate       string
	controller string
	passID     *uuid.UUID
	validFrom  *time.Time
	showNames  bool
}

func loadDeviceCtx(ctx context.Context, db gen.DBTX, d Device) (deviceCtx, error) {
	r, err := gen.New(db).GetScannerDeviceScanContext(ctx, d.ID, d.OrgID)
	if err != nil {
		return deviceCtx{}, fmt.Errorf("scannerapp: read device: %w", err)
	}
	dc := deviceCtx{d: d, createdAt: r.CreatedAt, gate: r.Label, controller: r.ControllerName, showNames: d.Kind != KindPass}
	if d.Kind == KindPass {
		dc.passID = devicePass(d)
		if r.PassLabel != nil {
			dc.gate = *r.PassLabel
		}
		if r.PassKind != nil && *r.PassKind == PassKindStandard {
			dc.validFrom = r.PassValidFrom
		}
		dc.showNames = r.ShowGuestNames
	}
	return dc, nil
}

// RecordScans writes the records of one batch of device d, in request order,
// each in its own transaction of db, and answers one result per record.
// now is the server clock (received_at of each record). The records must
// have passed ValidateScan. An error is a database failure: the records
// before it are written.
func RecordScans(ctx context.Context, db TxDB, d Device, scans []ScanInput, sinks ScanSinks, now func() time.Time) ([]ScanResult, error) {
	if sinks.Logger == nil {
		sinks.Logger = slog.Default()
	}
	if now == nil {
		now = time.Now
	}
	dc, err := loadDeviceCtx(ctx, db, d)
	if err != nil {
		return nil, err
	}
	out := make([]ScanResult, 0, len(scans))
	for _, in := range scans {
		// Times are kept at the precision of timestamptz, so a time compared
		// in Go equals the one read back from the database.
		res, err := recordOne(ctx, db, dc, in, sinks, now().UTC().Truncate(time.Microsecond))
		if err != nil {
			return nil, err
		}
		out = append(out, res)
	}
	return out, nil
}

func noRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// replay answers a record the device already stored: the stored verdict,
// reason and marked; the current conflict and time_suspect; the current card,
// counters and details.
func replay(ctx context.Context, db gen.DBTX, dc deviceCtx, in ScanInput, prev gen.ScannerScanRow, now time.Time) (ScanResult, error) {
	if in.StrictExitReplay {
		code, ok := StoredScanCode(in.Code)
		if prev.Kind != in.Kind || !ok || code == nil || prev.Code == nil || *code != *prev.Code ||
			!in.ScannedAt.UTC().Truncate(time.Microsecond).Equal(prev.ScannedAt) ||
			in.ClockSynced != prev.ClockSynced || (in.Offline != nil) != prev.Offline ||
			(in.Offline != nil && (prev.OfflineVerdict == nil || in.Offline.Verdict != *prev.OfflineVerdict || in.Offline.Reason != deref(prev.OfflineReason))) {
			return ScanResult{}, ErrScanIdentityMismatch
		}
		// A ticket-bound record must still name that date. A bare record has
		// no persisted session scope, so a replay cannot prove its identity.
		if prev.SessionID == nil {
			return ScanResult{}, ErrScanIdentityMismatch
		}
		found := false
		for _, id := range in.SessionIDs {
			if id == *prev.SessionID {
				found = true
				break
			}
		}
		if !found {
			return ScanResult{}, ErrScanIdentityMismatch
		}
	}
	res := ScanResult{
		ScanID: in.ScanID, Kind: in.Kind, Verdict: prev.Verdict, Reason: deref(prev.Reason),
		Marked: prev.Marked, Replayed: true, Conflict: prev.Conflict, DecisionMismatch: exitDecisionMismatch(prev), TimeSuspect: prev.TimeSuspect,
	}
	if prev.TicketID == nil {
		return res, nil
	}
	return finishResult(ctx, db, dc, res, *prev.TicketID, ruleTime(prev.Offline, prev.ReceivedAt, prev.EffectiveAt), now)
}

// exitDecisionMismatch is derived from the stored record, so a replay cannot
// change the original result by supplying different request fields.
func exitDecisionMismatch(rec gen.ScannerScanRow) bool {
	if rec.Kind != ScanExit || !rec.Offline || rec.OfflineVerdict == nil {
		return false
	}
	switch *rec.OfflineVerdict {
	case OfflineAdmitted:
		return rec.Verdict == VerdictRefused
	case OfflineRefused:
		return rec.Verdict == VerdictAdmitted
	default:
		return false
	}
}

// ruleTime is the time the rules judge a record at: the server time for a
// question, the order time for a fact from the queue.
func ruleTime(offline bool, received, effective time.Time) time.Time {
	if offline {
		return effective
	}
	return received
}

// finishResult adds the card, the counters and the details of the reason
// to the answer about ticketID. ruleAt is the time the rules were judged at,
// now the time of the answer.
func finishResult(ctx context.Context, db gen.DBTX, dc deviceCtx, res ScanResult, ticketID uuid.UUID, ruleAt, now time.Time) (ScanResult, error) {
	q := gen.New(db)
	card, err := q.GetScannerTicketCard(ctx, ticketID, dc.d.State == StateActive, dc.passID)
	if err != nil {
		return res, fmt.Errorf("scannerapp: read ticket card: %w", err)
	}
	res.Ticket = buildCard(card, dc.showNames)
	// Replays and wrong-gate responses may refer to a ticket outside the
	// device's current scope. Never expose the private message there.
	scope, scopeErr := loadCopyScope(ctx, db, dc.d, card.SessionID, now)
	if scopeErr != nil && !errors.Is(scopeErr, ErrSessionNotFound) {
		return res, scopeErr
	}
	allowed := false
	if dc.d.State == StateActive && scopeErr == nil {
		allowed, err = q.ScannerPassTicketAllowed(ctx, scope.passID, card.SessionID, card.TierID, card.SeatKey, ticketID)
		if err != nil {
			return res, fmt.Errorf("scannerapp: check message scope: %w", err)
		}
	}
	if !allowed {
		res.Ticket.Message = nil
	}
	counters, err := SessionCounters(ctx, db, []uuid.UUID{card.SessionID})
	if err != nil {
		return res, err
	}
	c := counters[card.SessionID]
	c.SessionID = card.SessionID
	res.Counters = &c
	switch res.Reason {
	case ScanReasonAlreadyUsed:
		fe, err := currentFirstEntry(ctx, q, ticketID, dc.d.OrgID)
		if err != nil {
			return res, err
		}
		res.FirstEntry = fe
	case ScanReasonWrongGate:
		gates, err := allowedGates(ctx, q, dc, card.SessionID, card.TierID, now, ticketID)
		if err != nil {
			return res, err
		}
		res.AllowedGates = gates
	case ScanReasonDoorsNotOpen:
		g, err := gateFacts(ctx, q, dc, card.SessionID, card.TierID, ticketID)
		if err != nil {
			return res, err
		}
		_, res.OpensAt = GateReason(g, ruleAt)
	}
	return res, nil
}

func buildCard(r gen.ScannerTicketCardRow, showNames bool) *TicketCard {
	c := &TicketCard{
		TicketID: r.TicketID, Number: strconv.FormatInt(r.SystemTicketID, 10), SessionID: r.SessionID,
		Category: r.Category, VIP: r.VIP, Message: r.Message,
	}
	if r.OrderSystemID != nil {
		s := strconv.FormatInt(*r.OrderSystemID, 10)
		c.OrderNumber = &s
	}
	c.Seat = seatLine(r.SeatSector, r.SeatRow, r.SeatNumber)
	if r.OrderID != nil {
		c.OrderPosition = &OrderPosition{Index: r.OrderIndex, Total: r.OrderTotal}
		n := r.OrderNotEntered
		c.OrderNotEntered = &n
	}
	if showNames && r.HolderName != nil {
		h := *r.HolderName
		c.HolderName = &h
	}
	return c
}

// seatLine is the seat of a ticket as one line ("sector, row, seat"), the
// blank parts left out; nil for a ticket without a seat. The card of a scan
// answer and the offline copy show the same line.
func seatLine(sector, row, number *string) *string {
	parts := make([]string, 0, 3)
	for _, p := range []*string{sector, row, number} {
		if p != nil && strings.TrimSpace(*p) != "" {
			parts = append(parts, strings.TrimSpace(*p))
		}
	}
	if len(parts) == 0 {
		return nil
	}
	s := strings.Join(parts, ", ")
	return &s
}

// gateFacts reads the rules 4 and 5 of a date for the device.
func gateFacts(ctx context.Context, q *gen.Queries, dc deviceCtx, sessionID uuid.UUID, tierID *uuid.UUID, ticketID uuid.UUID) (GateFacts, error) {
	r, err := q.ScannerSessionRules(ctx, sessionID, dc.passID, tierID, ticketID)
	if err != nil {
		return GateFacts{}, fmt.Errorf("scannerapp: read session rules: %w", err)
	}
	return gateFactsOf(dc, r), nil
}

// gateFactsOf turns the rules of a date into the facts of rules 4 and 5.
func gateFactsOf(dc deviceCtx, r gen.ScannerSessionRulesRow) GateFacts {
	g := GateFacts{IsPass: dc.passID != nil, DoorsOpenAt: r.DoorsOpenAt, TierInPass: r.TierInPass, PassValidFrom: dc.validFrom}
	if r.PassAllTiers != nil {
		g.PassAllTiers = *r.PassAllTiers
	}
	return g
}

// allowedGates lists the other open passes of the date that take the
// category; never nil.
func allowedGates(ctx context.Context, q *gen.Queries, dc deviceCtx, sessionID uuid.UUID, tierID *uuid.UUID, now time.Time, ticketID uuid.UUID) ([]string, error) {
	except := uuid.Nil
	if dc.passID != nil {
		except = *dc.passID
	}
	gates, err := q.ScannerAllowedGates(ctx, dc.d.OrgID, sessionID, tierID, except, now, ticketID)
	if err != nil {
		return nil, fmt.Errorf("scannerapp: read allowed gates: %w", err)
	}
	if gates == nil {
		gates = []string{}
	}
	return gates, nil
}

// ticketHistory is everything the fold of one ticket reads.
type ticketHistory struct {
	recs       []gen.ScannerTicketScanRow
	legacyAt   *time.Time
	legacyGate string
	// absorbLegacy is set when tickets.used_at was written outside the app
	// after the state row was made (an old path stamps an empty used_at, for
	// example after an undo of the app): the new legacy_used_at to store.
	absorbLegacy *time.Time
}

// legacyEntry is the entry of a ticket recorded outside the app, the
// virtual entry of the fold that no undo takes back: the earliest of the
// stored legacy_used_at and the first admitted scan event. Without a state
// row (hasState false) tickets.used_at is still the legacy value. With one,
// a used_at earlier than the app's own projection (least of the legacy entry
// and appFirst) was written by an old path after the row was made: it joins
// the legacy entry, and absorb is the legacy_used_at to store. For a ticket
// that is not active (active false) the app never writes used_at, so a
// used_at that differs from the projection may be a stale projection of the
// app from when the ticket was active: it is not absorbed.
func legacyEntry(hasState, active bool, stored, appFirst, usedAt, firstScanEvent *time.Time) (at, absorb *time.Time) {
	if !hasState {
		return earliest(usedAt, firstScanEvent), nil
	}
	at = earliest(stored, firstScanEvent)
	if usedAt != nil && active {
		if proj := earliest(at, appFirst); proj == nil || usedAt.Before(*proj) {
			return earliest(at, usedAt), earliest(stored, usedAt)
		}
	}
	return at, nil
}

func loadHistory(ctx context.Context, q *gen.Queries, ticketID, orgID uuid.UUID) (ticketHistory, error) {
	var h ticketHistory
	st, err := q.GetScannerTicketState(ctx, ticketID)
	hasState := err == nil
	if err != nil && !noRows(err) {
		return h, fmt.Errorf("scannerapp: read ticket state: %w", err)
	}
	used, active, err := q.GetScannerTicketUsedAt(ctx, ticketID)
	if err != nil {
		return h, fmt.Errorf("scannerapp: read used_at: %w", err)
	}
	var seAt *time.Time
	se, err := q.FirstAdmittedScanEventOfTicket(ctx, ticketID, orgID)
	switch {
	case err == nil:
		seAt = &se.ScannedAt
	case !noRows(err):
		return h, fmt.Errorf("scannerapp: read legacy entry: %w", err)
	}
	h.legacyAt, h.absorbLegacy = legacyEntry(hasState, active, st.LegacyUsedAt, st.FirstEntryAt, used, seAt)
	if seAt != nil && h.legacyAt != nil && h.legacyAt.Equal(*seAt) {
		h.legacyGate = se.Gate
	}
	if h.recs, err = q.ListScannerScansOfTicket(ctx, ticketID); err != nil {
		return h, fmt.Errorf("scannerapp: read ticket records: %w", err)
	}
	return h, nil
}

// foldRecords turns the stored records into fold input, leaving out the
// undone ones and the ones in skip. Without the exit mode (exitMode false)
// exits are left out too: an entry is then once and for all, even when the
// date had the exit mode earlier.
func (h ticketHistory) foldRecords(skip map[uuid.UUID]bool, exitMode bool) []FoldRecord {
	return foldInput(h.recs, skip, exitMode)
}

// foldInput is foldRecords over plain rows.
func foldInput(recs []gen.ScannerTicketScanRow, skip map[uuid.UUID]bool, exitMode bool) []FoldRecord {
	out := make([]FoldRecord, 0, len(recs))
	for _, r := range recs {
		if r.Undone || skip[r.ID] {
			continue
		}
		fr := FoldRecord{ID: r.ID, At: r.EffectiveAt, Entry: r.CountsAsEntry,
			Exit: exitMode && r.Kind == ScanExit && r.Marked}
		if fr.Entry || fr.Exit {
			out = append(out, fr)
		}
	}
	return out
}

// firstEntry describes the first entry of a folded state.
func (h ticketHistory) firstEntry(st FoldState, extra *gen.ScannerScanRow) *FirstEntry {
	if st.FirstAt == nil {
		return nil
	}
	fe := &FirstEntry{At: st.FirstAt.UTC()}
	if st.FirstLegacy {
		fe.Gate = h.legacyGate
		return fe
	}
	for _, r := range h.recs {
		if r.ID == st.FirstID {
			fe.Gate, fe.ControllerName = r.Gate, r.ControllerName
			return fe
		}
	}
	if extra != nil && extra.ID == st.FirstID {
		fe.Gate, fe.ControllerName = extra.Gate, extra.ControllerName
	}
	return fe
}

// currentFirstEntry folds the ticket as it is now and describes its first
// entry.
func currentFirstEntry(ctx context.Context, q *gen.Queries, ticketID, orgID uuid.UUID) (*FirstEntry, error) {
	h, err := loadHistory(ctx, q, ticketID, orgID)
	if err != nil {
		return nil, err
	}
	// The first entry does not depend on exits.
	return h.firstEntry(Fold(h.foldRecords(nil, false), h.legacyAt), nil), nil
}
