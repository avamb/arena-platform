package scannerapp

import (
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/barcodes/ean13"
)

func TestRecordTime(t *testing.T) {
	recv := time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC)
	paired := recv.Add(-2 * time.Hour)
	cases := []struct {
		name          string
		offline, sync bool
		scanned       time.Time
		wantAt        time.Time
		wantSuspect   bool
	}{
		{name: "question in time", sync: true, scanned: recv.Add(-30 * time.Second), wantAt: recv},
		{name: "question at the skew limit", sync: true, scanned: recv.Add(-QuestionClockSkew), wantAt: recv},
		{name: "question past the skew", sync: true, scanned: recv.Add(-QuestionClockSkew - time.Second), wantAt: recv, wantSuspect: true},
		{name: "question ahead past the skew", sync: true, scanned: recv.Add(QuestionClockSkew + time.Second), wantAt: recv, wantSuspect: true},
		{name: "question, clock never synced", scanned: recv, wantAt: recv, wantSuspect: true},
		{name: "fact inside the interval", offline: true, sync: true, scanned: recv.Add(-time.Hour), wantAt: recv.Add(-time.Hour)},
		{name: "fact at the lower bound", offline: true, sync: true, scanned: paired.Add(-FactTolerance), wantAt: paired.Add(-FactTolerance)},
		{name: "fact before pairing is clamped", offline: true, sync: true, scanned: paired.Add(-time.Hour),
			wantAt: paired.Add(-FactTolerance), wantSuspect: true},
		{name: "fact in the future is clamped", offline: true, sync: true, scanned: recv.Add(time.Hour),
			wantAt: recv.Add(FactTolerance), wantSuspect: true},
		{name: "fact a little ahead stays", offline: true, sync: true, scanned: recv.Add(4 * time.Minute), wantAt: recv.Add(4 * time.Minute)},
		{name: "fact, clock never synced, kept but suspect", offline: true, scanned: recv.Add(-time.Hour),
			wantAt: recv.Add(-time.Hour), wantSuspect: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			at, suspect := RecordTime(tc.offline, tc.sync, tc.scanned, recv, paired, nil)
			if !at.Equal(tc.wantAt) || suspect != tc.wantSuspect {
				t.Fatalf("RecordTime = %v, %v; want %v, %v", at, suspect, tc.wantAt, tc.wantSuspect)
			}
		})
	}
}

// The lower bound of a fact is the latest of the pairing, the arrival minus
// FactMaxAge and the start of the pass window, minus FactTolerance.
func TestRecordTime_LowerBound(t *testing.T) {
	recv := time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC)
	longAgo := recv.Add(-30 * 24 * time.Hour)
	validFrom := recv.Add(-3 * time.Hour)
	future := recv.Add(time.Hour)
	cases := []struct {
		name        string
		paired      time.Time
		validFrom   *time.Time
		scanned     time.Time
		wantAt      time.Time
		wantSuspect bool
	}{
		{name: "old pairing: the 48 hours bound", paired: longAgo, scanned: recv.Add(-72 * time.Hour),
			wantAt: recv.Add(-FactMaxAge - FactTolerance), wantSuspect: true},
		{name: "old pairing: inside 48 hours stays", paired: longAgo, scanned: recv.Add(-47 * time.Hour),
			wantAt: recv.Add(-47 * time.Hour)},
		{name: "pass window: before it is clamped", paired: longAgo, validFrom: &validFrom, scanned: validFrom.Add(-time.Hour),
			wantAt: validFrom.Add(-FactTolerance), wantSuspect: true},
		{name: "pass window: at its tolerance stays", paired: longAgo, validFrom: &validFrom, scanned: validFrom.Add(-FactTolerance),
			wantAt: validFrom.Add(-FactTolerance)},
		{name: "pairing later than the pass window wins", paired: recv.Add(-time.Hour), validFrom: &validFrom, scanned: validFrom,
			wantAt: recv.Add(-time.Hour - FactTolerance), wantSuspect: true},
		{name: "pass window after the arrival: clamped to the upper bound", paired: longAgo, validFrom: &future, scanned: recv.Add(-time.Hour),
			wantAt: recv.Add(FactTolerance), wantSuspect: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			at, suspect := RecordTime(true, true, tc.scanned, recv, tc.paired, tc.validFrom)
			if !at.Equal(tc.wantAt) || suspect != tc.wantSuspect {
				t.Fatalf("RecordTime = %v, %v; want %v, %v", at, suspect, tc.wantAt, tc.wantSuspect)
			}
		})
	}
	// A question is ordered by the server time whatever the bounds.
	if at, _ := RecordTime(false, true, recv, recv, recv, &future); !at.Equal(recv) {
		t.Fatalf("question = %v, want the server time", at)
	}
}

func TestFactAfterPassClosed(t *testing.T) {
	closed := time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		scanned time.Time
		closed  *time.Time
		want    bool
	}{
		{name: "before the close", scanned: closed.Add(-time.Hour), closed: &closed},
		{name: "at the close plus the tolerance", scanned: closed.Add(PassClosedTolerance), closed: &closed},
		{name: "after the tolerance", scanned: closed.Add(PassClosedTolerance + time.Second), closed: &closed, want: true},
		{name: "no close time", scanned: closed.Add(time.Hour)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := FactAfterPassClosed(tc.scanned, tc.closed); got != tc.want {
				t.Fatalf("FactAfterPassClosed = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestStoredScanCode(t *testing.T) {
	long := strings.Repeat("я", MaxScanCodeLen+10)
	cases := []struct {
		name   string
		in     string
		want   *string
		wantOK bool
	}{
		{name: "plain", in: " 2100000000015 ", want: strP("2100000000015"), wantOK: true},
		{name: "at the limit", in: strings.Repeat("я", MaxScanCodeLen), want: strP(strings.Repeat("я", MaxScanCodeLen)), wantOK: true},
		{name: "too long is cut", in: long, want: strP(strings.Repeat("я", MaxScanCodeLen))},
		{name: "blank", in: "   "},
		{name: "NUL", in: "a\x00b"},
		{name: "control character", in: "a\x1db"},
		{name: "DEL", in: "a\x7fb"},
		{name: "not UTF-8", in: "a\xffb"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := StoredScanCode(tc.in)
			if ok != tc.wantOK || (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Fatalf("StoredScanCode = %v, %v; want %v, %v", got, ok, tc.want, tc.wantOK)
			}
			if got != nil && utf8.RuneCountInString(*got) > MaxScanCodeLen {
				t.Fatalf("stored code has %d characters", utf8.RuneCountInString(*got))
			}
		})
	}
}

func strP(s string) *string { return &s }

func TestCodeCandidates(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{in: "", want: nil},
		{in: "   ", want: nil},
		{in: "  ABC-123 ", want: []string{"ABC-123"}},
		{in: "123456789012", want: []string{"123456789012", "0123456789012"}},
		{in: "0123456789012", want: []string{"0123456789012", "123456789012"}},
		{in: "2100000000015", want: []string{"2100000000015"}},
		{in: "02100000000015", want: []string{"02100000000015", "2100000000015"}},
		{in: "12100000000015", want: []string{"12100000000015"}},
		{in: "12345678901", want: []string{"12345678901"}},
		{in: "12345678901a", want: []string{"12345678901a"}},
		{in: "١٢٣٤٥٦٧٨٩٠١٢", want: []string{"١٢٣٤٥٦٧٨٩٠١٢"}},
	}
	for _, tc := range cases {
		if got := CodeCandidates(tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("CodeCandidates(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestLegacySystemID(t *testing.T) {
	code42 := ean13.PlatformCode(42)
	bad := []byte(code42)
	bad[12] = '0' + (bad[12]-'0'+1)%10
	cases := []struct {
		name   string
		code   string
		wantID int64
		wantOK bool
	}{
		{name: "formula code", code: code42, wantID: 42, wantOK: true},
		{name: "big id", code: ean13.PlatformCode(9876543210), wantID: 9876543210, wantOK: true},
		{name: "wrong check digit", code: string(bad)},
		{name: "zero id", code: ean13.PlatformCode(0)},
		{name: "other prefix", code: ean13.Encode("20", 42)},
		{name: "12 digits", code: code42[1:]},
		{name: "leading zero form", code: "0" + code42},
		{name: "not digits", code: "21000000004x"},
		{name: "empty", code: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id, ok := legacySystemID(tc.code)
			if id != tc.wantID || ok != tc.wantOK {
				t.Fatalf("legacySystemID(%q) = %d, %v; want %d, %v", tc.code, id, ok, tc.wantID, tc.wantOK)
			}
		})
	}
	// The leading-zero read of a formula code is found through its candidate.
	if got := legacySystemIDs(CodeCandidates("0" + code42)); !reflect.DeepEqual(got, []int64{42}) {
		t.Fatalf("legacySystemIDs of the 14-digit read = %v, want [42]", got)
	}
}

func TestStatusReason(t *testing.T) {
	cases := []struct {
		name string
		in   TicketFacts
		want string
	}{
		{name: "active", in: TicketFacts{Status: "active"}, want: ""},
		{name: "active, code taken back", in: TicketFacts{Status: "active", CodeRevoked: true}, want: ScanReasonCancelled},
		{name: "cancelled", in: TicketFacts{Status: "cancelled"}, want: ScanReasonCancelled},
		{name: "cancelled with a refund", in: TicketFacts{Status: "cancelled", Refunded: true}, want: ScanReasonRefunded},
		{name: "revoked", in: TicketFacts{Status: "revoked"}, want: ScanReasonCancelled},
		{name: "revoked with a refund", in: TicketFacts{Status: "revoked", Refunded: true}, want: ScanReasonRefunded},
		{name: "transferred (replaced)", in: TicketFacts{Status: "transferred"}, want: ScanReasonCancelled},
		{name: "transferred with a refund stays cancelled", in: TicketFacts{Status: "transferred", Refunded: true}, want: ScanReasonCancelled},
		{name: "unknown status", in: TicketFacts{Status: "weird"}, want: ScanReasonCancelled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := StatusReason(tc.in); got != tc.want {
				t.Fatalf("StatusReason = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGateReason(t *testing.T) {
	now := time.Date(2026, 11, 29, 19, 0, 0, 0, time.UTC)
	p := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	cases := []struct {
		name     string
		g        GateFacts
		want     string
		wantOpen *time.Time
	}{
		{name: "organizer, no doors", g: GateFacts{}},
		{name: "organizer, doors open", g: GateFacts{DoorsOpenAt: p(-time.Minute)}},
		{name: "organizer, doors exactly now", g: GateFacts{DoorsOpenAt: p(0)}},
		{name: "organizer, before doors", g: GateFacts{DoorsOpenAt: p(time.Hour)}, want: ScanReasonDoorsNotOpen, wantOpen: p(time.Hour)},
		{name: "organizer ignores pass fields", g: GateFacts{PassValidFrom: p(time.Hour)}},
		{name: "pass, all categories", g: GateFacts{IsPass: true, PassAllTiers: true}},
		{name: "pass, category listed", g: GateFacts{IsPass: true, TierInPass: true}},
		{name: "pass, category not listed", g: GateFacts{IsPass: true}, want: ScanReasonWrongGate},
		{name: "wrong gate goes before the window", g: GateFacts{IsPass: true, PassValidFrom: p(time.Hour)}, want: ScanReasonWrongGate},
		{name: "pass before its window", g: GateFacts{IsPass: true, PassAllTiers: true, PassValidFrom: p(time.Hour), DoorsOpenAt: p(2 * time.Hour)},
			want: ScanReasonDoorsNotOpen, wantOpen: p(2 * time.Hour)},
		{name: "pass window open, before doors", g: GateFacts{IsPass: true, PassAllTiers: true, PassValidFrom: p(-time.Hour), DoorsOpenAt: p(time.Hour)},
			want: ScanReasonDoorsNotOpen, wantOpen: p(time.Hour)},
		{name: "pass window and doors open", g: GateFacts{IsPass: true, PassAllTiers: true, PassValidFrom: p(-time.Hour), DoorsOpenAt: p(-time.Minute)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, open := GateReason(tc.g, now)
			if got != tc.want {
				t.Fatalf("GateReason = %q, want %q", got, tc.want)
			}
			switch {
			case open == nil && tc.wantOpen == nil:
			case open == nil || tc.wantOpen == nil || !open.Equal(*tc.wantOpen):
				t.Fatalf("opensAt = %v, want %v", open, tc.wantOpen)
			}
		})
	}
}

func TestOverrideAllowed(t *testing.T) {
	for _, decision := range []string{DecisionAdmit, DecisionDeny} {
		cases := map[string]bool{
			OfflineNeedsDecision: true,
			OfflineAdmitted:      false,
			OfflineRefused:       false,
			"":                   false, // a question the server answered: red
		}
		for in, want := range cases {
			if got := OverrideAllowed(in, ScanEntry, decision); got != want {
				t.Errorf("OverrideAllowed(%q, entry, %s) = %v, want %v", in, decision, got, want)
			}
		}
	}
	// An admit counts as an entry: only a yellow entry or manual mark.
	for kind, want := range map[string]bool{ScanEntry: true, ScanManual: true, ScanCheck: false, ScanExit: false,
		ScanUndo: false, ScanOverride: false} {
		if got := OverrideAllowed(OfflineNeedsDecision, kind, DecisionAdmit); got != want {
			t.Errorf("admit of a yellow %s = %v, want %v", kind, got, want)
		}
		if !OverrideAllowed(OfflineNeedsDecision, kind, DecisionDeny) {
			t.Errorf("deny of a yellow %s refused", kind)
		}
	}
}

func TestControlOnly(t *testing.T) {
	for in, want := range map[string]bool{"platform": false, "external": false, "": false, "control_only": true} {
		if got := controlOnly(in); got != want {
			t.Errorf("controlOnly(%q) = %v, want %v", in, got, want)
		}
	}
}
