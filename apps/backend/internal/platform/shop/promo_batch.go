package shop

// promo_batch.go - one-time promo codes for goods (migration 0251).
//
// An organization generates a batch of codes: a name, a percent off the goods
// subtotal (never the delivery fee, never tickets), an optional validity
// window and up to MaxPromoBatchCodes codes. Each code pays at most one shop
// order:
//
//   - the checkout locks the code row (FOR UPDATE) after the variants, so two
//     concurrent orders can never both take one code;
//   - the order that took it is written on the row (order_id): the code is
//     RESERVED while that order waits for payment inside its hold, FREE again
//     once the order expired or was cancelled unpaid, and USED once the order
//     was paid (paid_at set, or a paid, refunded or parked status). A refund
//     never gives the code back;
//   - the buyer types it in the same promo_code field as a "Refer a friend"
//     code; a personal code is looked up first, then a batch code.
//
// Codes are 12 characters of a 32-letter alphabet (60 random bits), so they
// cannot be guessed; the storefront route additionally limits wrong attempts
// per address.

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// Limits of a promo batch.
const (
	MaxPromoBatchCodes   = 5000
	MaxPromoBatchNameLen = 200
	// PromoCodeLen is the length of a generated code.
	PromoCodeLen = 12
	// promoCodeAlphabet has no 0/O, 1/I: a code read aloud or retyped from
	// paper is not misread.
	promoCodeAlphabet = "23456789ABCDEFGHJKLMNPQRSTUVWXYZ"
	// promoGenerateAttempts bounds the rounds of collision retries when a
	// batch is written (each round re-draws only the missing codes).
	promoGenerateAttempts = 8
)

// Stored and derived statuses of a batch.
const (
	PromoBatchActive      = "active"
	PromoBatchDeactivated = "deactivated"
	// Derived (effective_status): before valid_from, after valid_until.
	PromoBatchScheduled = "scheduled"
	PromoBatchEnded     = "ended"
)

// States of one code, as the CSV and the counts name them.
const (
	PromoCodeUnused   = "unused"
	PromoCodeReserved = "reserved"
	PromoCodeUsed     = "used"
)

// Refusals of a batch code at the checkout (422, the code field shows them).
const (
	// PromoCodeUsedUp: the code already paid an order.
	PromoCodeUsedUp = "promo.used"
	// PromoCodeInUse: an order waiting for its payment holds the code.
	PromoCodeInUse = "promo.in_use"
)

// ErrPromoBatchNotFound is the 404 of a batch id that is not the
// organization's.
var ErrPromoBatchNotFound = newErr(http.StatusNotFound, "shop.promo_batch_not_found", "promo code batch not found")

// PromoBatchInput is a new batch.
type PromoBatchInput struct {
	Name        string     `json:"name"`
	DiscountPct int        `json:"discount_pct"`
	Count       int        `json:"count"`
	ValidFrom   *time.Time `json:"valid_from"`
	ValidUntil  *time.Time `json:"valid_until"`
}

// PromoBatch is a batch with its code counts.
type PromoBatch struct {
	ID              uuid.UUID  `json:"id"`
	Name            string     `json:"name"`
	DiscountPct     int        `json:"discount_pct"`
	CodeCount       int        `json:"code_count"`
	ValidFrom       *time.Time `json:"valid_from"`
	ValidUntil      *time.Time `json:"valid_until"`
	Status          string     `json:"status"`
	EffectiveStatus string     `json:"effective_status"`
	UsedCount       int        `json:"used_count"`
	ReservedCount   int        `json:"reserved_count"`
	UnusedCount     int        `json:"unused_count"`
	CreatedAt       time.Time  `json:"created_at"`
	DeactivatedAt   *time.Time `json:"deactivated_at"`
}

// PromoCodeLine is one code of a batch as the CSV prints it.
type PromoCodeLine struct {
	Code        string
	State       string
	OrderNumber *int64
	UsedAt      *time.Time
}

func promoBatchInvalid(field, msg string) error {
	e := invalid("shop.promo_batch_invalid", msg)
	e.Details = map[string]any{"field": field}
	return e
}

func validatePromoBatch(in *PromoBatchInput, now time.Time) error {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || utf8.RuneCountInString(in.Name) > MaxPromoBatchNameLen || !textOK(in.Name, MaxPromoBatchNameLen) {
		return promoBatchInvalid("name", "name is required and limited to 200 characters")
	}
	if in.DiscountPct < 1 || in.DiscountPct > 100 {
		return promoBatchInvalid("discount_pct", "discount_pct must be between 1 and 100")
	}
	if in.Count < 1 || in.Count > MaxPromoBatchCodes {
		return promoBatchInvalid("count", fmt.Sprintf("count must be between 1 and %d", MaxPromoBatchCodes))
	}
	if in.ValidUntil != nil {
		if !in.ValidUntil.After(now) {
			return promoBatchInvalid("valid_until", "valid_until must be in the future")
		}
		if in.ValidFrom != nil && !in.ValidUntil.After(*in.ValidFrom) {
			return promoBatchInvalid("valid_until", "valid_until must be after valid_from")
		}
	}
	return nil
}

// NormalizePromoCode is the form a typed batch code is looked up in: upper
// case, spaces and dashes removed. "" when it cannot be a batch code.
func NormalizePromoCode(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(raw)) {
		switch {
		case r == ' ' || r == '-':
			continue
		case (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
		default:
			return ""
		}
	}
	s := b.String()
	if len(s) < 8 || len(s) > 32 {
		return ""
	}
	return s
}

// newPromoCodes draws n distinct codes from crypto/rand.
func newPromoCodes(n int) ([]string, error) {
	buf := make([]byte, n*PromoCodeLen)
	if _, err := rand.Read(buf); err != nil {
		return nil, fmt.Errorf("shop: promo code randomness: %w", err)
	}
	seen := make(map[string]struct{}, n)
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		var b [PromoCodeLen]byte
		for j := range b {
			// 256 is a multiple of 32: the low five bits are uniform.
			b[j] = promoCodeAlphabet[buf[i*PromoCodeLen+j]&31]
		}
		code := string(b[:])
		if _, dup := seen[code]; dup {
			continue
		}
		seen[code] = struct{}{}
		out = append(out, code)
	}
	return out, nil
}

const promoBatchColumns = `b.id, b.name, b.discount_pct, b.code_count, b.valid_from, b.valid_until, b.status,
    b.created_at, b.deactivated_at,
    count(c.id) FILTER (WHERE o.id IS NOT NULL AND (o.paid_at IS NOT NULL
        OR o.status IN ('paid', 'shipped', 'partially_refunded', 'refunded', 'manual_review')))::int,
    count(c.id) FILTER (WHERE o.id IS NOT NULL AND o.paid_at IS NULL AND o.status = 'pending_payment'
        AND o.expires_at > $2)::int`

const promoBatchFrom = `FROM shop_promo_batches b
LEFT JOIN shop_promo_codes c ON c.batch_id = b.id
LEFT JOIN shop_orders o ON o.id = c.order_id`

func scanPromoBatch(row pgx.Row, now time.Time) (PromoBatch, error) {
	var b PromoBatch
	var pct int16
	var count int32
	err := row.Scan(&b.ID, &b.Name, &pct, &count, &b.ValidFrom, &b.ValidUntil, &b.Status,
		&b.CreatedAt, &b.DeactivatedAt, &b.UsedCount, &b.ReservedCount)
	if err != nil {
		return PromoBatch{}, err
	}
	b.DiscountPct, b.CodeCount = int(pct), int(count)
	b.UnusedCount = max(0, b.CodeCount-b.UsedCount-b.ReservedCount)
	b.EffectiveStatus = promoBatchEffective(b.Status, b.ValidFrom, b.ValidUntil, now)
	return b, nil
}

func promoBatchEffective(status string, from, until *time.Time, now time.Time) string {
	switch {
	case status == PromoBatchDeactivated:
		return PromoBatchDeactivated
	case from != nil && now.Before(*from):
		return PromoBatchScheduled
	case until != nil && !now.Before(*until):
		return PromoBatchEnded
	}
	return PromoBatchActive
}

// CreatePromoBatch writes a batch and its codes in one transaction.
// createdBy is the acting person, nil for an API key.
func (s *Service) CreatePromoBatch(ctx context.Context, orgID uuid.UUID, createdBy *uuid.UUID, in PromoBatchInput) (PromoBatch, error) {
	if err := s.ready(); err != nil {
		return PromoBatch{}, err
	}
	now := time.Now()
	if err := validatePromoBatch(&in, now); err != nil {
		return PromoBatch{}, err
	}
	var id uuid.UUID
	err := s.inTx(ctx, func(tx pgx.Tx, _ *gen.Queries) error {
		if err := tx.QueryRow(ctx, `
INSERT INTO shop_promo_batches (org_id, name, discount_pct, code_count, valid_from, valid_until, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id`,
			orgID, in.Name, int16(in.DiscountPct), int32(in.Count), in.ValidFrom, in.ValidUntil, createdBy, //nolint:gosec // validated ranges
		).Scan(&id); err != nil {
			return err
		}
		missing := in.Count
		for attempt := 0; missing > 0; attempt++ {
			if attempt == promoGenerateAttempts {
				return fmt.Errorf("shop: %d promo codes still collide after %d rounds", missing, promoGenerateAttempts)
			}
			codes, err := newPromoCodes(missing)
			if err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `
INSERT INTO shop_promo_codes (batch_id, org_id, code)
SELECT $1, $2, c FROM unnest($3::text[]) AS c
ON CONFLICT (org_id, code) DO NOTHING`, id, orgID, codes)
			if err != nil {
				return err
			}
			missing -= int(tag.RowsAffected())
		}
		return nil
	})
	if err != nil {
		return PromoBatch{}, err
	}
	return s.GetPromoBatch(ctx, orgID, id)
}

// GetPromoBatch reads one batch of the organization with its counts.
func (s *Service) GetPromoBatch(ctx context.Context, orgID, id uuid.UUID) (PromoBatch, error) {
	if err := s.ready(); err != nil {
		return PromoBatch{}, err
	}
	now := time.Now()
	b, err := scanPromoBatch(s.db.QueryRow(ctx, `SELECT `+promoBatchColumns+` `+promoBatchFrom+`
WHERE b.org_id = $1 AND b.id = $3 GROUP BY b.id`, orgID, now, id), now)
	if errors.Is(err, pgx.ErrNoRows) {
		return PromoBatch{}, ErrPromoBatchNotFound
	}
	return b, err
}

// ListPromoBatches lists the organization's batches, newest first, with the
// database's clock.
func (s *Service) ListPromoBatches(ctx context.Context, orgID uuid.UUID) ([]PromoBatch, time.Time, error) {
	if err := s.ready(); err != nil {
		return nil, time.Time{}, err
	}
	now := time.Now()
	rows, err := s.db.Query(ctx, `SELECT `+promoBatchColumns+` `+promoBatchFrom+`
WHERE b.org_id = $1 GROUP BY b.id ORDER BY b.created_at DESC, b.id DESC`, orgID, now)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer rows.Close()
	out := []PromoBatch{}
	for rows.Next() {
		b, err := scanPromoBatch(rows, now)
		if err != nil {
			return nil, time.Time{}, err
		}
		out = append(out, b)
	}
	return out, now.UTC(), rows.Err()
}

// DeactivatePromoBatch switches a batch off: none of its codes applies to a
// new order any more. An order that already holds a code keeps its discount.
// Deactivating twice is a no-op.
func (s *Service) DeactivatePromoBatch(ctx context.Context, orgID, id uuid.UUID) (PromoBatch, error) {
	if err := s.ready(); err != nil {
		return PromoBatch{}, err
	}
	if _, err := s.db.Exec(ctx, `
UPDATE shop_promo_batches SET status = 'deactivated', deactivated_at = now(), updated_at = now()
WHERE org_id = $1 AND id = $2 AND status = 'active'`, orgID, id); err != nil {
		return PromoBatch{}, err
	}
	return s.GetPromoBatch(ctx, orgID, id)
}

// PromoBatchCodes returns a batch and every code of it with its state, in
// code order, for the CSV download.
func (s *Service) PromoBatchCodes(ctx context.Context, orgID, id uuid.UUID) (PromoBatch, []PromoCodeLine, error) {
	b, err := s.GetPromoBatch(ctx, orgID, id)
	if err != nil {
		return PromoBatch{}, nil, err
	}
	now := time.Now()
	rows, err := s.db.Query(ctx, `
SELECT c.code,
       CASE WHEN o.id IS NOT NULL AND (o.paid_at IS NOT NULL
                 OR o.status IN ('paid', 'shipped', 'partially_refunded', 'refunded', 'manual_review')) THEN 'used'
            WHEN o.id IS NOT NULL AND o.status = 'pending_payment' AND o.expires_at > $3 THEN 'reserved'
            ELSE 'unused' END,
       CASE WHEN o.id IS NOT NULL AND (o.paid_at IS NOT NULL
                 OR o.status IN ('paid', 'shipped', 'partially_refunded', 'refunded', 'manual_review')) THEN o.number END,
       CASE WHEN o.id IS NOT NULL AND (o.paid_at IS NOT NULL
                 OR o.status IN ('paid', 'shipped', 'partially_refunded', 'refunded', 'manual_review'))
            THEN COALESCE(o.paid_at, c.reserved_at) END
FROM shop_promo_codes c
LEFT JOIN shop_orders o ON o.id = c.order_id
WHERE c.org_id = $1 AND c.batch_id = $2
ORDER BY c.code`, orgID, id, now)
	if err != nil {
		return PromoBatch{}, nil, err
	}
	defer rows.Close()
	var out []PromoCodeLine
	for rows.Next() {
		var l PromoCodeLine
		if err := rows.Scan(&l.Code, &l.State, &l.OrderNumber, &l.UsedAt); err != nil {
			return PromoBatch{}, nil, err
		}
		out = append(out, l)
	}
	return b, out, rows.Err()
}

// PromoCodesActive reports whether the shop has a batch whose codes apply now
// and still has a code no order took: the storefront then shows its promo
// code field. A failed lookup answers false.
func (s *Service) PromoCodesActive(ctx context.Context, orgID uuid.UUID) bool {
	if s.ready() != nil {
		return false
	}
	var active bool
	err := s.db.QueryRow(ctx, `
SELECT EXISTS (
    SELECT 1 FROM shop_promo_batches b
    WHERE b.org_id = $1 AND b.status = 'active'
      AND (b.valid_from IS NULL OR b.valid_from <= $2)
      AND (b.valid_until IS NULL OR b.valid_until > $2)
      AND EXISTS (SELECT 1 FROM shop_promo_codes c WHERE c.batch_id = b.id AND c.order_id IS NULL))`,
		orgID, time.Now()).Scan(&active)
	if err != nil {
		s.logger.Warn("shop: promo code lookup for the storefront failed", "org_id", orgID.String(), "error", err.Error())
		return false
	}
	return active
}

// batchPromo is a batch code accepted for a cart.
type batchPromo struct {
	CodeID   uuid.UUID
	Pct      int64
	Discount int64
}

// checkBatchPromoTx judges a typed code as a batch code on the checkout's
// transaction and LOCKS its row until the transaction ends: call it after the
// variants are locked, and write the reservation (reserveBatchPromoTx) on the
// same transaction. It answers a stable refusal code, "" when the code
// applies.
func checkBatchPromoTx(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, raw string, subtotal int64, now time.Time) (batchPromo, string, error) {
	code := NormalizePromoCode(raw)
	if code == "" {
		return batchPromo{}, "promo.not_applicable", nil
	}
	var (
		p                batchPromo
		pct              int16
		status           string
		from, until      *time.Time
		holder           *uuid.UUID
		holderPaid       bool
		holderLiveUnpaid bool
	)
	err := tx.QueryRow(ctx, `
SELECT c.id, c.order_id, b.discount_pct, b.status, b.valid_from, b.valid_until
FROM shop_promo_codes c
JOIN shop_promo_batches b ON b.id = c.batch_id
WHERE c.org_id = $1 AND c.code = $2
FOR UPDATE OF c`, orgID, code).Scan(&p.CodeID, &holder, &pct, &status, &from, &until)
	if errors.Is(err, pgx.ErrNoRows) {
		return batchPromo{}, "promo.not_applicable", nil
	}
	if err != nil {
		return batchPromo{}, "", err
	}
	if promoBatchEffective(status, from, until, now) != PromoBatchActive {
		return batchPromo{}, "promo.not_active", nil
	}
	if holder != nil {
		// A new statement after the lock: it sees the holder order as the
		// transaction that reserved the code committed it.
		err := tx.QueryRow(ctx, `
SELECT paid_at IS NOT NULL OR status IN ('paid', 'shipped', 'partially_refunded', 'refunded', 'manual_review'),
       paid_at IS NULL AND status = 'pending_payment' AND expires_at > $2
FROM shop_orders WHERE id = $1`, *holder, now).Scan(&holderPaid, &holderLiveUnpaid)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return batchPromo{}, "", err
		}
		if holderPaid {
			return batchPromo{}, PromoCodeUsedUp, nil
		}
		if holderLiveUnpaid {
			return batchPromo{}, PromoCodeInUse, nil
		}
	}
	p.Pct = int64(pct)
	p.Discount = promoDiscount(subtotal, p.Pct)
	return p, "", nil
}

// promoDiscount is pct of the goods subtotal, rounded down (the rule of the
// "Refer a friend" code: the delivery fee is never discounted).
func promoDiscount(subtotal, pct int64) int64 {
	if subtotal <= 0 || pct <= 0 {
		return 0
	}
	if pct > 100 {
		pct = 100
	}
	return subtotal * pct / 100
}

// reserveBatchPromoTx writes the order that took the code (the row is locked
// by checkBatchPromoTx on the same transaction).
func reserveBatchPromoTx(ctx context.Context, tx pgx.Tx, codeID, orderID uuid.UUID, now time.Time) error {
	tag, err := tx.Exec(ctx, `UPDATE shop_promo_codes SET order_id = $2, reserved_at = $3 WHERE id = $1`, codeID, orderID, now)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("shop: promo code %s vanished while reserved", codeID)
	}
	return nil
}
