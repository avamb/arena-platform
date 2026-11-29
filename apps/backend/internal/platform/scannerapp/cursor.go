package scannerapp

// cursor.go — the opaque strings of the offline copy (spec 69 appendix D,
// MA-15): the page token of a download, the cursor of the change journal
// and the scope fingerprint of a device on a date.
//
//	page token  base64url("p1:<download_id>:<last_ticket_id>")
//	cursor      base64url("c1:<xid>:<id>:<issued_unix>:<scope>")
//
// The cursor is a position in the journal, (xid, id) of the last row
// returned (see migration 0231), the time it was issued and the scope it was
// issued for. Neither string is signed: a forged position only makes the
// device read rows of its own date again or miss them, never another date's
// or another organization's tickets.

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	pageTokenPrefix = "p1"
	cursorPrefix    = "c1"
	// scopeLen is the length of a scope fingerprint: 8 bytes in hex.
	scopeLen = 16
	// maxCursorLen bounds what is decoded at all.
	maxCursorLen = 256
)

// pagePos is the position of a download between two pages (a page token).
type pagePos struct {
	DownloadID   uuid.UUID
	LastTicketID uuid.UUID
}

func encodePageToken(p pagePos) string {
	return base64.RawURLEncoding.EncodeToString([]byte(pageTokenPrefix + ":" + p.DownloadID.String() + ":" + p.LastTicketID.String()))
}

func decodePageToken(s string) (pagePos, bool) {
	parts, ok := decodeOpaque(s, pageTokenPrefix, 3)
	if !ok {
		return pagePos{}, false
	}
	dl, err1 := uuid.Parse(parts[1])
	last, err2 := uuid.Parse(parts[2])
	if err1 != nil || err2 != nil || dl == uuid.Nil || len(parts[1]) != 36 || len(parts[2]) != 36 {
		return pagePos{}, false
	}
	return pagePos{DownloadID: dl, LastTicketID: last}, true
}

// changeCursor is a position in the change journal of a date.
type changeCursor struct {
	Xid    int64
	ID     int64
	Issued time.Time
	Scope  string
}

func encodeCursor(c changeCursor) string {
	raw := strings.Join([]string{
		cursorPrefix,
		strconv.FormatInt(c.Xid, 10),
		strconv.FormatInt(c.ID, 10),
		strconv.FormatInt(c.Issued.Unix(), 10),
		c.Scope,
	}, ":")
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeCursor(s string) (changeCursor, bool) {
	parts, ok := decodeOpaque(s, cursorPrefix, 5)
	if !ok {
		return changeCursor{}, false
	}
	xid, ok1 := parseNonNegative(parts[1])
	id, ok2 := parseNonNegative(parts[2])
	issued, ok3 := parseNonNegative(parts[3])
	if !ok1 || !ok2 || !ok3 || issued == 0 || !isScope(parts[4]) {
		return changeCursor{}, false
	}
	return changeCursor{Xid: xid, ID: id, Issued: time.Unix(issued, 0).UTC(), Scope: parts[4]}, true
}

// decodeOpaque decodes a base64url string into exactly n colon-separated
// parts, the first of which is prefix.
func decodeOpaque(s, prefix string, n int) ([]string, bool) {
	if s == "" || len(s) > maxCursorLen {
		return nil, false
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(s)
	if err != nil {
		return nil, false
	}
	parts := strings.Split(string(b), ":")
	if len(parts) != n || parts[0] != prefix {
		return nil, false
	}
	return parts, true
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
		kind, pass, sessionID.String(), strconv.FormatBool(allTiers), strings.Join(ids, ","), strconv.FormatBool(names),
	}, "|")
	sum := sha256.Sum256([]byte(in))
	return hex.EncodeToString(sum[:scopeLen/2])
}
