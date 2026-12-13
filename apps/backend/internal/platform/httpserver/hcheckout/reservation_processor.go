// reservation_processor.go implements the background TTL worker for reservations
// (feature #131).
//
// The ReservationProcessor is intended to be called from the arena-worker binary on
// a regular schedule (e.g. every 30–60 seconds). It polls reservations whose TTL has
// elapsed using FOR UPDATE SKIP LOCKED (PostgreSQL job-queue pattern) and processes
// them atomically: releases the held inventory and marks the reservation as expired.
//
// Concurrency model:
//
//	GetExpiredReservations uses FOR UPDATE SKIP LOCKED so that multiple worker
//	instances never double-process the same reservation row.  The lock is
//	acquired in a short transaction (poll + commit) and released before the
//	per-item processing begins, so the row is available to the next poll cycle
//	as soon as the state is updated to 'expired'.
//
// Inventory release:
//
//	For each expired reservation, ReleaseCapacity is called to decrement
//	capacity_held on the inventory_ledger row by the reservation quantity.
//	A failure here is logged but does not abort the batch — the reservation is
//	still transitioned to 'expired'.
package hcheckout

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/holdpolicy"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// ReservationProcessor handles background TTL expiration of reservations.
type ReservationProcessor struct {
	pool            TxStarter
	queries         *gen.Queries
	checkoutQueries *gen.Queries // optional; when non-nil, cascades expiry to checkout_sessions
	logger          *slog.Logger
	// paymentGrace is added to an open attempt's page_expires_at to form the
	// hard limit before which the sweep leaves the hold to hold.close_payment
	// (spec 67 section 5.2).
	paymentGrace time.Duration
	// pageClosingProviders are the payment modules hold.close_payment closes
	// the page of. A hold of the click with an open attempt of one of them
	// and no recorded page_expires_at is left to that job up to expires_at +
	// the longest page of its policy + paymentGrace. Empty: no such skip.
	pageClosingProviders []string
	// now is the clock of the re-check under the row lock; time.Now in
	// production.
	now func() time.Time
}

// defaultReservationPaymentGrace is WIDGET_PAYMENT_GRACE_SECONDS' default.
const defaultReservationPaymentGrace = 120 * time.Second

// WithPaymentGrace sets the payment grace of the hard limit
// (page_expires_at + grace) for holds with an open provider page.
func (p *ReservationProcessor) WithPaymentGrace(grace time.Duration) *ReservationProcessor {
	if grace > 0 {
		p.paymentGrace = grace
	}
	return p
}

// WithPageClosingProviders sets the payment modules whose page
// hold.close_payment closes (spec 67 section 5.2): an open attempt of one of
// them on a hold of the click keeps the hold away from this sweep even when
// its page_expires_at was never recorded, up to a hard limit.
func (p *ReservationProcessor) WithPageClosingProviders(providers []string) *ReservationProcessor {
	p.pageClosingProviders = append([]string(nil), providers...)
	return p
}

// NewReservationProcessor constructs a ReservationProcessor.
// pool must be a *pgxpool.Pool (or any TxStarter implementation) for transaction support.
// queries must be constructed from the same pool for read-only queries outside a tx.
func NewReservationProcessor(pool TxStarter, queries *gen.Queries, logger *slog.Logger) *ReservationProcessor {
	if logger == nil {
		logger = slog.Default()
	}
	return &ReservationProcessor{
		pool:         pool,
		queries:      queries,
		logger:       logger,
		paymentGrace: defaultReservationPaymentGrace,
		now:          time.Now,
	}
}

// WithCheckoutQueries sets an optional *gen.Queries instance for cascading
// checkout session expiry when a reservation expires (feature #132).
// When set, expireReservation expires every open checkout session linked to
// the reservation inside its own transaction (task 20); q itself is only the
// on/off switch, the statements run on that transaction.
func (p *ReservationProcessor) WithCheckoutQueries(q *gen.Queries) *ReservationProcessor {
	p.checkoutQueries = q
	return p
}

// ProcessExpiredReservations polls up to limit expired reservations, releases their
// inventory, and marks each one as expired. Returns the number of reservations
// processed and any fatal error that prevented the poll itself (individual processing
// errors are logged but do not abort the batch).
//
// The FOR UPDATE SKIP LOCKED lock is held only during the poll transaction; it is
// released before each per-item processing transaction begins so other workers can
// pick up new items immediately.
func (p *ReservationProcessor) ProcessExpiredReservations(ctx context.Context, limit int32) (int, error) {
	// Step 1: Poll expired reservations inside a transaction to acquire
	// FOR UPDATE SKIP LOCKED row locks.
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return 0, fmt.Errorf("reservation_processor: begin poll tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	q := gen.New(tx)
	// GetExpiredReservationsHoldAware: a hold with an open provider page is
	// left to hold.close_payment until page_expires_at + paymentGrace (spec
	// 67 section 5.2); every other row is polled as GetExpiredReservations did.
	expired, err := q.GetExpiredReservationsHoldAware(ctx, limit, p.paymentGrace,
		p.pageClosingProviders, holdpolicy.MinProviderPageLifetime)
	if err != nil {
		return 0, fmt.Errorf("reservation_processor: poll expired reservations: %w", err)
	}

	if len(expired) == 0 {
		// Nothing to do — commit immediately to release the FOR UPDATE locks.
		_ = tx.Commit(ctx)
		return 0, nil
	}

	// Commit the poll transaction. This releases the FOR UPDATE locks so other
	// workers can see the rows on their next poll. We process each item in its
	// own transaction below.
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("reservation_processor: commit poll tx: %w", err)
	}

	// Step 2: Process each reservation in its own transaction.
	processed := 0
	for _, r := range expired {
		if err := p.expireReservation(ctx, r); err != nil {
			p.logger.Error("reservation_processor: expire failed",
				slog.String("reservation_id", r.ID.String()),
				slog.String("session_id", r.SessionID.String()),
				slog.String("error", err.Error()),
			)
			// Non-fatal: continue to the next reservation.
			continue
		}
		processed++
	}

	return processed, nil
}

// expireReservation processes a single expired reservation within its own transaction:
//  1. Re-acquires the row to verify it is still in a cancellable state (feature #365).
//  2. Releases held seats on session_seats.
//  3. Attempts a guarded state transition to 'expired' (feature #365).
//  4. Releases held capacity only when the guarded transition wins.
//
// The guarded transition (UpdateReservationStateGuarded) prevents the double-
// release race that arises because the FOR UPDATE SKIP LOCKED lock from the poll
// transaction is released before each per-item transaction begins: a concurrent
// cancel (HandleCancelReservation or ReleaseHold) can win the row between the
// poll commit and this per-item tx. If the guarded UPDATE returns pgx.ErrNoRows,
// the reservation was already transitioned by the concurrent cancel and we skip
// capacity release entirely.
func (p *ReservationProcessor) expireReservation(ctx context.Context, r gen.ReservationRow) error {
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin expire tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	q := gen.New(tx)

	// Re-acquire the row inside this per-item transaction to check whether the
	// state is still eligible for expiry. The SKIP LOCKED lock from the poll
	// transaction was released when that transaction committed; a concurrent
	// HandleCancelReservation or ReleaseHold may have already transitioned the
	// reservation to 'cancelled' in the meantime. (feature #365)
	//
	// The row is LOCKED, not only read (GetReservationByID used to be enough
	// for the state check): every other hold mutation takes the reservation
	// row before the sessions row that releaseReservationSeatsTx bumps, and
	// this sweep taking them the other way round could deadlock against a
	// conversion of the same seated hold.
	current, err := q.LockReservationForUpdate(ctx, r.ID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// Reservation deleted mid-flight — treat as already processed.
			_ = tx.Commit(ctx)
			return nil
		}
		return fmt.Errorf("expire: re-fetch reservation: %w", err)
	}
	if current.State != "draft" && current.State != "active" {
		// Already cancelled, converted, or expired by a concurrent transition.
		// Nothing to release — exit cleanly without touching capacity.
		p.logger.Info("reservation_processor: reservation already transitioned, skipping",
			slog.String("reservation_id", r.ID.String()),
			slog.String("session_id", r.SessionID.String()),
			slog.String("state", current.State),
		)
		_ = tx.Commit(ctx)
		return nil
	}
	// Re-check the deadline under the row lock (spec 67 section 5.2): a
	// conversion into an order or an extension between the poll and this
	// lock has already moved expires_at forward.
	if !current.ExpiresAt.Before(p.now()) {
		p.logger.Info("reservation_processor: reservation deadline moved, skipping",
			slog.String("reservation_id", r.ID.String()),
			slog.Time("expires_at", current.ExpiresAt),
		)
		_ = tx.Commit(ctx)
		return nil
	}

	// Expire the hold's checkouts in THIS transaction, before any place is
	// released (task 20): a checkout left pricing_confirmed on freed places
	// could later be completed by a payment. Lock order as in holdclose:
	// reservations, checkout_sessions, then sessions/seats/ledger. A failure
	// rolls everything back and the next pass retries. checkoutQueries only
	// switches the cascade on; the statements run on this transaction.
	if p.checkoutQueries != nil {
		checkouts, err := q.LockCheckoutSessionsOfReservation(ctx, r.ID)
		if err != nil {
			return fmt.Errorf("expire: lock checkout sessions: %w", err)
		}
		// A completed checkout, or one parked for an operator with a payment
		// in flight, owns these places: they are left to the conversion
		// (the same idea as holdclose's paymentOwnsHold).
		owner, err := checkoutOwnsHold(ctx, tx, r.ID, checkouts)
		if err != nil {
			return err
		}
		shopPayment, err := shop.LinkedHoldPaymentOwnsStock(ctx, q, r.ID)
		if err != nil {
			return fmt.Errorf("expire: linked checkout payment lookup: %w", err)
		}
		if shopPayment {
			return tx.Commit(ctx)
		}
		if owner != "" {
			p.logger.Info("reservation_processor: a checkout owns the hold, left to the conversion",
				slog.String("reservation_id", r.ID.String()),
				slog.String("session_id", r.SessionID.String()),
				slog.String("checkout_state", owner),
			)
			_ = tx.Commit(ctx)
			return nil
		}
		for _, c := range checkouts {
			if c.State == "completed" || c.State == "abandoned" || c.State == "expired" {
				continue
			}
			if _, err := q.ExpireCheckoutSession(ctx, c.ID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("expire: checkout session %s: %w", c.ID, err)
			}
		}
	}

	// Release held seats (seated / hybrid reservations) atomically with the
	// state transition. GA-only reservations have no reservation_seats rows,
	// so this is a cheap no-op for them. A seat-release failure is non-fatal
	// so the TTL worker still attempts the guarded state transition below
	// (feature #309 §5.2 contract).
	releasedSeats, relErr := releaseReservationSeatsTx(ctx, q, r.SessionID, r.ID)
	if relErr != nil {
		p.logger.Warn("reservation_processor: release seats failed (non-fatal)",
			slog.String("reservation_id", r.ID.String()),
			slog.String("session_id", r.SessionID.String()),
			slog.Int("released", releasedSeats),
			slog.String("error", relErr.Error()),
		)
	} else if releasedSeats > 0 {
		p.logger.Info("reservation_processor: seats released",
			slog.String("reservation_id", r.ID.String()),
			slog.String("session_id", r.SessionID.String()),
			slog.Int("released", releasedSeats),
		)
	}

	// Guarded state transition: only wins when state still matches current.State.
	// If a concurrent cancel committed between our re-read and this UPDATE,
	// pgx.ErrNoRows is returned and we must NOT release capacity. (feature #365)
	if _, err := q.UpdateReservationStateGuarded(ctx, r.ID, current.State, "expired"); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// Lost the race — a concurrent cancel or convert already transitioned
			// this reservation. Skip capacity release to avoid double-release.
			p.logger.Info("reservation_processor: guarded transition lost race, skipping capacity release",
				slog.String("reservation_id", r.ID.String()),
				slog.String("session_id", r.SessionID.String()),
				slog.String("expected_state", current.State),
			)
			_ = tx.Commit(ctx)
			return nil
		}
		return fmt.Errorf("update reservation state to expired: %w", err)
	}

	// Release held capacity — only reached when the guarded transition won.
	// Non-fatal if it fails (inventory may already be inconsistent, but the
	// reservation is already marked expired above). Mirrors ReleaseHold's
	// capacity-release branching via the shared releaseHoldCapacityTx helper
	// (hold_api.go): session-level for released seats/GA units, per-tier for
	// legacy GA lines, or the reservation's own tier_id+quantity fallback.
	if err := releaseHoldCapacityTx(ctx, q, r.SessionID, r.ID, r.TierID, r.Quantity, releasedSeats); err != nil {
		p.logger.Warn("reservation_processor: release capacity failed (non-fatal)",
			slog.String("reservation_id", r.ID.String()),
			slog.String("session_id", r.SessionID.String()),
			slog.String("error", err.Error()),
		)
	}

	if err := shop.CloseLinkedShopOrdersOfHoldTx(ctx, q, r.ID, shop.StatusExpired); err != nil {
		return fmt.Errorf("expire: release linked products: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit expire tx: %w", err)
	}

	p.logger.Info("reservation_processor: reservation expired",
		slog.String("reservation_id", r.ID.String()),
		slog.String("session_id", r.SessionID.String()),
		slog.Int("quantity", int(r.Quantity)),
	)

	return nil
}

// checkoutOwnsHold names the state of a locked checkout of the reservation
// that owns its places: "completed", or "manual_review" when one of its
// payment attempts is still in flight or succeeded. Empty when none does.
// GetExpiredReservationsHoldAware filters the same rows out before its
// LIMIT; this is the re-check under the row locks. Keep the two in step.
func checkoutOwnsHold(ctx context.Context, tx pgx.Tx, reservationID uuid.UUID, checkouts []gen.LockedCheckoutOfHold) (string, error) {
	review := false
	for _, c := range checkouts {
		switch c.State {
		case "completed":
			return c.State, nil
		case "manual_review":
			review = true
		}
	}
	if !review {
		return "", nil
	}
	var inFlight bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
		    SELECT 1
		    FROM   checkout_sessions cs
		    JOIN   payment_intents pi ON pi.checkout_session_id = cs.id
		    WHERE  cs.reservation_id = $1
		      AND  cs.state = 'manual_review'
		      AND  pi.state IN ('created', 'requires_action', 'processing',
		                        'authorized', 'succeeded', 'manual_review')
		)`, reservationID).Scan(&inFlight); err != nil {
		return "", fmt.Errorf("expire: payment in flight lookup: %w", err)
	}
	if inFlight {
		return "manual_review", nil
	}
	return "", nil
}
