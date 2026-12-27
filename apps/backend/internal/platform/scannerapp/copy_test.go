package scannerapp

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/barcodes/ean13"
)

var testCursorKey = CursorKey([]byte("unit-test-secret"))

func testBinding() cursorBinding {
	return cursorBinding{key: testCursorKey, deviceID: uuid.New(), sessionID: uuid.New()}
}

// resign replaces the payload of a signed string and keeps its signature.
func resign(t *testing.T, s string, edit func(payload string) string) string {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	str := string(raw)
	i := strings.LastIndexByte(str, ':')
	return base64.RawURLEncoding.EncodeToString([]byte(edit(str[:i]) + str[i:]))
}

func TestCursorKey(t *testing.T) {
	a, b := CursorKey([]byte("one")), CursorKey([]byte("two"))
	if len(a) != 32 || string(a) == string(b) || string(a) != string(CursorKey([]byte("one"))) {
		t.Fatalf("CursorKey: %x %x", a, b)
	}
}

func TestPageToken_RoundTripAndGarbage(t *testing.T) {
	b := testBinding()
	p := pagePos{DownloadID: uuid.New(), LastTicketID: uuid.New()}
	got, err := decodePageToken(b, encodePageToken(b, p))
	if err != nil || got != p {
		t.Fatalf("round trip = %+v, %v", got, err)
	}
	enc := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	for name, s := range map[string]string{
		"empty":         "",
		"not base64":    "***",
		"padded":        base64.URLEncoding.EncodeToString([]byte("p2:" + p.DownloadID.String() + ":" + p.LastTicketID.String() + "x")),
		"unsigned":      enc("p2:" + p.DownloadID.String() + ":" + p.LastTicketID.String()),
		"cursor prefix": b.sign("c2:" + p.DownloadID.String() + ":" + p.LastTicketID.String()),
		"two parts":     b.sign("p2:" + p.DownloadID.String()),
		"four parts":    b.sign("p2:" + p.DownloadID.String() + ":" + p.LastTicketID.String() + ":x"),
		"bad uuid":      b.sign("p2:nope:" + p.LastTicketID.String()),
		"nil download":  b.sign("p2:" + uuid.Nil.String() + ":" + p.LastTicketID.String()),
		"braced uuid":   b.sign("p2:{" + p.DownloadID.String() + "}:" + p.LastTicketID.String()),
		"too long":      strings.Repeat("A", maxCursorLen+1),
	} {
		if _, err := decodePageToken(b, s); !errors.Is(err, ErrInvalidCursor) {
			t.Errorf("%s: %q = %v, want ErrInvalidCursor", name, s, err)
		}
	}
	if _, err := decodePageToken(b, enc("p1:"+p.DownloadID.String()+":"+p.LastTicketID.String())); !errors.Is(err, ErrCopyStale) {
		t.Errorf("p1 = %v, want ErrCopyStale", err)
	}
}

func TestPageToken_Forgery(t *testing.T) {
	b := testBinding()
	p := pagePos{DownloadID: uuid.New(), LastTicketID: uuid.New()}
	tok := encodePageToken(b, p)
	other := uuid.New().String()
	for name, s := range map[string]string{
		"last ticket": resign(t, tok, func(pl string) string { return pl[:len(pl)-36] + other }),
		"download":    resign(t, tok, func(pl string) string { return "p2:" + other + pl[len("p2:")+36:] }),
		"other key":   encodePageToken(cursorBinding{key: CursorKey([]byte("x")), deviceID: b.deviceID, sessionID: b.sessionID}, p),
	} {
		if _, err := decodePageToken(b, s); !errors.Is(err, ErrInvalidCursor) {
			t.Errorf("%s: %v, want ErrInvalidCursor", name, err)
		}
	}
	otherDevice := cursorBinding{key: b.key, deviceID: uuid.New(), sessionID: b.sessionID}
	otherSession := cursorBinding{key: b.key, deviceID: b.deviceID, sessionID: uuid.New()}
	for name, x := range map[string]cursorBinding{"other device": otherDevice, "other session": otherSession} {
		if _, err := decodePageToken(x, tok); !errors.Is(err, ErrInvalidCursor) {
			t.Errorf("%s: %v, want ErrInvalidCursor", name, err)
		}
	}
}

func TestCursor_RoundTripAndGarbage(t *testing.T) {
	b := testBinding()
	scope := scopeFingerprint(KindOrganizer, nil, uuid.New(), true, nil, true)
	c := changeCursor{Xid: 123456789, ID: 42, Issued: time.Unix(1764438000, 0).UTC(), Scope: scope}
	got, err := decodeCursor(b, encodeCursor(b, c))
	if err != nil || got != c {
		t.Fatalf("round trip = %+v, %v; want %+v", got, err, c)
	}
	zero := changeCursor{Xid: 0, ID: 0, Issued: c.Issued, Scope: scope}
	if got, err := decodeCursor(b, encodeCursor(b, zero)); err != nil || got != zero {
		t.Fatalf("zero position = %+v, %v", got, err)
	}
	if n := len(encodeCursor(b, changeCursor{Xid: 1<<63 - 1, ID: 1<<63 - 1, Issued: c.Issued, Scope: scope})); n > maxCursorLen {
		t.Fatalf("longest cursor is %d characters, over %d", n, maxCursorLen)
	}
	enc := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	for name, s := range map[string]string{
		"empty":          "",
		"unsigned":       enc("c2:1:2:1764438000:" + scope),
		"page prefix":    b.sign("p2:1:2:3:" + scope),
		"negative xid":   b.sign("c2:-1:2:1764438000:" + scope),
		"plus sign":      b.sign("c2:+1:2:1764438000:" + scope),
		"leading zero":   b.sign("c2:01:2:1764438000:" + scope),
		"zero issued":    b.sign("c2:1:2:0:" + scope),
		"overflow":       b.sign("c2:99999999999999999999:2:1764438000:" + scope),
		"short scope":    b.sign("c2:1:2:1764438000:abc"),
		"upper scope":    b.sign("c2:1:2:1764438000:" + strings.ToUpper(scope)),
		"missing part":   b.sign("c2:1:2:" + scope),
		"extra part":     b.sign("c2:1:2:1764438000:" + scope + ":x"),
		"not base64 url": "c2:1:2",
	} {
		if _, err := decodeCursor(b, s); !errors.Is(err, ErrInvalidCursor) {
			t.Errorf("%s: %q = %v, want ErrInvalidCursor", name, s, err)
		}
	}
	if _, err := decodeCursor(b, enc("c1:1:2:1764438000:"+scope)); !errors.Is(err, ErrCopyStale) {
		t.Errorf("c1 = %v, want ErrCopyStale", err)
	}
}

func TestCursor_Forgery(t *testing.T) {
	b := testBinding()
	scope := scopeFingerprint(KindOrganizer, nil, b.sessionID, true, nil, true)
	c := changeCursor{Xid: 1000, ID: 42, Issued: time.Unix(1764438000, 0).UTC(), Scope: scope}
	cur := encodeCursor(b, c)
	for name, s := range map[string]string{
		"issued": resign(t, cur, func(string) string { return "c2:1000:42:1764999999:" + scope }),
		"xid":    resign(t, cur, func(string) string { return "c2:999:42:1764438000:" + scope }),
		"id":     resign(t, cur, func(string) string { return "c2:1000:1:1764438000:" + scope }),
	} {
		if _, err := decodeCursor(b, s); !errors.Is(err, ErrInvalidCursor) {
			t.Errorf("%s: %v, want ErrInvalidCursor", name, err)
		}
	}
	otherDevice := cursorBinding{key: b.key, deviceID: uuid.New(), sessionID: b.sessionID}
	otherSession := cursorBinding{key: b.key, deviceID: b.deviceID, sessionID: uuid.New()}
	for name, x := range map[string]cursorBinding{"other device": otherDevice, "other session": otherSession} {
		if _, err := decodeCursor(x, cur); !errors.Is(err, ErrInvalidCursor) {
			t.Errorf("%s: %v, want ErrInvalidCursor", name, err)
		}
	}
}

func TestReadCursor_IssuedInTheFuture(t *testing.T) {
	b := testBinding()
	now := time.Unix(1764438000, 0).UTC()
	scope := scopeFingerprint(KindOrganizer, nil, b.sessionID, true, nil, true)
	at := func(issued time.Time) string {
		return encodeCursor(b, changeCursor{Xid: 1, ID: 1, Issued: issued, Scope: scope})
	}
	if _, err := readCursor(b, at(now.Add(CopyCursorFutureSkew+time.Second)), now); !errors.Is(err, ErrInvalidCursor) {
		t.Errorf("issued more than the skew ahead: %v, want ErrInvalidCursor", err)
	}
	if _, err := readCursor(b, at(now.Add(CopyCursorFutureSkew)), now); err != nil {
		t.Errorf("issued exactly the skew ahead: %v", err)
	}
	if _, err := readCursor(b, at(now.Add(-time.Hour)), now); err != nil {
		t.Errorf("issued an hour ago: %v", err)
	}
	old := base64.RawURLEncoding.EncodeToString([]byte("c1:1:0:1764438000:" + scope))
	if _, err := readCursor(b, old, now); !errors.Is(err, ErrCopyStale) {
		t.Errorf("c1 cursor: %v, want ErrCopyStale", err)
	}
}

// The refusals below come before any database read: db is nil.
func TestCopyAndChanges_RefuseBeforeReading(t *testing.T) {
	ctx := context.Background()
	d := Device{ID: uuid.New(), OrgID: uuid.New(), Kind: KindOrganizer}
	session := uuid.New()
	now := time.Unix(1764438000, 0).UTC()
	if _, err := Changes(ctx, nil, nil, d, session, "x", 0, now, nil); err == nil || errors.Is(err, ErrInvalidCursor) {
		t.Errorf("Changes without a key: %v", err)
	}
	if _, err := CopyPage(ctx, nil, nil, d, session, "", 0, now, ScanSinks{}); err == nil {
		t.Errorf("CopyPage without a key: no error")
	}
	tok := encodePageToken(cursorBinding{key: testCursorKey, deviceID: d.ID, sessionID: uuid.New()}, pagePos{DownloadID: uuid.New(), LastTicketID: uuid.New()})
	if _, err := CopyPage(ctx, nil, testCursorKey, d, session, tok, 0, now, ScanSinks{}); !errors.Is(err, ErrInvalidCursor) {
		t.Errorf("page token of another session: %v, want ErrInvalidCursor", err)
	}
	oldTok := base64.RawURLEncoding.EncodeToString([]byte("p1:" + uuid.New().String() + ":" + uuid.New().String()))
	if _, err := CopyPage(ctx, nil, testCursorKey, d, session, oldTok, 0, now, ScanSinks{}); !errors.Is(err, ErrCopyStale) {
		t.Errorf("p1 page token: %v, want ErrCopyStale", err)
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

func TestBuildCopyTicketIncludesControllerMessage(t *testing.T) {
	message := "Use side entrance"
	got := buildCopyTicket(gen.ScannerCopyTicketRow{Message: &message}, nil, nil, false)
	if got.Message == nil || *got.Message != message {
		t.Fatalf("controller message not carried into copy: %v", got.Message)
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
		base.UseNumber = true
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

func TestSnapshotGeneration(t *testing.T) {
	got := scopeFingerprint("organizer", nil, uuid.Nil, true, nil, true)
	if got == "9bfc48ca7014768da26e90a4c0cad7f0cee2963d08e9b351d834f897acf7d700"[:len(got)] {
		t.Fatal("expected new snapshot generation")
	}
}
