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
}

// OfflineDecision is the decision a phone took without the server.
type OfflineDecision struct {
	Verdict string // OfflineAdmitted | OfflineRefused | OfflineNeedsDecision
	Reason  string
}

// ValidateScan checks one record for a device of kind deviceKind
// (KindOrganizer or KindPass). Any problem is ErrInvalidScan.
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
		c := strings.TrimSpace(in.Code)
		if c == "" || utf8.RuneCountInString(c) > MaxScanCodeLen || !utf8.ValidString(c) || strings.ContainsRune(c, 0) {
			return bad("code")
		}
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
	ScanID      uuid.UUID
	Kind        string
	Verdict     string
	Reason      string
	Marked      bool
	Replayed    bool
	Conflict    bool
	TimeSuspect bool
	Ticket      *TicketCard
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
		res, err := recordOne(ctx, db, dc, in, sinks, now().UTC())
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
func replay(ctx context.Context, db gen.DBTX, dc deviceCtx, in ScanInput, prev gen.ScannerScanRow) (ScanResult, error) {
	res := ScanResult{
		ScanID: in.ScanID, Kind: in.Kind, Verdict: prev.Verdict, Reason: deref(prev.Reason),
		Marked: prev.Marked, Replayed: true, Conflict: prev.Conflict, TimeSuspect: prev.TimeSuspect,
	}
	if prev.TicketID == nil {
		return res, nil
	}
	ruleAt := prev.ReceivedAt
	if prev.Offline {
		ruleAt = prev.EffectiveAt
	}
	return finishResult(ctx, db, dc, res, *prev.TicketID, ruleAt, prev.ReceivedAt)
}

// finishResult adds the card, the counters and the details of the reason
// to the answer about ticketID. ruleAt is the time the rules were judged at,
// now the time of the answer.
func finishResult(ctx context.Context, db gen.DBTX, dc deviceCtx, res ScanResult, ticketID uuid.UUID, ruleAt, now time.Time) (ScanResult, error) {
	q := gen.New(db)
	card, err := q.GetScannerTicketCard(ctx, ticketID)
	if err != nil {
		return res, fmt.Errorf("scannerapp: read ticket card: %w", err)
	}
	res.Ticket = buildCard(card, dc.showNames)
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
		gates, err := allowedGates(ctx, q, dc, card.SessionID, card.TierID, now)
		if err != nil {
			return res, err
		}
		res.AllowedGates = gates
	case ScanReasonDoorsNotOpen:
		g, err := gateFacts(ctx, q, dc, card.SessionID, card.TierID)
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
		Category: r.Category, VIP: r.VIP,
	}
	if r.OrderSystemID != nil {
		s := strconv.FormatInt(*r.OrderSystemID, 10)
		c.OrderNumber = &s
	}
	parts := make([]string, 0, 3)
	for _, p := range []*string{r.SeatSector, r.SeatRow, r.SeatNumber} {
		if p != nil && strings.TrimSpace(*p) != "" {
			parts = append(parts, strings.TrimSpace(*p))
		}
	}
	if len(parts) > 0 {
		s := strings.Join(parts, ", ")
		c.Seat = &s
	}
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

// gateFacts reads the rules 4 and 5 of a date for the device.
func gateFacts(ctx context.Context, q *gen.Queries, dc deviceCtx, sessionID uuid.UUID, tierID *uuid.UUID) (GateFacts, error) {
	r, err := q.ScannerSessionRules(ctx, sessionID, dc.passID, tierID)
	if err != nil {
		return GateFacts{}, fmt.Errorf("scannerapp: read session rules: %w", err)
	}
	g := GateFacts{IsPass: dc.passID != nil, DoorsOpenAt: r.DoorsOpenAt, TierInPass: r.TierInPass, PassValidFrom: dc.validFrom}
	if r.PassAllTiers != nil {
		g.PassAllTiers = *r.PassAllTiers
	}
	return g, nil
}

// allowedGates lists the other open passes of the date that take the
// category; never nil.
func allowedGates(ctx context.Context, q *gen.Queries, dc deviceCtx, sessionID uuid.UUID, tierID *uuid.UUID, now time.Time) ([]string, error) {
	except := uuid.Nil
	if dc.passID != nil {
		except = *dc.passID
	}
	gates, err := q.ScannerAllowedGates(ctx, dc.d.OrgID, sessionID, tierID, except, now)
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
}

func loadHistory(ctx context.Context, q *gen.Queries, ticketID, orgID uuid.UUID) (ticketHistory, error) {
	var h ticketHistory
	st, err := q.GetScannerTicketState(ctx, ticketID)
	switch {
	case err == nil:
		h.legacyAt = st.LegacyUsedAt
	case noRows(err):
		// No app record yet: tickets.used_at is still the legacy value.
		used, err := q.GetScannerTicketUsedAt(ctx, ticketID)
		if err != nil {
			return h, fmt.Errorf("scannerapp: read used_at: %w", err)
		}
		h.legacyAt = used
	default:
		return h, fmt.Errorf("scannerapp: read ticket state: %w", err)
	}
	se, err := q.FirstAdmittedScanEventOfTicket(ctx, ticketID, orgID)
	switch {
	case err == nil:
		if h.legacyAt == nil || se.ScannedAt.Before(*h.legacyAt) || se.ScannedAt.Equal(*h.legacyAt) {
			at := se.ScannedAt
			h.legacyAt, h.legacyGate = &at, se.Gate
		}
	case !noRows(err):
		return h, fmt.Errorf("scannerapp: read legacy entry: %w", err)
	}
	if h.recs, err = q.ListScannerScansOfTicket(ctx, ticketID); err != nil {
		return h, fmt.Errorf("scannerapp: read ticket records: %w", err)
	}
	return h, nil
}

// foldRecords turns the stored records into fold input, leaving out the
// undone ones and the ones in skip.
func (h ticketHistory) foldRecords(skip map[uuid.UUID]bool) []FoldRecord {
	out := make([]FoldRecord, 0, len(h.recs))
	for _, r := range h.recs {
		if r.Undone || skip[r.ID] {
			continue
		}
		fr := FoldRecord{ID: r.ID, At: r.EffectiveAt, Entry: r.CountsAsEntry,
			Exit: r.Kind == ScanExit && r.Verdict == VerdictAdmitted}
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
	return h.firstEntry(Fold(h.foldRecords(nil), h.legacyAt), nil), nil
}
