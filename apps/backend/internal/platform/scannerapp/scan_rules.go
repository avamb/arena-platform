package scannerapp

// scan_rules.go — the pure parts of the scan path (spec 69 B, MA-14): the
// time of a record, the forms of a read code, and the verdict.

import (
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/barcodes/ean13"
)

// Time tolerance of a record. The numbers are a proposal of MA-14 for the
// owner to confirm.
const (
	// QuestionClockSkew: a question (a record without offline) whose phone
	// time differs from the server time by more than this is marked
	// time_suspect. Its order time is the server time anyway.
	QuestionClockSkew = 2 * time.Minute
	// FactTolerance: a fact from the queue is trusted between its lower
	// bound (see FactMaxAge) minus this and the server time plus this;
	// outside it the time is clamped into the interval and marked
	// time_suspect.
	FactTolerance = 5 * time.Minute
	// FactMaxAge: a fact from the queue is never older than this at its
	// arrival. The lower bound of a fact is the latest of the pairing of the
	// device, the arrival minus FactMaxAge and, for a pass device, the start
	// of its pass window: a phone cannot have read a code before any of
	// them, so an earlier time is a wrong clock.
	FactMaxAge = 48 * time.Hour
	// PassUndoWindow: a pass device may undo its own entry for this long
	// after it, counted to the arrival of the undo at the server (a queued
	// undo cannot stretch the term by its phone time); an organizer device
	// has no limit.
	PassUndoWindow = 15 * time.Minute
	// PassClosedTolerance: a device of a closed pass uploads the facts it
	// took while the pass was open; a fact read later than the close plus
	// this is refused pass_closed like a question and changes nothing.
	PassClosedTolerance = 5 * time.Minute
)

// Limits of a scan batch.
const (
	MaxBatchScans    = 100
	MaxScanSessions  = 20
	MaxScanCodeLen   = 512
	MaxScanReasonLen = 64
)

// Kinds of a record (scanner_scans.kind).
const (
	ScanEntry    = "entry"
	ScanExit     = "exit"
	ScanCheck    = "check"
	ScanManual   = "manual"
	ScanUndo     = "undo"
	ScanOverride = "override"
)

// Verdicts of the server.
const (
	VerdictAdmitted = "admitted"
	VerdictRefused  = "refused"
)

// Decisions the phone took itself (offline.verdict).
const (
	OfflineAdmitted      = "admitted"
	OfflineRefused       = "refused"
	OfflineNeedsDecision = "needs_decision"
)

// Decisions of an override.
const (
	DecisionAdmit = "admit"
	DecisionDeny  = "deny"
)

// Reasons of a refusal (spec 69 B.3).
const (
	ScanReasonNotFound           = "not_found"
	ScanReasonAlreadyUsed        = "already_used"
	ScanReasonRefunded           = "refunded"
	ScanReasonNonAdmitting       = "not_admission_ticket"
	ScanReasonCancelled          = "cancelled"
	ScanReasonWrongGate          = "wrong_gate"
	ScanReasonDoorsNotOpen       = "doors_not_open"
	ScanReasonSample             = "sample"
	ScanReasonExitDisabled       = "exit_disabled"
	ScanReasonNotInside          = "not_inside"
	ScanReasonUndoTooLate        = "undo_too_late"
	ScanReasonUndoNotYours       = "undo_not_yours"
	ScanReasonNothingToUndo      = "nothing_to_undo"
	ScanReasonOverrideNotAllowed = "override_not_allowed"
	ScanReasonPassClosed         = "pass_closed"
)

// RecordTime is the order time of a record and whether its time is
// suspect. A question (offline false) is ordered by the server time; its
// phone time only marks it suspect when it is more than QuestionClockSkew
// away. A fact is ordered by its phone time clamped into [lower -
// FactTolerance, received + FactTolerance], where lower is the latest of
// pairedAt, received - FactMaxAge and passValidFrom (nil for a device
// without a pass window); a clamped time is suspect. A phone that never
// synced its clock (clockSynced false) is always suspect.
func RecordTime(offline, clockSynced bool, scannedAt, receivedAt, pairedAt time.Time, passValidFrom *time.Time) (effective time.Time, suspect bool) {
	suspect = !clockSynced
	if !offline {
		d := scannedAt.Sub(receivedAt)
		if d < 0 {
			d = -d
		}
		return receivedAt, suspect || d > QuestionClockSkew
	}
	lower := pairedAt
	if oldest := receivedAt.Add(-FactMaxAge); oldest.After(lower) {
		lower = oldest
	}
	if passValidFrom != nil && passValidFrom.After(lower) {
		lower = *passValidFrom
	}
	lo, hi := lower.Add(-FactTolerance), receivedAt.Add(FactTolerance)
	if lo.After(hi) {
		// A pass window that opens after the arrival: the fact is clamped to
		// the latest time the server trusts.
		lo = hi
	}
	switch {
	case scannedAt.Before(lo):
		return lo, true
	case scannedAt.After(hi):
		return hi, true
	default:
		return scannedAt, suspect
	}
}

// FactAfterPassClosed reports whether a fact of a device of a closed pass
// was read (scannedAt, the phone time) later than the close of the pass
// (closedAt) plus PassClosedTolerance: such a fact is refused pass_closed.
func FactAfterPassClosed(scannedAt time.Time, closedAt *time.Time) bool {
	return closedAt != nil && scannedAt.After(closedAt.Add(PassClosedTolerance))
}

// StoredScanCode is the read code of a record as it is stored, and whether
// it is a code the server can look up. A code with a fault (blank, not
// UTF-8, a NUL or another control character, longer than MaxScanCodeLen
// characters) is not looked up: the record is answered not_found and does
// not fail its batch. A code that is only too long is stored cut to
// MaxScanCodeLen characters, one that cannot be stored as text is stored as
// NULL.
func StoredScanCode(code string) (stored *string, ok bool) {
	c := strings.TrimSpace(code)
	if c == "" {
		return nil, false
	}
	if !utf8.ValidString(c) || strings.IndexFunc(c, unicode.IsControl) >= 0 {
		return nil, false
	}
	if utf8.RuneCountInString(c) > MaxScanCodeLen {
		cut := []rune(c)[:MaxScanCodeLen]
		s := string(cut)
		return &s, false
	}
	return &c, true
}

// CodeCandidates are the forms of a read code the server looks for: the
// code itself and, for an EAN-13 read without or with an extra leading
// zero, the other form (12 digits: "0" + code; 13 digits with a leading
// zero: the 12 digits after it; 14 digits with a leading zero: the 13 after
// it).
func CodeCandidates(code string) []string {
	code = strings.TrimSpace(code)
	if code == "" {
		return nil
	}
	out := []string{code}
	if !allDigits(code) {
		return out
	}
	switch {
	case len(code) == 12:
		out = append(out, "0"+code)
	case (len(code) == 13 || len(code) == 14) && code[0] == '0':
		out = append(out, code[1:])
	}
	return out
}

func allDigits(s string) bool {
	for _, r := range s {
		if r > unicode.MaxASCII || r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

// legacySystemID decodes a code of the retired ean13.PlatformCode formula
// ("21" + zero-padded system_ticket_id + check digit) back to the ticket id,
// the same rule as hmacsscan (copied, so the MACS intake stays untouched).
func legacySystemID(code string) (int64, bool) {
	if len(code) != 13 || !strings.HasPrefix(code, ean13.PlatformPrefix) || !ean13.Valid(code) {
		return 0, false
	}
	id, err := strconv.ParseInt(code[len(ean13.PlatformPrefix):12], 10, 64)
	if err != nil || id <= 0 || ean13.PlatformCode(id) != code {
		return 0, false
	}
	return id, true
}

// legacySystemIDs decodes every candidate of the retired formula.
func legacySystemIDs(cands []string) []int64 {
	var out []int64
	for _, c := range cands {
		if id, ok := legacySystemID(c); ok {
			out = append(out, id)
		}
	}
	return out
}

// TicketFacts are the facts of a found ticket the rules read.
type TicketFacts struct {
	RefundPending bool
	NonAdmitting  bool
	Status        string // tickets.status
	Refunded      bool   // tickets.refund_id is set
	// CodeRevoked: the code that was read was taken back (a replaced or
	// cancelled ticket's barcode or credential).
	CodeRevoked bool
}

// StatusReason is rule 3 of the verdict: a returned ticket is refunded, a
// cancelled, revoked or replaced one (or a taken-back code) is cancelled;
// "" for a valid ticket.
func StatusReason(t TicketFacts) string {
	switch t.Status {
	case "active":
		if t.CodeRevoked {
			return ScanReasonCancelled
		}
		return ""
	case "cancelled", "revoked":
		if t.Refunded {
			return ScanReasonRefunded
		}
		return ScanReasonCancelled
	default:
		return ScanReasonCancelled
	}
}

// GateFacts are what rules 4 and 5 read about the date and the device.
type GateFacts struct {
	// IsPass: a pass device. PassAllTiers and TierInPass are read then.
	IsPass       bool
	PassAllTiers bool
	TierInPass   bool
	// PassValidFrom is the start of a standard pass window (nil for demo
	// and organizer devices).
	PassValidFrom *time.Time
	DoorsOpenAt   *time.Time
}

// GateReason is rules 4 (the category) and 5 (the window) of the verdict at
// time at: wrong_gate for a pass that does not take the category,
// doors_not_open before the pass window or the doors (opensAt is then the
// time it opens); "" when neither applies.
func GateReason(g GateFacts, at time.Time) (reason string, opensAt *time.Time) {
	if g.IsPass && !g.PassAllTiers && !g.TierInPass {
		return ScanReasonWrongGate, nil
	}
	if g.IsPass && g.PassValidFrom != nil && at.Before(*g.PassValidFrom) && (g.DoorsOpenAt == nil || g.PassValidFrom.After(*g.DoorsOpenAt)) {
		v := *g.PassValidFrom
		return ScanReasonDoorsNotOpen, &v
	}
	if g.DoorsOpenAt != nil && at.Before(*g.DoorsOpenAt) {
		v := *g.DoorsOpenAt
		return ScanReasonDoorsNotOpen, &v
	}
	return "", nil
}

// OverrideAllowed reports whether an override with decision may act on a
// target of kind targetKind whose offline decision was targetOffline. A
// "yellow" answer (the phone could not decide: needs_decision) may be
// overridden by any device. Overriding a "red" answer waits for the owner's
// decision on question 10 of spec 69 section 9; this is the one place that
// turns it on. An admit counts as an entry, so it is allowed only on a
// record of entry or manual; a deny changes nothing and is allowed on any
// yellow record.
func OverrideAllowed(targetOffline, targetKind, decision string) bool {
	if targetOffline != OfflineNeedsDecision {
		return false
	}
	if decision == DecisionAdmit {
		return targetKind == ScanEntry || targetKind == ScanManual
	}
	return true
}

// salesModeControlOnly is the sales_mode of a "control only" date. The
// value is not allowed by the sessions check constraint before PR 493
// (MA-40) merges, so until then no date is control only.
const salesModeControlOnly = "control_only"

// controlOnly reports whether a date is "control only" (codes loaded for
// door control, no tickets sold on arena). After PR 493 (MA-40) merges:
// sales_mode = 'control_only'.
func controlOnly(salesMode string) bool {
	return salesMode == salesModeControlOnly
}
