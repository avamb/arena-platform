// Package doorbutton is the callback data of the buttons under a door
// reminder (spec 75, section 5). arena-worker writes them (doorreminder),
// arena-bot reads them (eventbot), so the encoding lives between the two.
//
// The person may be working in another organization, so every button names its
// own. A Telegram button carries at most 64 bytes, so a UUID is written as 22
// characters.
package doorbutton

import (
	"encoding/base64"
	"strings"

	"github.com/google/uuid"
)

// The kinds of the buttons, after the "sp:" of the controllers' presses.
const (
	KindControllers   = "rh"
	KindAddController = "ra"
	KindConnectPhone  = "rp"
)

const prefix = "sp:"

func short(id uuid.UUID) string { return base64.RawURLEncoding.EncodeToString(id[:]) }

// ParseID reads one UUID of a button.
func ParseID(s string) (uuid.UUID, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return uuid.Nil, false
	}
	id, err := uuid.FromBytes(raw)
	return id, err == nil
}

// Controllers opens the controllers screen of an organization.
func Controllers(orgID uuid.UUID) string { return prefix + KindControllers + ":" + short(orgID) }

// AddController adds a controller for one date.
func AddController(orgID, sessionID uuid.UUID) string {
	return prefix + KindAddController + ":" + short(orgID) + ":" + short(sessionID)
}

// ConnectPhone makes the link of the person's own phone.
func ConnectPhone(orgID uuid.UUID) string { return prefix + KindConnectPhone + ":" + short(orgID) }

// IsKind reports whether kind (the part after "sp:") is a reminder's button.
func IsKind(kind string) bool {
	return kind == KindControllers || kind == KindAddController || kind == KindConnectPhone
}

// Is reports whether the callback data is a reminder's button.
func Is(data string) bool {
	rest, ok := strings.CutPrefix(data, prefix)
	if !ok {
		return false
	}
	kind, _, _ := strings.Cut(rest, ":")
	return IsKind(kind)
}
