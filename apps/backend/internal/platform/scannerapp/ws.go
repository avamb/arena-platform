package scannerapp

// ws.go — the one-time ticket of the hint socket and what the socket reads
// about its device (spec 69 section 5.3, MA-16). The socket itself and the
// fan-out between processes are in hub.go.

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// WSTicketWirePrefix starts every socket ticket. It differs from the device
// token prefixes, so a ticket is never accepted as a token and back.
const WSTicketWirePrefix = "swt_"

// WSTicketTTL is how long a socket ticket can open a socket.
const WSTicketTTL = 30 * time.Second

// WSTicketsPerDevice is how many tickets of one device may be alive at once.
const WSTicketsPerDevice = 10

// SocketSessionsLimit is how many dates one socket listens to at most (the
// nearest to now).
const SocketSessionsLimit = 2000

// The connect limit of the socket, per address (as the pairing limit,
// counted in the database, so it holds across processes).
const (
	SocketAttemptWindow          = 15 * time.Minute
	MaxSocketConnectsPerIP       = 300
	MaxFailedSocketConnectsPerIP = 30
	socketAttemptRetention       = time.Hour
)

var (
	// ErrTooManySocketAttempts: the address made too many connects in the
	// window.
	ErrTooManySocketAttempts = errors.New("scannerapp: too many socket connects")
	// ErrTooManyWSTickets: the device already holds WSTicketsPerDevice live
	// tickets.
	ErrTooManyWSTickets = errors.New("scannerapp: too many socket tickets")
	// ErrWSTicketInvalid: the ticket is malformed, unknown, already used or
	// expired. One answer for all.
	ErrWSTicketInvalid = errors.New("scannerapp: socket ticket not valid")
)

// IssueWSTicket stores a new socket ticket of d and returns it with its
// expiry. Expired tickets of every device are deleted on the way.
func IssueWSTicket(ctx context.Context, db TxDB, d Device, now time.Time) (string, time.Time, error) {
	var b [tokenBytes]byte
	// crypto/rand.Read never fails since Go 1.24.
	_, _ = rand.Read(b[:])
	raw := WSTicketWirePrefix + base64.RawURLEncoding.EncodeToString(b[:])
	expires := now.Add(WSTicketTTL).UTC()
	err := inTx(ctx, db, func(tx pgx.Tx) error {
		q := gen.New(tx)
		// One issue of the device at a time: the count and the insert below
		// cannot race with a parallel request.
		if err := q.LockScannerWsTicketsOfDevice(ctx, d.ID); err != nil {
			return fmt.Errorf("scannerapp: lock socket tickets: %w", err)
		}
		if _, err := q.DeleteExpiredScannerWsTickets(ctx, now); err != nil {
			return fmt.Errorf("scannerapp: delete expired socket tickets: %w", err)
		}
		n, err := q.CountLiveScannerWsTickets(ctx, d.ID, now)
		if err != nil {
			return fmt.Errorf("scannerapp: count socket tickets: %w", err)
		}
		if n >= WSTicketsPerDevice {
			return ErrTooManyWSTickets
		}
		if err := q.InsertScannerWsTicket(ctx, HashToken(raw), d.OrgID, d.ID, expires); err != nil {
			return fmt.Errorf("scannerapp: store socket ticket: %w", err)
		}
		return nil
	})
	if err != nil {
		return "", time.Time{}, err
	}
	return raw, expires, nil
}

// LooksLikeWSTicket reports whether raw has the shape of a socket ticket. It
// reads no database.
func LooksLikeWSTicket(raw string) bool {
	return hasTokenShape(raw, WSTicketWirePrefix)
}

// TakeWSTicket uses a socket ticket: it is deleted whatever happens next, so
// it opens one socket at most. It returns the device of the ticket, read
// again (DeviceByID): a device revoked since the ticket was issued is
// refused. ErrWSTicketInvalid for a malformed, unknown, used or expired
// ticket; the errors of DeviceByID for the device.
func TakeWSTicket(ctx context.Context, db gen.DBTX, raw string, now time.Time) (Device, error) {
	if !LooksLikeWSTicket(raw) {
		return Device{}, ErrWSTicketInvalid
	}
	row, err := gen.New(db).TakeScannerWsTicket(ctx, HashToken(raw))
	if errors.Is(err, pgx.ErrNoRows) {
		return Device{}, ErrWSTicketInvalid
	}
	if err != nil {
		return Device{}, fmt.Errorf("scannerapp: take socket ticket: %w", err)
	}
	if !row.ExpiresAt.After(now) {
		return Device{}, ErrWSTicketInvalid
	}
	d, err := DeviceByID(ctx, db, row.DeviceID, now)
	if err != nil {
		return Device{}, err
	}
	if d.OrgID != row.OrgID {
		return Device{}, ErrWSTicketInvalid
	}
	return d, nil
}

// DeviceByID reads a device by its id and refuses it like Authenticate does
// (ErrUnknown, ErrRevoked, ErrAccessEnded), except that the access token is
// not looked at: a socket outlives the hour of the token it was opened with.
func DeviceByID(ctx context.Context, db gen.DBTX, id uuid.UUID, now time.Time) (Device, error) {
	row, err := gen.New(db).GetScannerDeviceByID(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Device{}, ErrUnknown
	}
	if err != nil {
		return Device{}, fmt.Errorf("scannerapp: read device: %w", err)
	}
	return deviceFromRow(row, now)
}

// SocketSessions lists the dates d sees (the filter of GetSession and the
// copy), the nearest to now first, at most SocketSessionsLimit. A pass device
// without a pass sees nothing.
func SocketSessions(ctx context.Context, db gen.DBTX, d Device, now time.Time) ([]uuid.UUID, error) {
	pass := devicePass(d)
	if d.Kind == KindPass && pass == nil {
		return nil, nil
	}
	ids, err := gen.New(db).ListScannerSocketSessionIDs(ctx, d.OrgID, pass, now.Add(-OrganizerSessionsPast), now, SocketSessionsLimit)
	if err != nil {
		return nil, fmt.Errorf("scannerapp: list socket sessions: %w", err)
	}
	return ids, nil
}

// CheckSocketLimit refuses a connect with ErrTooManySocketAttempts when the
// address (ipHash = HashIP) made MaxSocketConnectsPerIP connects or
// MaxFailedSocketConnectsPerIP failed ones in the last SocketAttemptWindow.
func CheckSocketLimit(ctx context.Context, db gen.DBTX, ipHash string, now time.Time) error {
	total, failed, err := gen.New(db).CountScannerWsAttemptsByIP(ctx, ipHash, now.Add(-SocketAttemptWindow))
	if err != nil {
		return fmt.Errorf("scannerapp: count socket connects: %w", err)
	}
	if total >= MaxSocketConnectsPerIP || failed >= MaxFailedSocketConnectsPerIP {
		return ErrTooManySocketAttempts
	}
	return nil
}

// RecordSocketAttempt records one connect of the address and deletes the
// connects older than an hour.
func RecordSocketAttempt(ctx context.Context, db gen.DBTX, ipHash string, failed bool, now time.Time) error {
	q := gen.New(db)
	if _, err := q.DeleteOldScannerWsAttempts(ctx, now.Add(-socketAttemptRetention)); err != nil {
		return fmt.Errorf("scannerapp: delete old socket connects: %w", err)
	}
	if err := q.InsertScannerWsAttempt(ctx, ipHash, failed, now); err != nil {
		return fmt.Errorf("scannerapp: record socket connect: %w", err)
	}
	return nil
}
