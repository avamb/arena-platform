package scannerapp

// scan_rules.go — the pure parts of the scan path (spec 69 B, MA-14): the
// time of a record, the forms of a read code, and the verdict.

import (
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/barcodes/ean13"
)

// Time tolerance of a record. The numbers are a proposal of MA-14 for the
// owner to confirm.
const (
	// QuestionClockSkew: a question (a record without offline) whose phone
	// time differs from the server time by more than this is marked
	// time_suspect. Its order time is the server time anyway.
	QuestionClockSkew = 2 * time.Minute
	// FactTolerance: a fact from the queue is trusted between the pairing
	// of the device minus this and the server time plus this; outside it
	// the time is clamped into the interval and marked time_suspect.
	FactTolerance = 5 * time.Minute
	// PassUndoWindow: a pass device may undo its own entry for this long
	// after it; an organizer device has no limit.
	PassUndoWindow = 15 * time.Minute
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
// away. A fact is ordered by its phone time clamped into [paired -
// FactTolerance, received + FactTolerance]; a clamped time is suspect. A
// phone that never synced its clock (clockSynced false) is always suspect.
func RecordTime(offline, clockSynced bool, scannedAt, receivedAt, pairedAt time.Time) (effective time.Time, suspect bool) {
	suspect = !clockSynced
	if !offline {
		d := scannedAt.Sub(receivedAt)
		if d < 0 {
			d = -d
		}
		return receivedAt, suspect || d > QuestionClockSkew
	}
	lo, hi := pairedAt.Add(-FactTolerance), receivedAt.Add(FactTolerance)
	switch {
	case scannedAt.Before(lo):
		return lo, true
	case scannedAt.After(hi):
		return hi, true
	default:
		return scannedAt, suspect
	}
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
	Status   string // tickets.status
	Refunded bool   // tickets.refund_id is set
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
	if g.IsPass && g.PassValidFrom != nil && at.Before(*g.PassValidFrom) {
		v := *g.PassValidFrom
		return ScanReasonDoorsNotOpen, &v
	}
	if g.DoorsOpenAt != nil && at.Before(*g.DoorsOpenAt) {
		v := *g.DoorsOpenAt
		return ScanReasonDoorsNotOpen, &v
	}
	return "", nil
}

// OverrideAllowed reports whether an override may act on a target whose
// offline decision was targetOffline. A "yellow" answer (the phone could not
// decide: needs_decision) may be overridden by any device. Overriding a "red"
// answer waits for the owner's decision on question 10 of spec 69 section 9;
// this is the one place that turns it on.
func OverrideAllowed(targetOffline string) bool {
	return targetOffline == OfflineNeedsDecision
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
