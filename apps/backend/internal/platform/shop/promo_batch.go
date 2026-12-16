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

// newPromoCodes draws n distinct codes from crypto/rand. n is bounded by
// MaxPromoBatchCodes before anything is allocated.
func newPromoCodes(n int) ([]string, error) {
	if n < 1 || n > MaxPromoBatchCodes {
		return nil, fmt.Errorf("shop: %d promo codes requested, the limit is %d", n, MaxPromoBatchCodes)
	}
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

// Every decision about a code reads the database clock (now()), the clock the
// payment path uses for holds (ShopOrderHoldLive), never the Go clock.
const (
	// promoOrderConsumed: an order that took money (or may have) uses its code
	// up for good, refunds included.
	promoOrderConsumed = `(%[1]s.paid_at IS NOT NULL
        OR %[1]s.status IN ('paid', 'shipped', 'partially_refunded', 'refunded', 'manual_review'))`
	// promoHolderLive: the order holds its code while it waits for payment
	// inside its hold.
	promoHolderLive = `(%[1]s.paid_at IS NULL AND %[1]s.status = 'pending_payment' AND %[1]s.expires_at > now())`
)

var (
	promoCodeUsedSQL = `EXISTS (SELECT 1 FROM shop_promo_code_orders h JOIN shop_orders ho ON ho.id = h.order_id
        WHERE h.code_id = c.id AND ` + fmt.Sprintf(promoOrderConsumed, "ho") + `)`
	promoCodeReservedSQL = `(o.id IS NOT NULL AND ` + fmt.Sprintf(promoHolderLive, "o") + `)`

	promoBatchColumns = `b.id, b.name, b.discount_pct, b.code_count, b.valid_from, b.valid_until, b.status,
    b.created_at, b.deactivated_at,
    count(c.id) FILTER (WHERE ` + promoCodeUsedSQL + `)::int,
    count(c.id) FILTER (WHERE NOT ` + promoCodeUsedSQL + ` AND ` + promoCodeReservedSQL + `)::int,
    now()`
)

const promoBatchFrom = `FROM shop_promo_batches b
LEFT JOIN shop_promo_codes c ON c.batch_id = b.id
LEFT JOIN shop_orders o ON o.id = c.order_id`

func scanPromoBatch(row pgx.Row) (PromoBatch, time.Time, error) {
	var b PromoBatch
	var pct int16
	var count int32
	var now time.Time
	err := row.Scan(&b.ID, &b.Name, &pct, &count, &b.ValidFrom, &b.ValidUntil, &b.Status,
		&b.CreatedAt, &b.DeactivatedAt, &b.UsedCount, &b.ReservedCount, &now)
	if err != nil {
		return PromoBatch{}, time.Time{}, err
	}
	b.DiscountPct, b.CodeCount = int(pct), int(count)
	b.UnusedCount = max(0, b.CodeCount-b.UsedCount-b.ReservedCount)
	b.EffectiveStatus = promoBatchEffective(b.Status, b.ValidFrom, b.ValidUntil, now)
	return b, now, nil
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

// Per-organization caps on what can apply at once: batches that are not
// deactivated and not past valid_until, and the codes in them. They bound
// what one organization can make the platform store and check.
const (
	MaxActivePromoBatches = 20
	MaxActivePromoCodes   = 20000
)

// errPromoBatchLimit refuses a batch over the per-organization caps (422).
func errPromoBatchLimit(batches, codes int) error {
	e := invalid("shop.promo_batch_limit", fmt.Sprintf(
		"an organization may have at most %d active batches with %d codes in total; turn an old batch off first",
		MaxActivePromoBatches, MaxActivePromoCodes))
	e.Details = map[string]any{"max_batches": MaxActivePromoBatches, "max_codes": MaxActivePromoCodes,
		"active_batches": batches, "active_codes": codes}
	return e
}

// CreatePromoBatch writes a batch and its codes in one transaction.
// createdBy is the acting person, nil for an API key.
func (s *Service) CreatePromoBatch(ctx context.Context, orgID uuid.UUID, createdBy *uuid.UUID, in PromoBatchInput) (PromoBatch, error) {
	if err := s.ready(); err != nil {
		return PromoBatch{}, err
	}
	if err := validatePromoBatch(&in, time.Now()); err != nil {
		return PromoBatch{}, err
	}
	var id uuid.UUID
	err := s.inTx(ctx, func(tx pgx.Tx, _ *gen.Queries) error {
		// One writer per organization, so the caps cannot be raced.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('arena.shop.promo_batches:' || $1::text, 0))`, orgID); err != nil {
			return err
		}
		var batches, codes int
		if err := tx.QueryRow(ctx, `
SELECT count(*)::int, COALESCE(sum(code_count), 0)::int FROM shop_promo_batches
WHERE org_id = $1 AND status = 'active' AND (valid_until IS NULL OR valid_until > now())`, orgID).Scan(&batches, &codes); err != nil {
			return err
		}
		if batches+1 > MaxActivePromoBatches || codes+in.Count > MaxActivePromoCodes {
			return errPromoBatchLimit(batches, codes)
		}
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
	b, _, err := scanPromoBatch(s.db.QueryRow(ctx, `SELECT `+promoBatchColumns+` `+promoBatchFrom+`
WHERE b.org_id = $1 AND b.id = $2 GROUP BY b.id`, orgID, id))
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
	rows, err := s.db.Query(ctx, `SELECT `+promoBatchColumns+` `+promoBatchFrom+`
WHERE b.org_id = $1 GROUP BY b.id ORDER BY b.created_at DESC, b.id DESC`, orgID)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer rows.Close()
	out := []PromoBatch{}
	now := time.Now()
	for rows.Next() {
		b, dbNow, err := scanPromoBatch(rows)
		if err != nil {
			return nil, time.Time{}, err
		}
		now = dbNow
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
// code order, for the CSV download. A used code names the first order that
// paid with it.
func (s *Service) PromoBatchCodes(ctx context.Context, orgID, id uuid.UUID) (PromoBatch, []PromoCodeLine, error) {
	b, err := s.GetPromoBatch(ctx, orgID, id)
	if err != nil {
		return PromoBatch{}, nil, err
	}
	rows, err := s.db.Query(ctx, `
SELECT c.code,
       CASE WHEN u.number IS NOT NULL THEN 'used'
            WHEN `+promoCodeReservedSQL+` THEN 'reserved'
            ELSE 'unused' END,
       u.number, u.used_at
FROM shop_promo_codes c
LEFT JOIN shop_orders o ON o.id = c.order_id
LEFT JOIN LATERAL (
    SELECT ho.number, COALESCE(ho.paid_at, h.reserved_at) AS used_at
    FROM shop_promo_code_orders h JOIN shop_orders ho ON ho.id = h.order_id
    WHERE h.code_id = c.id AND `+fmt.Sprintf(promoOrderConsumed, "ho")+`
    ORDER BY COALESCE(ho.paid_at, h.reserved_at), ho.id
    LIMIT 1) u ON true
WHERE c.org_id = $1 AND c.batch_id = $2
ORDER BY c.code`, orgID, id)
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
// and still has a code no order holds: the storefront then shows its promo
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
      AND (b.valid_from IS NULL OR b.valid_from <= now())
      AND (b.valid_until IS NULL OR b.valid_until > now())
      AND EXISTS (SELECT 1 FROM shop_promo_codes c WHERE c.batch_id = b.id AND c.order_id IS NULL))`,
		orgID).Scan(&active)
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
// applies. Validity and holds are judged on the database clock.
func checkBatchPromoTx(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, raw string, subtotal int64) (batchPromo, string, error) {
	code := NormalizePromoCode(raw)
	if code == "" {
		return batchPromo{}, "promo.not_applicable", nil
	}
	var (
		p                  batchPromo
		pct                int16
		applies            bool
		used, reservedLive bool
	)
	err := tx.QueryRow(ctx, `
SELECT c.id, b.discount_pct,
       b.status = 'active' AND (b.valid_from IS NULL OR b.valid_from <= now())
                           AND (b.valid_until IS NULL OR b.valid_until > now())
FROM shop_promo_codes c
JOIN shop_promo_batches b ON b.id = c.batch_id
WHERE c.org_id = $1 AND c.code = $2
FOR UPDATE OF c`, orgID, code).Scan(&p.CodeID, &pct, &applies)
	if errors.Is(err, pgx.ErrNoRows) {
		return batchPromo{}, "promo.not_applicable", nil
	}
	if err != nil {
		return batchPromo{}, "", err
	}
	if !applies {
		return batchPromo{}, "promo.not_active", nil
	}
	// A new statement after the lock: it sees the orders as the transaction
	// that last reserved the code committed them.
	if err := tx.QueryRow(ctx, `
SELECT `+promoCodeUsedSQL+`, `+promoCodeReservedSQL+`
FROM shop_promo_codes c LEFT JOIN shop_orders o ON o.id = c.order_id
WHERE c.id = $1`, p.CodeID).Scan(&used, &reservedLive); err != nil {
		return batchPromo{}, "", err
	}
	if used {
		return batchPromo{}, PromoCodeUsedUp, nil
	}
	if reservedLive {
		return batchPromo{}, PromoCodeInUse, nil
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

// reserveBatchPromoTx makes orderID the holder of the code (its row is locked
// by checkBatchPromoTx on the same transaction) and records the order in the
// code's history.
func reserveBatchPromoTx(ctx context.Context, tx pgx.Tx, codeID, orderID, orgID uuid.UUID) error {
	tag, err := tx.Exec(ctx, `UPDATE shop_promo_codes SET order_id = $2 WHERE id = $1`, codeID, orderID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("shop: promo code %s vanished while reserved", codeID)
	}
	_, err = tx.Exec(ctx, `INSERT INTO shop_promo_code_orders (order_id, code_id, org_id) VALUES ($1, $2, $3)`, orderID, codeID, orgID)
	return err
}

// claimBatchPromoOnPaymentTx is the payment path's check of an order that
// took a one-time code: under the code row's lock (taken after the order's
// variants, the checkout's lock order) it makes the order the holder again
// when nobody else holds or used the code, and otherwise names the other
// order, so the caller can park the payment instead of paying at a discount
// another order already got. An order without a batch code answers nil.
func claimBatchPromoOnPaymentTx(ctx context.Context, tx pgx.Tx, orderID uuid.UUID) (other *uuid.UUID, err error) {
	var codeID uuid.UUID
	var holder *uuid.UUID
	err = tx.QueryRow(ctx, `
SELECT c.id, c.order_id FROM shop_promo_code_orders h
JOIN shop_promo_codes c ON c.id = h.code_id
WHERE h.order_id = $1
FOR UPDATE OF c`, orderID).Scan(&codeID, &holder)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if holder != nil && *holder == orderID {
		return nil, nil
	}
	var usedBy, heldBy *uuid.UUID
	if err := tx.QueryRow(ctx, `
SELECT (SELECT h.order_id FROM shop_promo_code_orders h JOIN shop_orders ho ON ho.id = h.order_id
        WHERE h.code_id = $1 AND h.order_id <> $2 AND `+fmt.Sprintf(promoOrderConsumed, "ho")+`
        ORDER BY h.reserved_at, h.order_id LIMIT 1),
       (SELECT o.id FROM shop_promo_codes c JOIN shop_orders o ON o.id = c.order_id
        WHERE c.id = $1 AND o.id <> $2 AND `+fmt.Sprintf(promoHolderLive, "o")+`)`,
		codeID, orderID).Scan(&usedBy, &heldBy); err != nil {
		return nil, err
	}
	if usedBy != nil {
		return usedBy, nil
	}
	if heldBy != nil {
		return heldBy, nil
	}
	if _, err := tx.Exec(ctx, `UPDATE shop_promo_codes SET order_id = $2 WHERE id = $1`, codeID, orderID); err != nil {
		return nil, err
	}
	return nil, nil
}
