package scannerapp

// cursor.go — the opaque strings of the offline copy (spec 69 appendix D,
// MA-15): the page token of a download, the cursor of the change journal
// and the scope fingerprint of a device on a date.
//
//	page token  base64url("p2:<download_id>:<last_ticket_id>:<mac>")
//	cursor      base64url("c2:<xid>:<id>:<issued_unix>:<scope>:<mac>")
//
// The cursor is a position in the journal, (xid, id) of the last row
// returned (see migration 0232), the time it was issued and the scope it was
// issued for. Both strings are signed: <mac> is base64url of HMAC-SHA256
// (key CursorKey) over the payload before it, the device id and the session
// id. The device and the session are not in the string; a string of another
// device or another date does not verify. The unsigned formats p1 and c1 of
// earlier versions are refused as stale.

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	pageTokenPrefix = "p2"
	cursorPrefix    = "c2"
	// pageTokenPrefixV1 and cursorPrefixV1 are the unsigned formats of
	// earlier versions: refused ErrCopyStale.
	pageTokenPrefixV1 = "p1"
	cursorPrefixV1    = "c1"
	// scopeLen is the length of a scope fingerprint: 8 bytes in hex.
	scopeLen = 16
	// maxCursorLen bounds what is decoded at all.
	maxCursorLen = 256
	// cursorKeyLabel derives the cursor key from the server secret.
	cursorKeyLabel = "arena/scanner-app/copy-cursor/v1"
	// CopyCursorFutureSkew: a cursor issued later than now plus this is
	// refused ErrInvalidCursor.
	CopyCursorFutureSkew = 2 * time.Minute
)

// errNoCursorKey: CopyPage or Changes was called without a key.
var errNoCursorKey = errors.New("scannerapp: no copy cursor key")

// CursorKey derives the key of the page tokens and cursors from the server
// secret: HMAC-SHA256(secret, "arena/scanner-app/copy-cursor/v1").
func CursorKey(secret []byte) []byte {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(cursorKeyLabel))
	return m.Sum(nil)
}

func sectorScopeFingerprint(base string, version, current *uuid.UUID, keys []string) string {
	ordered := append([]string(nil), keys...)
	sort.Strings(ordered)
	raw, _ := json.Marshal([]any{base, version, current, ordered})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:scopeLen/2])
}

// cursorBinding is what a signature is bound to besides the payload.
type cursorBinding struct {
	key       []byte
	deviceID  uuid.UUID
	sessionID uuid.UUID
}

func (b cursorBinding) mac(payload string) []byte {
	m := hmac.New(sha256.New, b.key)
	m.Write([]byte(payload))
	m.Write([]byte{0})
	m.Write([]byte(b.deviceID.String()))
	m.Write([]byte{0})
	m.Write([]byte(b.sessionID.String()))
	return m.Sum(nil)
}

// sign returns base64url(payload + ":" + base64url(mac)).
func (b cursorBinding) sign(payload string) string {
	sig := base64.RawURLEncoding.EncodeToString(b.mac(payload))
	return base64.RawURLEncoding.EncodeToString([]byte(payload + ":" + sig))
}

// openSigned decodes s, checks its signature and returns the payload parts
// (n parts, the first of which is prefix). A string of the unsigned format
// oldPrefix is ErrCopyStale; anything else that does not verify is
// ErrInvalidCursor.
func (b cursorBinding) openSigned(s, prefix, oldPrefix string, n int) ([]string, error) {
	if s == "" || len(s) > maxCursorLen {
		return nil, ErrInvalidCursor
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(s)
	if err != nil {
		return nil, ErrInvalidCursor
	}
	str := string(raw)
	if strings.HasPrefix(str, oldPrefix+":") {
		return nil, ErrCopyStale
	}
	i := strings.LastIndexByte(str, ':')
	if i < 0 {
		return nil, ErrInvalidCursor
	}
	payload := str[:i]
	sig, err := base64.RawURLEncoding.Strict().DecodeString(str[i+1:])
	if err != nil || len(sig) != sha256.Size || len(b.key) == 0 {
		return nil, ErrInvalidCursor
	}
	if !hmac.Equal(sig, b.mac(payload)) {
		return nil, ErrInvalidCursor
	}
	parts := strings.Split(payload, ":")
	if len(parts) != n || parts[0] != prefix {
		return nil, ErrInvalidCursor
	}
	return parts, nil
}

// pagePos is the position of a download between two pages (a page token).
type pagePos struct {
	DownloadID   uuid.UUID
	LastTicketID uuid.UUID
}

func encodePageToken(b cursorBinding, p pagePos) string {
	return b.sign(pageTokenPrefix + ":" + p.DownloadID.String() + ":" + p.LastTicketID.String())
}

// decodePageToken reads a page token of b: ErrInvalidCursor or ErrCopyStale
// on refusal.
func decodePageToken(b cursorBinding, s string) (pagePos, error) {
	parts, err := b.openSigned(s, pageTokenPrefix, pageTokenPrefixV1, 3)
	if err != nil {
		return pagePos{}, err
	}
	dl, err1 := uuid.Parse(parts[1])
	last, err2 := uuid.Parse(parts[2])
	if err1 != nil || err2 != nil || dl == uuid.Nil || len(parts[1]) != 36 || len(parts[2]) != 36 {
		return pagePos{}, ErrInvalidCursor
	}
	return pagePos{DownloadID: dl, LastTicketID: last}, nil
}

// changeCursor is a position in the change journal of a date.
type changeCursor struct {
	Xid    int64
	ID     int64
	Issued time.Time
	Scope  string
}

func encodeCursor(b cursorBinding, c changeCursor) string {
	raw := strings.Join([]string{
		cursorPrefix,
		strconv.FormatInt(c.Xid, 10),
		strconv.FormatInt(c.ID, 10),
		strconv.FormatInt(c.Issued.Unix(), 10),
		c.Scope,
	}, ":")
	return b.sign(raw)
}

// decodeCursor reads a cursor of b: ErrInvalidCursor or ErrCopyStale on
// refusal.
func decodeCursor(b cursorBinding, s string) (changeCursor, error) {
	parts, err := b.openSigned(s, cursorPrefix, cursorPrefixV1, 5)
	if err != nil {
		return changeCursor{}, err
	}
	xid, ok1 := parseNonNegative(parts[1])
	id, ok2 := parseNonNegative(parts[2])
	issued, ok3 := parseNonNegative(parts[3])
	if !ok1 || !ok2 || !ok3 || issued == 0 || !isScope(parts[4]) {
		return changeCursor{}, ErrInvalidCursor
	}
	return changeCursor{Xid: xid, ID: id, Issued: time.Unix(issued, 0).UTC(), Scope: parts[4]}, nil
}

// parseNonNegative parses a plain decimal number >= 0 (no sign, no leading
// zero but for "0" itself).
func parseNonNegative(s string) (int64, bool) {
	if s == "" || (len(s) > 1 && s[0] == '0') {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseInt(s, 10, 64)
	return v, err == nil
}

func isScope(s string) bool {
	if len(s) != scopeLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// scopeFingerprint is the scope of a device on a date as 8 bytes of SHA-256
// in hex: the kind of the device, its pass, the date, whether the pass takes
// every category, its categories (sorted) and whether it may see names (the
// right, not the time-limited names_included). A change of any of them makes
// the copy stale. The date is part of it so a cursor of one date is never
// read against another.
func scopeFingerprint(kind string, passID *uuid.UUID, sessionID uuid.UUID, allTiers bool, tierIDs []uuid.UUID, names bool) string {
	ids := make([]string, 0, len(tierIDs))
	if !allTiers {
		for _, t := range tierIDs {
			ids = append(ids, t.String())
		}
		sort.Strings(ids)
	}
	pass := ""
	if passID != nil {
		pass = passID.String()
	}
	in := strings.Join([]string{
		"snapshot-v2", kind, pass, sessionID.String(), strconv.FormatBool(allTiers), strings.Join(ids, ","), strconv.FormatBool(names),
	}, "|")
	sum := sha256.Sum256([]byte(in))
	return hex.EncodeToString(sum[:scopeLen/2])
}
