package scannerapp

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/barcodes/ean13"
)

func TestPageToken_RoundTripAndGarbage(t *testing.T) {
	p := pagePos{DownloadID: uuid.New(), LastTicketID: uuid.New()}
	got, ok := decodePageToken(encodePageToken(p))
	if !ok || got != p {
		t.Fatalf("round trip = %+v, %v", got, ok)
	}
	enc := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	for name, s := range map[string]string{
		"empty":         "",
		"not base64":    "***",
		"padded":        base64.URLEncoding.EncodeToString([]byte("p1:" + p.DownloadID.String() + ":" + p.LastTicketID.String() + "x")),
		"cursor prefix": enc("c1:" + p.DownloadID.String() + ":" + p.LastTicketID.String()),
		"two parts":     enc("p1:" + p.DownloadID.String()),
		"four parts":    enc("p1:" + p.DownloadID.String() + ":" + p.LastTicketID.String() + ":x"),
		"bad uuid":      enc("p1:nope:" + p.LastTicketID.String()),
		"nil download":  enc("p1:" + uuid.Nil.String() + ":" + p.LastTicketID.String()),
		"braced uuid":   enc("p1:{" + p.DownloadID.String() + "}:" + p.LastTicketID.String()),
		"too long":      strings.Repeat("A", maxCursorLen+1),
	} {
		if _, ok := decodePageToken(s); ok {
			t.Errorf("%s: decoded %q", name, s)
		}
	}
}

func TestCursor_RoundTripAndGarbage(t *testing.T) {
	scope := scopeFingerprint(KindOrganizer, nil, uuid.New(), true, nil, true)
	c := changeCursor{Xid: 123456789, ID: 42, Issued: time.Unix(1764438000, 0).UTC(), Scope: scope}
	got, ok := decodeCursor(encodeCursor(c))
	if !ok || got != c {
		t.Fatalf("round trip = %+v, %v; want %+v", got, ok, c)
	}
	zero := changeCursor{Xid: 0, ID: 0, Issued: c.Issued, Scope: scope}
	if got, ok := decodeCursor(encodeCursor(zero)); !ok || got != zero {
		t.Fatalf("zero position = %+v, %v", got, ok)
	}
	enc := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	for name, s := range map[string]string{
		"empty":          "",
		"page prefix":    enc("p1:1:2:3:" + scope),
		"negative xid":   enc("c1:-1:2:1764438000:" + scope),
		"plus sign":      enc("c1:+1:2:1764438000:" + scope),
		"leading zero":   enc("c1:01:2:1764438000:" + scope),
		"zero issued":    enc("c1:1:2:0:" + scope),
		"overflow":       enc("c1:99999999999999999999:2:1764438000:" + scope),
		"short scope":    enc("c1:1:2:1764438000:abc"),
		"upper scope":    enc("c1:1:2:1764438000:" + strings.ToUpper(scope)),
		"missing part":   enc("c1:1:2:" + scope),
		"extra part":     enc("c1:1:2:1764438000:" + scope + ":x"),
		"not base64 url": "c1:1:2",
	} {
		if _, ok := decodeCursor(s); ok {
			t.Errorf("%s: decoded %q", name, s)
		}
	}
}

func TestScopeFingerprint(t *testing.T) {
	pass, s1, s2 := uuid.New(), uuid.New(), uuid.New()
	t1, t2 := uuid.New(), uuid.New()
	base := scopeFingerprint(KindPass, &pass, s1, false, []uuid.UUID{t1, t2}, false)
	if !isScope(base) {
		t.Fatalf("fingerprint %q is not 16 hex characters", base)
	}
	if got := scopeFingerprint(KindPass, &pass, s1, false, []uuid.UUID{t2, t1}, false); got != base {
		t.Error("the order of the categories changed the fingerprint")
	}
	other := uuid.New()
	for name, got := range map[string]string{
		"another date":       scopeFingerprint(KindPass, &pass, s2, false, []uuid.UUID{t1, t2}, false),
		"another pass":       scopeFingerprint(KindPass, &other, s1, false, []uuid.UUID{t1, t2}, false),
		"one category less":  scopeFingerprint(KindPass, &pass, s1, false, []uuid.UUID{t1}, false),
		"every category":     scopeFingerprint(KindPass, &pass, s1, true, nil, false),
		"names allowed":      scopeFingerprint(KindPass, &pass, s1, false, []uuid.UUID{t1, t2}, true),
		"organizer the same": scopeFingerprint(KindOrganizer, nil, s1, false, []uuid.UUID{t1, t2}, false),
	} {
		if got == base {
			t.Errorf("%s: fingerprint did not change", name)
		}
	}
	// With every category the stored categories do not count.
	if scopeFingerprint(KindPass, &pass, s1, true, []uuid.UUID{t1}, false) != scopeFingerprint(KindPass, &pass, s1, true, nil, false) {
		t.Error("categories counted for a pass that takes every category")
	}
}

func TestClampLimitAndRetryAfter(t *testing.T) {
	for _, c := range []struct{ in, want int }{{0, 1000}, {-5, 1000}, {1, 1}, {2000, 2000}, {2001, 2000}} {
		if got := clampLimit(c.in, CopyPageDefault, CopyPageMax); got != c.want {
			t.Errorf("clampLimit(%d) = %d, want %d", c.in, got, c.want)
		}
	}
	now := time.Date(2026, 12, 5, 17, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		started time.Time
		want    time.Duration
	}{
		{now.Add(-59*time.Minute - 30*time.Second), 30 * time.Second},
		{now.Add(-59*time.Minute - 59500*time.Millisecond), time.Second},
		{now.Add(-time.Hour), time.Second},
		{now.Add(-10*time.Minute + 200*time.Millisecond), 50*time.Minute + time.Second},
	} {
		if got := downloadRetryAfter(c.started, now); got != c.want {
			t.Errorf("downloadRetryAfter(%s) = %s, want %s", now.Sub(c.started), got, c.want)
		}
	}
	err := error(&TooManyDownloadsError{RetryAfter: time.Second})
	if !errors.Is(err, ErrTooManyDownloads) {
		t.Error("TooManyDownloadsError is not ErrTooManyDownloads")
	}
}

func TestCopyValidUntil(t *testing.T) {
	now := time.Date(2026, 12, 5, 17, 0, 0, 0, time.UTC)
	if got := CopyValidUntil(now, nil); !got.Equal(now.Add(12 * time.Hour)) {
		t.Errorf("without a window = %s", got)
	}
	soon := now.Add(3 * time.Hour)
	if got := CopyValidUntil(now, &soon); !got.Equal(soon) {
		t.Errorf("window ends in 3 h = %s", got)
	}
	late := now.Add(48 * time.Hour)
	if got := CopyValidUntil(now, &late); !got.Equal(now.Add(12 * time.Hour)) {
		t.Errorf("window ends in 48 h = %s", got)
	}
	sc := copyScope{sess: gen.ScannerAppSessionRow{EndAt: now.Add(time.Hour)}, namesAllowed: true}
	if !sc.namesEraseAt().Equal(now.Add(3 * time.Hour)) {
		t.Errorf("names_erase_at = %s", sc.namesEraseAt())
	}
	if !sc.namesIncluded(now.Add(3*time.Hour-time.Second)) || sc.namesIncluded(now.Add(3*time.Hour)) {
		t.Error("names_included does not end at names_erase_at")
	}
	sc.namesAllowed = false
	if sc.namesIncluded(now) {
		t.Error("names included without the right")
	}
}

func TestBuildCopyTicket(t *testing.T) {
	used := time.Date(2026, 12, 5, 18, 30, 0, 0, time.UTC)
	other := used.Add(-time.Minute)
	order := int64(7001)
	tier := uuid.New()
	base := gen.ScannerCopyTicketRow{
		TicketID: uuid.New(), SystemTicketID: 12345, Status: "active", TierID: &tier,
		SeatSector: ptrTo("Parterre"), SeatRow: ptrTo(" 3 "), SeatNumber: ptrTo(""),
	}

	t.Run("fresh ticket", func(t *testing.T) {
		got := buildCopyTicket(base, nil, nil, false)
		if got.Number != "12345" || got.OrderNumber != nil || got.State != CopyStateActive || got.EnteredAt != nil ||
			got.Inside || got.FirstEntry != nil || got.Message != nil || got.HolderName != nil {
			t.Fatalf("record = %+v", got)
		}
		if got.Seat == nil || *got.Seat != "Parterre, 3" {
			t.Fatalf("seat = %v", got.Seat)
		}
		if got.TierID == nil || *got.TierID != tier {
			t.Fatalf("tier = %v", got.TierID)
		}
	})
	t.Run("states", func(t *testing.T) {
		for _, c := range []struct {
			status   string
			refunded bool
			want     string
		}{
			{"active", false, CopyStateActive},
			{"active", true, CopyStateActive},
			{"cancelled", true, CopyStateRefunded},
			{"revoked", true, CopyStateRefunded},
			{"cancelled", false, CopyStateCancelled},
			{"transferred", false, CopyStateCancelled},
		} {
			r := base
			r.Status, r.Refunded = c.status, c.refunded
			if got := buildCopyTicket(r, nil, nil, false).State; got != c.want {
				t.Errorf("%s refunded=%v: state %q, want %q", c.status, c.refunded, got, c.want)
			}
		}
	})
	t.Run("first entry of the app", func(t *testing.T) {
		r := base
		r.OrderSystemID = &order
		r.UsedAt, r.FirstEntryAt = &used, &used
		r.FirstGate, r.FirstController = ptrTo("Gate A"), ptrTo("Anna")
		got := buildCopyTicket(r, nil, &gen.ScannerCopyScanEventRow{Gate: "MACS"}, false)
		if got.OrderNumber == nil || *got.OrderNumber != "7001" {
			t.Fatalf("order number = %v", got.OrderNumber)
		}
		if got.EnteredAt == nil || !got.EnteredAt.Equal(used) || !got.Inside {
			t.Fatalf("entered = %v inside = %v", got.EnteredAt, got.Inside)
		}
		if fe := got.FirstEntry; fe == nil || !fe.At.Equal(used) || fe.Gate != "Gate A" || fe.ControllerName != "Anna" {
			t.Fatalf("first entry = %+v", got.FirstEntry)
		}
	})
	t.Run("first entry outside the app", func(t *testing.T) {
		r := base
		r.UsedAt, r.FirstEntryAt = &other, &used
		r.FirstGate, r.FirstController = ptrTo("Gate A"), ptrTo("Anna")
		got := buildCopyTicket(r, nil, &gen.ScannerCopyScanEventRow{Gate: "MACS north"}, false)
		if fe := got.FirstEntry; fe == nil || !fe.At.Equal(other) || fe.Gate != "MACS north" || fe.ControllerName != "" {
			t.Fatalf("first entry = %+v", got.FirstEntry)
		}
		got = buildCopyTicket(r, nil, nil, false)
		if fe := got.FirstEntry; fe == nil || fe.Gate != "" || fe.ControllerName != "" {
			t.Fatalf("first entry without a scan event = %+v", got.FirstEntry)
		}
	})
	t.Run("inside with and without the exit mode", func(t *testing.T) {
		r := base
		r.UsedAt = &used
		r.Inside = ptrTo(false)
		if !buildCopyTicket(r, nil, nil, false).Inside {
			t.Error("without the exit mode a used ticket is inside")
		}
		if buildCopyTicket(r, nil, nil, true).Inside {
			t.Error("with the exit mode the state row decides")
		}
		r.Inside = nil
		if !buildCopyTicket(r, nil, nil, true).Inside {
			t.Error("with the exit mode and no state row a used ticket is inside")
		}
	})
	t.Run("codes", func(t *testing.T) {
		number := ean13.PlatformCode(base.SystemTicketID)
		got := buildCopyTicket(base, []gen.ScannerCopyCodeRow{
			{Code: "OLD-1", Source: CodeSourceBarcode, Revoked: true},
			{Code: "NEW-1", Source: CodeSourceBarcode},
			{Code: "NEW-1", Source: CodeSourceQR},
			{Code: "QR-1", Source: CodeSourceQR},
			{Code: "K7M2Q9TX", Source: CodeSourceHuman},
			{Code: number, Source: CodeSourceBarcode},
		}, nil, false).Codes
		want := []CopyCode{
			{Code: "OLD-1", Source: CodeSourceBarcode, Revoked: true},
			{Code: "NEW-1", Source: CodeSourceBarcode},
			{Code: "QR-1", Source: CodeSourceQR},
			{Code: "K7M2Q9TX", Source: CodeSourceHuman},
			{Code: number, Source: CodeSourceBarcode},
		}
		if len(got) != len(want) {
			t.Fatalf("codes = %+v, want %+v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("code %d = %+v, want %+v", i, got[i], want[i])
			}
		}
		plain := buildCopyTicket(base, nil, nil, false).Codes
		if len(plain) != 1 || plain[0] != (CopyCode{Code: number, Source: CodeSourceNumber}) {
			t.Fatalf("codes of a ticket without stored codes = %+v", plain)
		}
		big := base
		big.SystemTicketID = 123456789012
		if c := buildCopyTicket(big, nil, nil, false).Codes; c == nil || len(c) != 0 {
			t.Fatalf("codes of a number past the formula = %+v, want empty", c)
		}
	})
}

func ptrTo[T any](v T) *T { return &v }

func TestLagThrottle_OneWarningPerMinutePerDate(t *testing.T) {
	th := newLagThrottle(time.Minute)
	a, b := uuid.New(), uuid.New()
	t0 := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	if !th.allow(a, t0) {
		t.Fatal("the first warning of a date must pass")
	}
	if th.allow(a, t0.Add(59*time.Second)) {
		t.Fatal("a second warning within a minute must not pass")
	}
	if !th.allow(b, t0.Add(time.Second)) {
		t.Fatal("another date has its own allowance")
	}
	if !th.allow(a, t0.Add(time.Minute)) {
		t.Fatal("after a minute the warning passes again")
	}
	if th.allow(a, t0.Add(time.Minute+time.Second)) {
		t.Fatal("the count restarts from the last warning")
	}
}
