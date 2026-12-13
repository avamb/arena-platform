package scannerapp

import "github.com/google/uuid"

// ResignCursorXidForTest returns cursor (of device d on the date sessionID,
// signed with key) with its transaction id replaced and signed again, for the
// tests of package scannerapp_test.
func ResignCursorXidForTest(key []byte, d Device, sessionID uuid.UUID, cursor string, xid int64) (string, error) {
	b := cursorBinding{key: key, deviceID: d.ID, sessionID: sessionID}
	c, err := decodeCursor(b, cursor)
	if err != nil {
		return "", err
	}
	c.Xid = xid
	return encodeCursor(b, c), nil
}
