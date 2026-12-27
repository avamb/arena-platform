package scannerapp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// Pair attempt outcomes (scanner_pair_attempts.outcome).
const (
	OutcomeOK       = "ok"
	OutcomeNotFound = "not_found"
	OutcomePassFull = "pass_full"
)

// The pairing attempt limit (spec 69 MA-11). Counted in the database, so it
// holds across API instances.
const (
	// PairAttemptWindow is the window the limit counts in.
	PairAttemptWindow = 15 * time.Minute
	// MaxFailedPairsPerIP: not_found attempts of one address in the window.
	MaxFailedPairsPerIP = 10
	// MaxPairsPerIP: all attempts of one address in the window.
	MaxPairsPerIP = 30
	// MaxFailedPairsPerCode: not_found and pass_full attempts of one code in
	// the window.
	MaxFailedPairsPerCode = 10
	// PairAttemptRetention: older attempts are deleted on every write.
	PairAttemptRetention = 24 * time.Hour
)

// codeInsertTries is how many fresh codes are tried when a random code hits
// an existing one (31^8 codes, practically never).
const codeInsertTries = 3

// IssuedCode is a pairing code shown once. Code is the raw normalized code;
// the link is PairLink(base, Code).
type IssuedCode struct {
	Code      string
	ExpiresAt time.Time
	// WorksUntil is when the code really stops: ExpiresAt, or the end of the
	// pass when it comes first; nil for a demo pass without an end.
	WorksUntil *time.Time
	// PassReenabled is true when IssuePassCode turned a revoked pass back on.
	PassReenabled bool
	// RevokedDevices are the devices of the pass IssuePassCode revoked
	// (reason ReasonPassEnded) because their upload term had ended; the
	// caller writes a v1.scanner_app.device_revoke audit event for each.
	RevokedDevices []uuid.UUID
	// ReplacedDevices are the devices IssueReplacingPassCode replaced at once,
	// because the pass was off.
	ReplacedDevices []uuid.UUID
	// ReplaceDevice: the first phone paired with the code takes the place of
	// the older devices of the pass.
	ReplaceDevice bool
}

// IssueOrganizerCode issues a one-time pairing code for the person's own
// phone in orgID, working for OrganizerCodeTTL. The person needs an active
// membership in orgID whose role holds scan.perform (platform roles do not
// count), else ErrMembershipRequired. The person's other unused codes in the
// organization are deleted in the same transaction.
func IssueOrganizerCode(ctx context.Context, db TxDB, orgID, userID uuid.UUID, now time.Time) (IssuedCode, error) {
	var out IssuedCode
	err := inTx(ctx, db, func(tx pgx.Tx) error {
		q := gen.New(tx)
		ok, err := q.UserCanScanInOrg(ctx, userID, orgID)
		if err != nil {
			return fmt.Errorf("scannerapp: check membership: %w", err)
		}
		if !ok {
			return ErrMembershipRequired
		}
		if err := q.DeleteOpenScannerOrganizerCodes(ctx, orgID, userID); err != nil {
			return fmt.Errorf("scannerapp: delete open codes: %w", err)
		}
		uid := userID
		exp := now.Add(OrganizerCodeTTL)
		code, err := insertCode(ctx, tx, gen.InsertScannerPairingCodeParams{
			OrgID: orgID, UserID: &uid, CreatedByUserID: &uid, CreatedAt: now, ExpiresAt: exp,
		})
		if err != nil {
			return err
		}
		out = IssuedCode{Code: code, ExpiresAt: exp}
		return nil
	})
	if err != nil {
		return IssuedCode{}, err
	}
	return out, nil
}

// IssuePassCode issues the pairing code of a pass of orgID: a code many
// phones may use until the pass is full. The code of a standing pass works
// StandingCodeTTL; any other is stored with PassCodeTTL (the window of the
// pass decides). Every earlier code of the pass is deleted, so one
// code is live per pass. A revoked pass is turned back on
// (IssuedCode.PassReenabled); its devices still inside their upload term
// become active again, the ones past it are revoked (pass_ended) in the same
// transaction and listed in IssuedCode.RevokedDevices. Refused: a pass not of the organization
// (ErrPassNotFound) and a standard or standing pass whose window is over
// (ErrPassWindowEnded). The pass row is locked FOR UPDATE.
func IssuePassCode(ctx context.Context, db TxDB, orgID, passID uuid.UUID, by *uuid.UUID, now time.Time) (IssuedCode, error) {
	return issuePassCode(ctx, db, orgID, passID, by, false, now)
}

// IssueReplacingPassCode is IssuePassCode for a new phone of the same
// controller: the first device paired with the code replaces the older
// devices of the pass in the pairing transaction. Until then they work as
// before; after it the code is an ordinary one. A replaced device may only
// send what it checked before, for PassUploadGrace (DeviceStateOf), and is then
// revoked (device_replaced). When the pass is OFF at now, its devices are
// replaced in this transaction, as of the moment the pass was turned off: the
// link turns the pass on, and they must not come back with it.
func IssueReplacingPassCode(ctx context.Context, db TxDB, orgID, passID uuid.UUID, by *uuid.UUID, now time.Time) (IssuedCode, error) {
	return issuePassCode(ctx, db, orgID, passID, by, true, now)
}

func issuePassCode(ctx context.Context, db TxDB, orgID, passID uuid.UUID, by *uuid.UUID, replace bool, now time.Time) (IssuedCode, error) {
	out := IssuedCode{ReplaceDevice: replace}
	err := inTx(ctx, db, func(tx pgx.Tx) error {
		q := gen.New(tx)
		p, err := q.LockScannerPassRow(ctx, passID, orgID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrPassNotFound
		}
		if err != nil {
			return fmt.Errorf("scannerapp: lock pass: %w", err)
		}
		if windowEnded(p.Kind, p.ValidUntil, now) {
			return ErrPassWindowEnded
		}
		if p.RevokedAt != nil {
			// Turned on again: the devices still inside their upload term
			// work in full again, the ones past it stay out.
			revoked, err := revokeDevicesIfReopened(ctx, q, p.ID, p.Kind, p.ValidUntil, p.RevokedAt, p.ValidUntil, nil, now)
			if err != nil {
				return err
			}
			out.RevokedDevices = revoked
			if err := q.ReenableScannerPass(ctx, p.ID); err != nil {
				return fmt.Errorf("scannerapp: re-enable pass: %w", err)
			}
			out.PassReenabled = true
		}
		if c, off := ClosureOf(p.Kind, p.ValidUntil, p.RevokedAt, now); off && replace {
			if out.ReplacedDevices, err = q.ReplaceScannerDevicesOfPass(ctx, p.ID, c.ClosedAt); err != nil {
				return fmt.Errorf("scannerapp: replace devices: %w", err)
			}
		}
		if err := q.DeleteScannerPassCodes(ctx, p.ID); err != nil {
			return fmt.Errorf("scannerapp: delete pass codes: %w", err)
		}
		pid := p.ID
		exp := now.Add(passCodeTTL(p.Kind))
		code, err := insertCode(ctx, tx, gen.InsertScannerPairingCodeParams{
			OrgID: orgID, PassID: &pid, CreatedByUserID: by, CreatedAt: now, ExpiresAt: exp,
			ReplaceDevice: replace,
		})
		if err != nil {
			return err
		}
		out.Code, out.ExpiresAt = code, exp
		out.WorksUntil = codeWorksUntil(p.Kind, exp, p.ValidUntil)
		return nil
	})
	if err != nil {
		return IssuedCode{}, err
	}
	return out, nil
}

// codeWorksUntil is when a pass code that expires at exp really stops working.
func codeWorksUntil(kind string, exp time.Time, validUntil *time.Time) *time.Time {
	switch {
	case validUntil != nil && validUntil.Before(exp):
		end := *validUntil
		return &end
	case kind == PassKindStanding:
		return &exp
	}
	return nil
}

// insertCode stores a fresh code under a SAVEPOINT and tries another one
// when the random code is already taken.
func insertCode(ctx context.Context, tx pgx.Tx, p gen.InsertScannerPairingCodeParams) (string, error) {
	for i := 0; i < codeInsertTries; i++ {
		code, err := NewCode()
		if err != nil {
			return "", fmt.Errorf("scannerapp: new code: %w", err)
		}
		p.CodeHash = HashCode(code)
		err = inTx(ctx, tx, func(sp pgx.Tx) error { return gen.New(sp).InsertScannerPairingCode(ctx, p) })
		if err == nil {
			return code, nil
		}
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "23505" {
			continue
		}
		return "", fmt.Errorf("scannerapp: insert code: %w", err)
	}
	return "", errors.New("scannerapp: insert code: no free code")
}

// windowEnded reports whether a pass of this kind and valid_until can no
// longer check at now: the pass is closed by its window (ClosureOf, without
// the turn-off).
func windowEnded(kind string, validUntil *time.Time, now time.Time) bool {
	_, closed := ClosureOf(kind, validUntil, nil, now)
	return closed
}

// PairParams is the body of a pairing-code exchange.
type PairParams struct {
	// Code is the code as typed; it is normalized here.
	Code     string
	Platform string // PlatformIOS | PlatformAndroid | PlatformOther
	// DeviceLabel may be empty; at most MaxLabelLen characters.
	DeviceLabel string
	// ControllerName is kept for a pass code and ignored for an organizer
	// code; at most MaxLabelLen characters. The controller name of the pass,
	// when it has one, wins over it.
	ControllerName string
}

// PairResult is a new device with its tokens, shown once.
type PairResult struct {
	Device           Device
	AccessToken      string
	AccessExpiresAt  time.Time
	RefreshToken     string
	RefreshExpiresAt time.Time
	// ReplacedDevices are the older devices of the pass a replacing code
	// took the place of (device_replaced); ExpiredDevices are the devices of
	// the pass revoked because their refresh token had expired
	// (refresh_expired). The caller writes a v1.scanner_app.device_revoke
	// audit event for each.
	ReplacedDevices []uuid.UUID
	ExpiredDevices  []uuid.UUID
}

// Pair exchanges a pairing code for a new device in ONE transaction. The lock
// order is the one of IssuePassCode and DisablePass, pass before code: the
// code is read without a lock, for a pass code the pass row is locked FOR
// UPDATE, then the code row is locked and read again (a code deleted in the
// meantime is ErrCodeNotFound). Two phones on the last place of a pass
// serialize on the pass: one gets the device, the other ErrPassFull. A
// replacing code (IssueReplacingPassCode) replaces the older devices of the
// pass under that same lock, before the places are counted, and becomes an
// ordinary code. A device whose refresh token has expired takes no place: it is
// revoked under the lock. The codes of a standing pass are deleted by the
// pairing that fills it. Refused with ErrInvalidDevice (label, controller name or
// platform wrong: a bad body, not counted as an attempt) and ErrCodeNotFound
// (unknown, wrong shape, used or expired organizer code, the person lost
// scan.perform, pass revoked or ended, organization archived). The attempt
// limit and the attempt record are the caller's: CheckPairLimit before,
// RecordPairAttempt with PairOutcome(err) after.
func Pair(ctx context.Context, db TxDB, p PairParams, now time.Time) (PairResult, error) {
	label, err := checkDevice(DeviceParams{Label: p.DeviceLabel, Platform: p.Platform})
	if err != nil {
		return PairResult{}, err
	}
	controller := strings.TrimSpace(p.ControllerName)
	if len([]rune(controller)) > MaxLabelLen {
		return PairResult{}, ErrInvalidDevice
	}
	if _, ok := NormalizeCode(p.Code); !ok {
		return PairResult{}, ErrCodeNotFound
	}
	var res PairResult
	codeHash := HashCode(p.Code)
	err = inTx(ctx, db, func(tx pgx.Tx) error {
		q := gen.New(tx)
		// One lock order with IssuePassCode and DisablePass: the pass first,
		// then its code. The code is read without a lock to learn its kind,
		// then locked (after the pass, for a pass code) and read again.
		peek, err := q.GetScannerPairingCode(ctx, codeHash)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrCodeNotFound
		}
		if err != nil {
			return fmt.Errorf("scannerapp: read code: %w", err)
		}
		var ps gen.ScannerPassLockRow
		if peek.PassID != nil {
			ps, err = q.LockScannerPass(ctx, *peek.PassID, peek.OrgID)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrCodeNotFound
			}
			if err != nil {
				return fmt.Errorf("scannerapp: lock pass: %w", err)
			}
		}
		c, err := q.LockScannerPairingCode(ctx, codeHash)
		if errors.Is(err, pgx.ErrNoRows) {
			// Deleted by a new link or a turn-off while the pass was waited for.
			return ErrCodeNotFound
		}
		if err != nil {
			return fmt.Errorf("scannerapp: lock code: %w", err)
		}
		if c.ID != peek.ID {
			// Another code row under the same hash: its owner is not the one
			// locked above (a code row never changes its pass or person).
			return ErrCodeNotFound
		}
		if c.OrgArchived || !c.ExpiresAt.After(now) {
			return ErrCodeNotFound
		}
		ins := gen.InsertPairedScannerDeviceParams{
			OrgID: c.OrgID, Label: label, Platform: p.Platform, CreatedAt: now,
			AccessExpiresAt: now.Add(AccessTokenTTL), RefreshExpiresAt: now.Add(RefreshTokenTTL),
		}
		var replaced, expired []uuid.UUID
		d := Device{OrgID: c.OrgID, Label: label, Platform: p.Platform, PairConfirmed: true, State: StateActive}
		switch {
		case c.UserID != nil:
			if c.UsedAt != nil {
				return ErrCodeNotFound
			}
			ok, err := q.UserCanScanInOrg(ctx, *c.UserID, c.OrgID)
			if err != nil {
				return fmt.Errorf("scannerapp: check membership: %w", err)
			}
			if !ok {
				return ErrCodeNotFound
			}
			ins.UserID = c.UserID
			d.UserID, d.Kind = c.UserID, KindOrganizer
		case c.PassID != nil:
			if ps.RevokedAt != nil || windowEnded(ps.Kind, ps.ValidUntil, now) {
				return ErrCodeNotFound
			}
			if expired, err = q.ExpireScannerDevicesOfPass(ctx, ps.ID, now); err != nil {
				return fmt.Errorf("scannerapp: expire devices: %w", err)
			}
			if c.ReplaceDevice {
				replaced, err = q.ReplaceScannerDevicesOfPass(ctx, ps.ID, now)
				if err != nil {
					return fmt.Errorf("scannerapp: replace devices: %w", err)
				}
				if err := q.ClearScannerPairingCodeReplace(ctx, c.ID); err != nil {
					return fmt.Errorf("scannerapp: spend the replacement: %w", err)
				}
			}
			n, err := q.CountLiveScannerDevicesOfPass(ctx, ps.ID, now)
			if err != nil {
				return fmt.Errorf("scannerapp: count devices: %w", err)
			}
			if n >= int64(ps.MaxDevices) {
				return ErrPassFull
			}
			if ps.Kind == PassKindStanding && n+1 >= int64(ps.MaxDevices) {
				if err := q.DeleteScannerPassCodes(ctx, ps.ID); err != nil {
					return fmt.Errorf("scannerapp: delete the codes of a full pass: %w", err)
				}
			}
			if ps.ControllerName != nil {
				controller = strings.TrimSpace(*ps.ControllerName)
			}
			ins.PassID, ins.ControllerName = c.PassID, controller
			ins.RefreshExpiresAt = now.Add(refreshTTL(&ps.Kind))
			d.PassID, d.Kind, d.ControllerName = c.PassID, KindPass, controller
		default:
			return ErrCodeNotFound
		}
		access, accessHash, err := NewToken()
		if err != nil {
			return fmt.Errorf("scannerapp: new token: %w", err)
		}
		refresh, refreshHash, err := NewRefreshToken()
		if err != nil {
			return fmt.Errorf("scannerapp: new refresh token: %w", err)
		}
		ins.AccessTokenHash, ins.RefreshTokenHash = accessHash, refreshHash
		id, err := q.InsertPairedScannerDevice(ctx, ins)
		if err != nil {
			return fmt.Errorf("scannerapp: insert device: %w", err)
		}
		if c.UserID != nil {
			if err := q.MarkScannerPairingCodeUsed(ctx, c.ID, now, id); err != nil {
				return fmt.Errorf("scannerapp: spend code: %w", err)
			}
		}
		d.ID = id
		res = PairResult{
			Device: d, AccessToken: access, AccessExpiresAt: ins.AccessExpiresAt,
			RefreshToken: refresh, RefreshExpiresAt: ins.RefreshExpiresAt,
			ReplacedDevices: replaced, ExpiredDevices: expired,
		}
		return nil
	})
	if err != nil {
		return PairResult{}, err
	}
	return res, nil
}

// PairOutcome maps the result of Pair to the outcome RecordPairAttempt
// stores. counted is false for an error that is not an attempt of a code
// (a bad body, a database failure).
func PairOutcome(err error) (outcome string, counted bool) {
	switch {
	case err == nil:
		return OutcomeOK, true
	case errors.Is(err, ErrCodeNotFound):
		return OutcomeNotFound, true
	case errors.Is(err, ErrPassFull):
		return OutcomePassFull, true
	default:
		return "", false
	}
}

// CheckPairLimit refuses a pairing attempt before the code is looked at,
// with *TooManyAttemptsError (errors.Is ErrTooManyAttempts), when in the
// last PairAttemptWindow the address (ipHash = HashIP) made
// MaxFailedPairsPerIP not_found attempts or MaxPairsPerIP attempts of any
// outcome, or the code (codeHash = HashCode of the typed code) had
// MaxFailedPairsPerCode not_found / pass_full attempts. RetryAfter is the
// time until the oldest counted attempt leaves the window, at least one
// second. A refusal is not recorded.
func CheckPairLimit(ctx context.Context, db gen.DBTX, ipHash, codeHash string, now time.Time) error {
	q := gen.New(db)
	since := now.Add(-PairAttemptWindow)
	ip, err := q.ScannerPairAttemptsByIP(ctx, ipHash, since)
	if err != nil {
		return fmt.Errorf("scannerapp: count attempts of address: %w", err)
	}
	nCode, oldestCode, err := q.ScannerPairAttemptsByCode(ctx, codeHash, since)
	if err != nil {
		return fmt.Errorf("scannerapp: count attempts of code: %w", err)
	}
	var wait time.Duration
	hit := false
	consider := func(over bool, oldest *time.Time) {
		if !over {
			return
		}
		hit = true
		if d := retryAfter(oldest, now); d > wait {
			wait = d
		}
	}
	consider(ip.Failed >= MaxFailedPairsPerIP, ip.OldestFailed)
	consider(ip.All >= MaxPairsPerIP, ip.OldestAll)
	consider(nCode >= MaxFailedPairsPerCode, oldestCode)
	if !hit {
		return nil
	}
	return &TooManyAttemptsError{RetryAfter: wait}
}

// retryAfter is leavesWindow for the window of the pairing attempts.
func retryAfter(oldest *time.Time, now time.Time) time.Duration {
	return leavesWindow(oldest, PairAttemptWindow, now)
}

// leavesWindow is the time until what happened at oldest leaves the window,
// rounded up to a whole second and at least one second.
func leavesWindow(oldest *time.Time, window time.Duration, now time.Time) time.Duration {
	if oldest == nil {
		return time.Second
	}
	d := oldest.Add(window).Sub(now)
	if r := d % time.Second; r != 0 {
		d += time.Second - r
	}
	if d < time.Second {
		d = time.Second
	}
	return d
}

// RecordPairAttempt records one exchange of a code (outcome OutcomeOK,
// OutcomeNotFound or OutcomePassFull) and deletes the attempts older than
// PairAttemptRetention.
func RecordPairAttempt(ctx context.Context, db gen.DBTX, ipHash, codeHash, outcome string, now time.Time) error {
	switch outcome {
	case OutcomeOK, OutcomeNotFound, OutcomePassFull:
	default:
		return ErrInvalidOutcome
	}
	q := gen.New(db)
	if err := q.InsertScannerPairAttempt(ctx, ipHash, codeHash, outcome, now); err != nil {
		return fmt.Errorf("scannerapp: record attempt: %w", err)
	}
	if err := q.DeleteOldScannerPairAttempts(ctx, now.Add(-PairAttemptRetention)); err != nil {
		return fmt.Errorf("scannerapp: delete old attempts: %w", err)
	}
	return nil
}
