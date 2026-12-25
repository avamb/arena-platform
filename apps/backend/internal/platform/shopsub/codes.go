package shopsub

// codes.go — the e-mailed confirmation code of the letter link (spec 73 §8.2,
// stage S6b).
//
// A letter link may look, skip and cancel. To change money or the address
// with it (the box, the address, a new card, resume, pay now, revoke links)
// the page asks for a code: six digits, valid 15 minutes, burnt after five
// wrong entries, at most three an hour per subscription. Only SHA-256 of
// "<subscription id>:<code>" is stored.
//
// The request writes the code row and queues the letter (job
// shop_subscription.email, kind sub_code) on one transaction; the code itself
// is minted by the letter job when it sends (MintCode), so the digits never
// rest in worker_jobs. Until the letter is sent the row has no hash and no
// code matches it.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// Code rules (spec 73 §8.2).
const (
	CodeTTL         = 15 * time.Minute
	CodeMaxFailures = 5
	CodesPerHour    = 3
)

// JobEmail is the subscription letter job (handler: stage S7b).
const JobEmail = "shop_subscription.email"

// Letter kinds queued by the buyer's access routes.
const (
	EmailKindCode  = "sub_code"
	EmailKindLogin = "sub_login"
)

// emailMaxAttempts bounds the retries of a letter.
const emailMaxAttempts = worker.LetterMaxAttempts

// AccessLetterPayload is the payload of a code or sign-in letter: ids only,
// never the code or the token (the letter job mints them, MintCode and
// MintLoginToken).
type AccessLetterPayload struct {
	Kind           string `json:"kind"`
	SubscriptionID string `json:"subscription_id,omitempty"`
	OrgID          string `json:"org_id,omitempty"`
	CodeID         string `json:"code_id,omitempty"`
	LoginID        string `json:"login_id,omitempty"`
	// EventID names what the letter is about (letters.go): the journal entry
	// of a status change, the attempt of a payment or a payment link, the
	// cycle of a reminder.
	EventID string `json:"event_id,omitempty"`
	// Purpose separates two letters of one event (PurposeReminder).
	Purpose string `json:"purpose,omitempty"`
}

// Code refusals.
var (
	ErrCodeRequired = newErr(http.StatusForbidden, "shop_subscription.code_required",
		"enter the code from the e-mail we send you, or sign in with your e-mail, to make this change")
	ErrCodeInvalid = newErr(http.StatusForbidden, "shop_subscription.code_invalid",
		"the code is wrong or no longer valid; ask for a new one")
	ErrCodeLimit = newErr(http.StatusTooManyRequests, "shop.rate_limited",
		"too many codes were asked for in the last hour; wait and try again")
)

// EventCodeRequested is the journal entry of a code request (no code in it).
const EventCodeRequested = "code_requested"

// CodeHash is what the table stores of a code.
func CodeHash(subscriptionID uuid.UUID, code string) string {
	sum := sha256.Sum256([]byte(subscriptionID.String() + ":" + strings.TrimSpace(code)))
	return hex.EncodeToString(sum[:])
}

// CodeRequest is a queued code letter.
type CodeRequest struct {
	ID        uuid.UUID
	ExpiresAt time.Time
}

const countRecentShopSubscriptionCodes = `SELECT count(*) FROM shop_subscription_codes
WHERE subscription_id = $1 AND created_at > $2`

const insertShopSubscriptionCode = `INSERT INTO shop_subscription_codes (subscription_id, created_at, expires_at)
VALUES ($1, $2, $3) RETURNING id`

// RequestCode records a code request and queues its letter. More than
// CodesPerHour requests in an hour are refused with ErrCodeLimit.
func (s *Service) RequestCode(ctx context.Context, orgID, subscriptionID uuid.UUID, channel string) (CodeRequest, error) {
	if s == nil || s.o.DB == nil {
		return CodeRequest{}, errors.New("shopsub: the subscription service is not wired")
	}
	now := s.o.Now().UTC()
	// Housekeeping: a code is dead 15 minutes after it was asked for; nothing
	// here is needed after a week (the hourly limit looks back one hour).
	if _, err := s.o.DB.Exec(ctx, `DELETE FROM shop_subscription_codes WHERE expires_at < $1`, now.Add(-loginKeepRows)); err != nil {
		return CodeRequest{}, err
	}
	var out CodeRequest
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		q := gen.New(tx)
		sub, err := lockSubscription(ctx, q, subscriptionID, orgID)
		if err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(ctx, countRecentShopSubscriptionCodes, sub.ID, now.Add(-time.Hour)).Scan(&n); err != nil {
			return err
		}
		if n >= CodesPerHour {
			return ErrCodeLimit
		}
		out.ExpiresAt = now.Add(CodeTTL)
		if err := tx.QueryRow(ctx, insertShopSubscriptionCode, sub.ID, now, out.ExpiresAt).Scan(&out.ID); err != nil {
			return err
		}
		if _, err := worker.EnqueueInTx(ctx, tx, JobEmail, AccessLetterPayload{
			Kind: EmailKindCode, SubscriptionID: sub.ID.String(), OrgID: sub.OrgID.String(), CodeID: out.ID.String(),
		}, emailMaxAttempts); err != nil {
			return fmt.Errorf("shopsub: queue the code letter: %w", err)
		}
		return Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventCodeRequested, Actor: Actor{Type: ActorBuyer},
			Channel: channel, Data: map[string]any{"code_id": out.ID.String(), "expires_at": out.ExpiresAt}})
	})
	return out, err
}

// ErrCodeGone: the code row cannot be minted (expired, burnt, unknown); the
// letter job drops the letter.
var ErrCodeGone = errors.New("shopsub: the code request is expired, burnt or unknown")

const mintShopSubscriptionCode = `UPDATE shop_subscription_codes
SET    code_sha256 = $3, minted_at = $2
WHERE  id = $1 AND burned_at IS NULL AND expires_at > $2 AND subscription_id = $4
RETURNING expires_at`

const getShopSubscriptionCodeOwner = `SELECT subscription_id FROM shop_subscription_codes WHERE id = $1`

// MintedCode is a code ready for its letter.
type MintedCode struct {
	SubscriptionID uuid.UUID
	Code           string
	ExpiresAt      time.Time
}

// MintCode draws the six digits of a requested code and stores their hash;
// the letter job calls it when it sends (a retried letter draws new digits,
// the old ones stop working). ErrCodeGone when the request expired or burnt.
func MintCode(ctx context.Context, db gen.DBTX, codeID uuid.UUID, now time.Time) (MintedCode, error) {
	var sub uuid.UUID
	if err := db.QueryRow(ctx, getShopSubscriptionCodeOwner, codeID).Scan(&sub); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return MintedCode{}, ErrCodeGone
		}
		return MintedCode{}, err
	}
	code, err := sixDigits()
	if err != nil {
		return MintedCode{}, err
	}
	out := MintedCode{SubscriptionID: sub, Code: code}
	err = db.QueryRow(ctx, mintShopSubscriptionCode, codeID, now.UTC(), CodeHash(sub, code), sub).Scan(&out.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return MintedCode{}, ErrCodeGone
	}
	if err != nil {
		return MintedCode{}, err
	}
	return out, nil
}

func sixDigits() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

const liveShopSubscriptionCodes = `SELECT id, code_sha256 FROM shop_subscription_codes
WHERE  subscription_id = $1 AND burned_at IS NULL AND expires_at > $2 AND code_sha256 IS NOT NULL
ORDER  BY created_at DESC
FOR UPDATE`

const failShopSubscriptionCode = `UPDATE shop_subscription_codes
SET    failed_attempts = failed_attempts + 1,
       burned_at = CASE WHEN failed_attempts + 1 >= $2 THEN $3 ELSE burned_at END
WHERE  id = $1`

// VerifyCode checks a code against the subscription's live codes. A wrong
// code counts against every live code (and burns one at its fifth failure);
// the count is committed even though the caller refuses the request. A
// right code stays valid until it expires.
func VerifyCode(ctx context.Context, db DB, subscriptionID uuid.UUID, code string, now time.Time) error {
	code = strings.TrimSpace(code)
	if code == "" {
		return ErrCodeRequired
	}
	if len(code) != 6 || strings.Trim(code, "0123456789") != "" {
		code = "" // never matches, still counts as a failure
	}
	tx, err := db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	rows, err := tx.Query(ctx, liveShopSubscriptionCodes, subscriptionID, now.UTC())
	if err != nil {
		return err
	}
	type live struct {
		id   uuid.UUID
		hash string
	}
	var codes []live
	for rows.Next() {
		var c live
		if err := rows.Scan(&c.id, &c.hash); err != nil {
			rows.Close()
			return err
		}
		codes = append(codes, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(codes) == 0 {
		return ErrCodeInvalid
	}
	if code != "" {
		want := []byte(CodeHash(subscriptionID, code))
		for _, c := range codes {
			if subtle.ConstantTimeCompare([]byte(c.hash), want) == 1 {
				return nil
			}
		}
	}
	for _, c := range codes {
		if _, err := tx.Exec(ctx, failShopSubscriptionCode, c.id, CodeMaxFailures, now.UTC()); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	return ErrCodeInvalid
}
