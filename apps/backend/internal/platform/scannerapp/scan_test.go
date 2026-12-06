package scannerapp

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

func TestExitReplayDoesNotAcknowledgeDifferentRecord(t *testing.T) {
	session := uuid.New()
	code, verdict := "X", OfflineAdmitted
	at := foldAt(10)
	stored := gen.ScannerScanRow{Kind: ScanEntry, Code: &code, SessionID: &session,
		ScannedAt: at, ClockSynced: true, Offline: true, OfflineVerdict: &verdict}
	in := ScanInput{ScanID: uuid.New(), Kind: ScanExit, Code: code, SessionIDs: []uuid.UUID{session},
		ScannedAt: at, ClockSynced: true, Offline: &OfflineDecision{Verdict: verdict}, StrictExitReplay: true}
	if _, err := replay(context.Background(), nil, deviceCtx{}, in, stored, at); !errors.Is(err, ErrScanIdentityMismatch) {
		t.Fatalf("different kind: %v", err)
	}
	stored.Kind = ScanExit
	in.Code = "Y"
	if _, err := replay(context.Background(), nil, deviceCtx{}, in, stored, at); !errors.Is(err, ErrScanIdentityMismatch) {
		t.Fatalf("different code: %v", err)
	}
}

func TestValidateScan(t *testing.T) {
	sid := uuid.New()
	tid := uuid.New()
	target := uuid.New()
	nilID := uuid.Nil
	at := time.Date(2026, 11, 29, 19, 0, 0, 0, time.UTC)
	ok := func(kind string) ScanInput {
		return ScanInput{ScanID: uuid.New(), Kind: kind, SessionIDs: []uuid.UUID{sid}, ScannedAt: at, ClockSynced: true}
	}
	with := func(in ScanInput, f func(*ScanInput)) ScanInput { f(&in); return in }
	manySessions := make([]uuid.UUID, MaxScanSessions+1)
	for i := range manySessions {
		manySessions[i] = uuid.New()
	}
	cases := []struct {
		name   string
		in     ScanInput
		device string
		valid  bool
	}{
		{name: "entry", in: with(ok(ScanEntry), func(s *ScanInput) { s.Code = " 2100000000015 " }), device: KindPass, valid: true},
		{name: "exit", in: with(ok(ScanExit), func(s *ScanInput) { s.Code = "X" }), device: KindPass, valid: true},
		{name: "check", in: with(ok(ScanCheck), func(s *ScanInput) { s.Code = "X" }), device: KindOrganizer, valid: true},
		// A fault of the code alone does not fail the batch: the record is
		// stored and answered not_found (StoredScanCode).
		{name: "entry without code", in: ok(ScanEntry), device: KindPass, valid: true},
		{name: "entry with blank code", in: with(ok(ScanEntry), func(s *ScanInput) { s.Code = "   " }), device: KindPass, valid: true},
		{name: "code too long", in: with(ok(ScanEntry), func(s *ScanInput) { s.Code = strings.Repeat("a", MaxScanCodeLen+1) }), device: KindPass, valid: true},
		{name: "code at the limit", in: with(ok(ScanEntry), func(s *ScanInput) { s.Code = strings.Repeat("я", MaxScanCodeLen) }), device: KindPass, valid: true},
		{name: "code with NUL", in: with(ok(ScanEntry), func(s *ScanInput) { s.Code = "a\x00b" }), device: KindPass, valid: true},
		{name: "code with a control character", in: with(ok(ScanCheck), func(s *ScanInput) { s.Code = "a\x01b" }), device: KindPass, valid: true},
		{name: "code not UTF-8", in: with(ok(ScanExit), func(s *ScanInput) { s.Code = "a\xffb" }), device: KindPass, valid: true},
		{name: "bad code and no scan_id", in: with(ok(ScanEntry), func(s *ScanInput) { s.Code = "a\x00b"; s.ScanID = uuid.Nil }), device: KindPass},
		{name: "no scan_id", in: with(ok(ScanEntry), func(s *ScanInput) { s.Code = "X"; s.ScanID = uuid.Nil }), device: KindPass},
		{name: "no sessions", in: with(ok(ScanEntry), func(s *ScanInput) { s.Code = "X"; s.SessionIDs = nil }), device: KindPass},
		{name: "too many sessions", in: with(ok(ScanEntry), func(s *ScanInput) { s.Code = "X"; s.SessionIDs = manySessions }), device: KindPass},
		{name: "twenty sessions", in: with(ok(ScanEntry), func(s *ScanInput) { s.Code = "X"; s.SessionIDs = manySessions[:MaxScanSessions] }), device: KindPass, valid: true},
		{name: "nil session id", in: with(ok(ScanEntry), func(s *ScanInput) { s.Code = "X"; s.SessionIDs = []uuid.UUID{uuid.Nil} }), device: KindPass},
		{name: "no scanned_at", in: with(ok(ScanEntry), func(s *ScanInput) { s.Code = "X"; s.ScannedAt = time.Time{} }), device: KindPass},
		{name: "unknown kind", in: with(ok("enter"), func(s *ScanInput) { s.Code = "X" }), device: KindPass},
		{name: "manual", in: with(ok(ScanManual), func(s *ScanInput) { s.TicketID = &tid }), device: KindPass, valid: true},
		{name: "manual without ticket", in: ok(ScanManual), device: KindPass},
		{name: "manual with nil ticket", in: with(ok(ScanManual), func(s *ScanInput) { s.TicketID = &nilID }), device: KindPass},
		{name: "pass undo by target", in: with(ok(ScanUndo), func(s *ScanInput) { s.TargetScanID = &target }), device: KindPass, valid: true},
		{name: "pass undo by ticket only", in: with(ok(ScanUndo), func(s *ScanInput) { s.TicketID = &tid }), device: KindPass},
		{name: "organizer undo by ticket", in: with(ok(ScanUndo), func(s *ScanInput) { s.TicketID = &tid }), device: KindOrganizer, valid: true},
		{name: "organizer undo by target", in: with(ok(ScanUndo), func(s *ScanInput) { s.TargetScanID = &target }), device: KindOrganizer, valid: true},
		{name: "organizer undo with nothing", in: ok(ScanUndo), device: KindOrganizer},
		{name: "override admit", in: with(ok(ScanOverride), func(s *ScanInput) { s.TargetScanID = &target; s.Decision = DecisionAdmit }), device: KindPass, valid: true},
		{name: "override deny", in: with(ok(ScanOverride), func(s *ScanInput) { s.TargetScanID = &target; s.Decision = DecisionDeny }), device: KindOrganizer, valid: true},
		{name: "override without target", in: with(ok(ScanOverride), func(s *ScanInput) { s.Decision = DecisionAdmit }), device: KindPass},
		{name: "override bad decision", in: with(ok(ScanOverride), func(s *ScanInput) { s.TargetScanID = &target; s.Decision = "maybe" }), device: KindPass},
		{name: "fact", in: with(ok(ScanEntry), func(s *ScanInput) {
			s.Code = "X"
			s.Offline = &OfflineDecision{Verdict: OfflineNeedsDecision, Reason: "not_in_copy"}
		}), device: KindPass, valid: true},
		{name: "fact bad verdict", in: with(ok(ScanEntry), func(s *ScanInput) { s.Code = "X"; s.Offline = &OfflineDecision{Verdict: "ok"} }), device: KindPass},
		{name: "fact reason too long", in: with(ok(ScanEntry), func(s *ScanInput) {
			s.Code = "X"
			s.Offline = &OfflineDecision{Verdict: OfflineRefused, Reason: strings.Repeat("r", MaxScanReasonLen+1)}
		}), device: KindPass},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateScan(tc.in, tc.device)
			if tc.valid && err != nil {
				t.Fatalf("ValidateScan = %v, want nil", err)
			}
			if !tc.valid && !errors.Is(err, ErrInvalidScan) {
				t.Fatalf("ValidateScan = %v, want ErrInvalidScan", err)
			}
		})
	}
}

func TestRuleTime(t *testing.T) {
	recv, eff := foldAt(0), foldAt(-10)
	if got := ruleTime(false, recv, eff); !got.Equal(recv) {
		t.Fatalf("question rule time = %v, want received", got)
	}
	if got := ruleTime(true, recv, eff); !got.Equal(eff) {
		t.Fatalf("fact rule time = %v, want effective", got)
	}
}

// row is a stored record of a ticket as the fold reads it.
func row(id uuid.UUID, kind string, min int, countsAsEntry bool, undone bool) gen.ScannerTicketScanRow {
	v := VerdictAdmitted
	return gen.ScannerTicketScanRow{ID: id, Kind: kind, Verdict: v, Marked: true, CountsAsEntry: countsAsEntry, EffectiveAt: foldAt(min),
		Gate: "Gate " + kind, ControllerName: "Ann", Undone: undone}
}

func TestFoldInput(t *testing.T) {
	a, b, c, d, e := foldID(1), foldID(2), foldID(3), foldID(4), foldID(5)
	refusedExit := row(e, ScanExit, 4, false, false)
	refusedExit.Verdict = VerdictRefused
	refusedExit.Marked = false
	unmarkedExit := row(foldID(6), ScanExit, 5, false, false)
	unmarkedExit.Marked = false
	factExit := row(foldID(7), ScanExit, 6, false, false)
	factExit.Verdict = VerdictRefused
	recs := []gen.ScannerTicketScanRow{
		row(a, ScanEntry, 0, true, false),
		row(b, ScanExit, 1, false, false),
		row(c, ScanEntry, 2, true, true), // undone
		row(d, ScanCheck, 3, false, false),
		refusedExit,
		unmarkedExit,
		factExit,
	}
	if got := foldInput(recs, nil, true); len(got) != 3 || got[0].ID != a || !got[0].Entry || got[1].ID != b || !got[1].Exit || got[2].ID != factExit.ID || !got[2].Exit {
		t.Fatalf("exit mode on: %+v", got)
	}
	if got := foldInput(recs, nil, false); len(got) != 1 || got[0].ID != a {
		t.Fatalf("exit mode off keeps only entries: %+v", got)
	}
	if got := foldInput(recs, map[uuid.UUID]bool{a: true}, false); len(got) != 0 {
		t.Fatalf("skip: %+v", got)
	}
}

func TestPickUndoTarget(t *testing.T) {
	a, b, c, d := foldID(1), foldID(2), foldID(3), foldID(4)
	recs := []gen.ScannerTicketScanRow{
		row(a, ScanEntry, 0, true, false),
		row(b, ScanEntry, 1, true, true), // undone
		row(c, ScanCheck, 2, false, false),
		row(d, ScanManual, 3, true, false),
	}
	id := func(r *gen.ScannerTicketScanRow) uuid.UUID {
		if r == nil {
			return uuid.Nil
		}
		return r.ID
	}
	cases := []struct {
		name   string
		recs   []gen.ScannerTicketScanRow
		isPass bool
		named  *uuid.UUID
		want   uuid.UUID
	}{
		{name: "pass, own live entry", recs: recs, isPass: true, named: &a, want: a},
		{name: "pass, undone entry", recs: recs, isPass: true, named: &b},
		{name: "pass, not an entry", recs: recs, isPass: true, named: &c},
		{name: "pass, nothing named", recs: recs, isPass: true},
		{name: "organizer, latest live entry", recs: recs, want: d},
		{name: "organizer, latest is undone", recs: recs[:3], want: a},
		{name: "organizer, nothing", recs: recs[2:3]},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := id(pickUndoTarget(tc.recs, tc.isPass, tc.named)); got != tc.want {
				t.Fatalf("pickUndoTarget = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDecide(t *testing.T) {
	newID := foldID(9)
	prev, prev2 := foldID(1), foldID(2)
	active := TicketFacts{Status: "active"}
	refunded := TicketFacts{Status: "cancelled", Refunded: true}
	wrongGate := GateFacts{IsPass: true}
	open := GateFacts{IsPass: true, PassAllTiers: true}
	entered := ticketHistory{recs: []gen.ScannerTicketScanRow{row(prev, ScanEntry, 0, true, false)}}
	enteredLate := ticketHistory{recs: []gen.ScannerTicketScanRow{row(prev, ScanEntry, 30, true, false)}}
	enteredAndOut := ticketHistory{recs: []gen.ScannerTicketScanRow{row(prev, ScanEntry, 0, true, false), row(prev2, ScanExit, 5, false, false)}}
	legacy := ticketHistory{legacyAt: foldAtP(-60), legacyGate: "MACS 1"}
	type want struct {
		verdict, reason string
		marked, counts  bool
		conflict        bool
		target          *uuid.UUID
		inside          bool
		firstGate       string // non-empty: first_entry expected with this gate
	}
	cases := []struct {
		name string
		v    verdictInput
		w    want
	}{
		{name: "entry question admitted", v: verdictInput{kind: ScanEntry, facts: active, gate: open},
			w: want{verdict: VerdictAdmitted, marked: true, counts: true, inside: true}},
		{name: "check question admitted, nothing marked", v: verdictInput{kind: ScanCheck, facts: active, gate: open},
			w: want{verdict: VerdictAdmitted}},
		{name: "entry question already used", v: verdictInput{kind: ScanEntry, facts: active, gate: open, h: entered},
			w: want{verdict: VerdictRefused, reason: ScanReasonAlreadyUsed, inside: true, firstGate: "Gate entry"}},
		{name: "check already used tells the first entry", v: verdictInput{kind: ScanCheck, facts: active, gate: open, h: entered},
			w: want{verdict: VerdictRefused, reason: ScanReasonAlreadyUsed, inside: true, firstGate: "Gate entry"}},
		{name: "legacy entry makes it already used", v: verdictInput{kind: ScanManual, facts: active, gate: open, h: legacy},
			w: want{verdict: VerdictRefused, reason: ScanReasonAlreadyUsed, inside: true, firstGate: "MACS 1"}},
		{name: "refunded goes before already used", v: verdictInput{kind: ScanEntry, facts: refunded, gate: open, h: entered},
			w: want{verdict: VerdictRefused, reason: ScanReasonRefunded, inside: true}},
		{name: "wrong gate", v: verdictInput{kind: ScanEntry, facts: active, gate: wrongGate},
			w: want{verdict: VerdictRefused, reason: ScanReasonWrongGate}},
		{name: "doors not open", v: verdictInput{kind: ScanEntry, facts: active, gate: GateFacts{DoorsOpenAt: foldAtP(60)}, ruleAt: foldAt(0)},
			w: want{verdict: VerdictRefused, reason: ScanReasonDoorsNotOpen}},
		{name: "re-entry after an exit with exit mode", v: verdictInput{kind: ScanEntry, facts: active, gate: open, exitMode: true, h: enteredAndOut, at: foldAt(10)},
			w: want{verdict: VerdictAdmitted, marked: true, counts: true, inside: true}},
		{name: "exit mode turned off: the old exit does not let in again", v: verdictInput{kind: ScanEntry, facts: active, gate: open, h: enteredAndOut, at: foldAt(10)},
			w: want{verdict: VerdictRefused, reason: ScanReasonAlreadyUsed, inside: true, firstGate: "Gate entry"}},

		// Facts from the queue.
		{name: "entry fact admitted while the server would refuse the gate", v: verdictInput{kind: ScanEntry, offlineVerdict: OfflineAdmitted, facts: active, gate: wrongGate},
			w: want{verdict: VerdictRefused, reason: ScanReasonWrongGate, marked: true, counts: true, inside: true}},
		{name: "entry fact of a refunded ticket still counts", v: verdictInput{kind: ScanEntry, offlineVerdict: OfflineAdmitted, facts: refunded, gate: open},
			w: want{verdict: VerdictRefused, reason: ScanReasonRefunded, marked: true, counts: true, inside: true}},
		{name: "entry fact first by time", v: verdictInput{kind: ScanEntry, offlineVerdict: OfflineAdmitted, facts: active, gate: open, h: enteredLate, at: foldAt(10)},
			w: want{verdict: VerdictAdmitted, marked: true, counts: true, inside: true}},
		{name: "entry fact double pass", v: verdictInput{kind: ScanEntry, offlineVerdict: OfflineAdmitted, facts: active, gate: open, h: entered, at: foldAt(10)},
			w: want{verdict: VerdictRefused, reason: ScanReasonAlreadyUsed, counts: true, conflict: true, inside: true, firstGate: "Gate entry"}},
		{name: "manual fact with a broken rule is admitted", v: verdictInput{kind: ScanManual, offlineVerdict: OfflineAdmitted, facts: active, gate: wrongGate},
			w: want{verdict: VerdictAdmitted, marked: true, counts: true, inside: true}},
		{name: "fact the phone refused: question verdict, nothing marked", v: verdictInput{kind: ScanEntry, offlineVerdict: OfflineRefused, facts: active, gate: open},
			w: want{verdict: VerdictAdmitted}},
		{name: "fact that needs a decision: nothing marked", v: verdictInput{kind: ScanEntry, offlineVerdict: OfflineNeedsDecision, facts: active, gate: open},
			w: want{verdict: VerdictAdmitted}},
		{name: "check fact never marks", v: verdictInput{kind: ScanCheck, offlineVerdict: OfflineAdmitted, facts: active, gate: open},
			w: want{verdict: VerdictAdmitted}},

		// Exit.
		{name: "offline refused exit does not change state", v: verdictInput{kind: ScanExit, strictExit: true, offlineVerdict: OfflineRefused, facts: active, exitMode: true, h: entered, at: foldAt(5)},
			w: want{verdict: VerdictAdmitted, inside: true}},
		{name: "legacy route keeps its prior exit behavior", v: verdictInput{kind: ScanExit, offlineVerdict: OfflineRefused, facts: active, exitMode: true, h: entered, at: foldAt(5)},
			w: want{verdict: VerdictAdmitted, marked: true}},
		{name: "offline undecided exit does not change state", v: verdictInput{kind: ScanExit, strictExit: true, offlineVerdict: OfflineNeedsDecision, facts: active, exitMode: true, h: entered, at: foldAt(5)},
			w: want{verdict: VerdictAdmitted, inside: true}},
		{name: "offline exit fact with no earlier entry survives disagreement", v: verdictInput{kind: ScanExit, strictExit: true, offlineVerdict: OfflineAdmitted, facts: active, exitMode: true, at: foldAt(5)},
			w: want{verdict: VerdictRefused, reason: ScanReasonNotInside, marked: true}},
		{name: "offline exit fact before a later exit is evaluated at its time", v: verdictInput{kind: ScanExit, strictExit: true, offlineVerdict: OfflineAdmitted, facts: active, exitMode: true, h: enteredAndOut, at: foldAt(3)},
			w: want{verdict: VerdictAdmitted, marked: true}},
		{name: "offline exit fact of cancelled ticket is retained", v: verdictInput{kind: ScanExit, strictExit: true, offlineVerdict: OfflineAdmitted, facts: TicketFacts{Status: "cancelled"}, exitMode: true, h: entered, at: foldAt(3)},
			w: want{verdict: VerdictRefused, reason: ScanReasonCancelled, marked: true}},
		{name: "offline exit fact while exit disabled leaves current state inside", v: verdictInput{kind: ScanExit, strictExit: true, offlineVerdict: OfflineAdmitted, facts: active, h: entered, at: foldAt(3)},
			w: want{verdict: VerdictRefused, reason: ScanReasonExitDisabled, marked: true, inside: true}},
		{name: "exit without exit mode", v: verdictInput{kind: ScanExit, facts: active, h: entered},
			w: want{verdict: VerdictRefused, reason: ScanReasonExitDisabled, inside: true}},
		{name: "exit not inside", v: verdictInput{kind: ScanExit, facts: active, exitMode: true},
			w: want{verdict: VerdictRefused, reason: ScanReasonNotInside}},
		{name: "exit of a cancelled ticket", v: verdictInput{kind: ScanExit, facts: TicketFacts{Status: "cancelled"}, exitMode: true, h: entered},
			w: want{verdict: VerdictRefused, reason: ScanReasonCancelled, inside: true}},
		{name: "exit ignores the gate rules", v: verdictInput{kind: ScanExit, facts: active, gate: wrongGate, exitMode: true, h: entered, at: foldAt(5)},
			w: want{verdict: VerdictAdmitted, marked: true}},

		// Undo.
		{name: "pass undo of its own entry in time", v: verdictInput{kind: ScanUndo, isPass: true, undoTarget: &prev, h: entered, ruleAt: foldAt(15), receivedAt: foldAt(15)},
			w: want{verdict: VerdictAdmitted, marked: true, target: &prev}},
		{name: "pass undo too late", v: verdictInput{kind: ScanUndo, isPass: true, undoTarget: &prev, h: entered, ruleAt: foldAt(16), receivedAt: foldAt(16)},
			w: want{verdict: VerdictRefused, reason: ScanReasonUndoTooLate, inside: true}},
		{name: "offline pass undo: the term is counted to the arrival", v: verdictInput{kind: ScanUndo, offlineVerdict: OfflineAdmitted, isPass: true,
			undoTarget: &prev, h: entered, ruleAt: foldAt(1), receivedAt: foldAt(20)},
			w: want{verdict: VerdictRefused, reason: ScanReasonUndoTooLate, inside: true}},
		{name: "offline pass undo arriving in time", v: verdictInput{kind: ScanUndo, offlineVerdict: OfflineAdmitted, isPass: true,
			undoTarget: &prev, h: entered, ruleAt: foldAt(1), receivedAt: foldAt(14)},
			w: want{verdict: VerdictAdmitted, marked: true, target: &prev}},
		{name: "organizer undo has no time limit", v: verdictInput{kind: ScanUndo, h: entered, ruleAt: foldAt(600), receivedAt: foldAt(600)},
			w: want{verdict: VerdictAdmitted, marked: true, target: &prev}},
		{name: "offline organizer undo has no time limit either", v: verdictInput{kind: ScanUndo, offlineVerdict: OfflineAdmitted, h: entered,
			ruleAt: foldAt(1), receivedAt: foldAt(600)},
			w: want{verdict: VerdictAdmitted, marked: true, target: &prev}},
		{name: "undo of a legacy entry: nothing to undo", v: verdictInput{kind: ScanUndo, h: legacy},
			w: want{verdict: VerdictRefused, reason: ScanReasonNothingToUndo, inside: true}},
		{name: "pass undo of an already undone entry", v: verdictInput{kind: ScanUndo, isPass: true, undoTarget: &prev,
			h: ticketHistory{recs: []gen.ScannerTicketScanRow{row(prev, ScanEntry, 0, true, true)}}, ruleAt: foldAt(1), receivedAt: foldAt(1)},
			w: want{verdict: VerdictRefused, reason: ScanReasonNothingToUndo}},

		// Override (the caller only gets here for an allowed admit).
		{name: "override admit lets in", v: verdictInput{kind: ScanOverride, facts: active, gate: wrongGate},
			w: want{verdict: VerdictAdmitted, marked: true, counts: true, inside: true}},
		{name: "override admit of an entered ticket is a double pass", v: verdictInput{kind: ScanOverride, facts: active, gate: open, h: entered, at: foldAt(10)},
			w: want{verdict: VerdictRefused, reason: ScanReasonAlreadyUsed, counts: true, conflict: true, inside: true, firstGate: "Gate entry"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.v.recID = newID
			o := decide(tc.v)
			w := tc.w
			if o.verdict != w.verdict || o.reason != w.reason || o.marked != w.marked || o.countsAsEntry != w.counts || o.conflict != w.conflict {
				t.Fatalf("decide = %s/%q marked=%v counts=%v conflict=%v; want %s/%q marked=%v counts=%v conflict=%v",
					o.verdict, o.reason, o.marked, o.countsAsEntry, o.conflict, w.verdict, w.reason, w.marked, w.counts, w.conflict)
			}
			if (o.target == nil) != (w.target == nil) || (o.target != nil && *o.target != *w.target) {
				t.Fatalf("target = %v, want %v", o.target, w.target)
			}
			if o.state.Inside != w.inside {
				t.Fatalf("inside after = %v, want %v", o.state.Inside, w.inside)
			}
			switch {
			case w.firstGate == "" && o.firstEntry != nil:
				t.Fatalf("first entry = %+v, want none", o.firstEntry)
			case w.firstGate != "" && (o.firstEntry == nil || o.firstEntry.Gate != w.firstGate):
				t.Fatalf("first entry = %+v, want gate %q", o.firstEntry, w.firstGate)
			}
		})
	}
}

// An undo takes the entry out of the fold: the ticket is free again and the
// projection is empty.
func TestDecide_UndoFreesTheTicket(t *testing.T) {
	prev := foldID(1)
	o := decide(verdictInput{kind: ScanUndo, recID: foldID(9), h: ticketHistory{recs: []gen.ScannerTicketScanRow{row(prev, ScanEntry, 0, true, false)}}})
	if o.state.Inside || o.state.AppFirstAt != nil || ProjectUsedAt(nil, o.state) != nil {
		t.Fatalf("state after undo = %+v", o.state)
	}
}

// A late-arriving earlier fact becomes the first entry; the stored record
// becomes the conflict.
func TestDecide_EarlierFactMovesTheConflict(t *testing.T) {
	prev := foldID(1)
	newID := foldID(9)
	o := decide(verdictInput{kind: ScanEntry, offlineVerdict: OfflineAdmitted, recID: newID, at: foldAt(-5),
		facts: TicketFacts{Status: "active"}, gate: GateFacts{IsPass: true, PassAllTiers: true},
		h: ticketHistory{recs: []gen.ScannerTicketScanRow{row(prev, ScanEntry, 0, true, false)}}})
	if o.verdict != VerdictAdmitted || !o.marked || o.conflict {
		t.Fatalf("new fact = %+v", o)
	}
	if !o.state.Conflicts[prev] || o.state.AppFirstID != newID || !o.state.AppFirstAt.Equal(foldAt(-5)) {
		t.Fatalf("state = %+v", o.state)
	}
}

func TestBuildCard(t *testing.T) {
	name := "Anna K"
	oid := uuid.New()
	osid := int64(1001)
	sector, rowName, num, blank := "A", " 3 ", "12", "  "
	r := gen.ScannerTicketCardRow{TicketID: uuid.New(), SystemTicketID: 77, OrderSystemID: &osid, SessionID: uuid.New(),
		SeatSector: &sector, SeatRow: &rowName, SeatNumber: &num, HolderName: &name, OrderID: &oid,
		OrderIndex: 2, OrderTotal: 3, OrderNotEntered: 1}
	c := buildCard(r, false)
	if c.HolderName != nil {
		t.Fatal("holder name shown to a device without show_guest_names")
	}
	if c.Number != "77" || c.OrderNumber == nil || *c.OrderNumber != "1001" || c.Seat == nil || *c.Seat != "A, 3, 12" {
		t.Fatalf("card = %+v", c)
	}
	if c.OrderPosition == nil || c.OrderPosition.Index != 2 || c.OrderPosition.Total != 3 || c.OrderNotEntered == nil || *c.OrderNotEntered != 1 {
		t.Fatalf("order position = %+v, not entered %v", c.OrderPosition, c.OrderNotEntered)
	}
	if c.Message != nil {
		t.Fatal("message must be null until the ticket has one")
	}
	if c := buildCard(r, true); c.HolderName == nil || *c.HolderName != name {
		t.Fatal("holder name hidden from a device that may see it")
	}
	// An invitation: no order, no seat.
	r.OrderID, r.OrderSystemID, r.SeatSector, r.SeatRow, r.SeatNumber = nil, nil, &blank, nil, nil
	c = buildCard(r, true)
	if c.OrderNumber != nil || c.OrderPosition != nil || c.OrderNotEntered != nil || c.Seat != nil {
		t.Fatalf("invitation card = %+v", c)
	}
}

func TestExitDecisionMismatch(t *testing.T) {
	ptr := func(s string) *string { return &s }
	cases := []struct {
		kind    string
		offline bool
		phone   *string
		verdict string
		want    bool
	}{
		{ScanExit, true, ptr(OfflineAdmitted), VerdictRefused, true},
		{ScanExit, true, ptr(OfflineRefused), VerdictAdmitted, true},
		{ScanExit, true, ptr(OfflineAdmitted), VerdictAdmitted, false},
		{ScanExit, true, ptr(OfflineRefused), VerdictRefused, false},
		{ScanExit, true, ptr(OfflineNeedsDecision), VerdictAdmitted, false},
		{ScanExit, true, ptr(OfflineNeedsDecision), VerdictRefused, false},
		{ScanExit, false, nil, VerdictRefused, false},
		{ScanEntry, true, ptr(OfflineAdmitted), VerdictRefused, false},
	}
	for i, tc := range cases {
		rec := gen.ScannerScanRow{Kind: tc.kind, Offline: tc.offline, OfflineVerdict: tc.phone, Verdict: tc.verdict}
		if got := exitDecisionMismatch(rec); got != tc.want {
			t.Errorf("case %d: got %v, want %v", i, got, tc.want)
		}
	}
}
