// create.go — one "refund these tickets" operation (spec 36 §7 steps 1–2):
// check everything, then write the batch and one refund row per ticket in a
// single transaction under the payment's advisory lock. Nothing reaches the
// provider here; with Approved the rows are born provider_pending and
// CreateBatch drives them right after the commit.
package refunds

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
)

// Item is one ticket of a batch. A nil Amount refunds what is left of the
// ticket (order_items.total minus its live refunds). For an order without
// tickets the one item names the order (unissued.go).
type Item struct {
	TicketID uuid.UUID
	Amount   *int64
}

// BatchInput is one refund operation.
type BatchInput struct {
	OrgID   uuid.UUID
	OrderID uuid.UUID
	Items   []Item
	// Reason is required (it reaches the provider and the audit trail).
	Reason string
	// CancelTickets: cancel each ticket once the provider accepts its
	// refund (spec default true). False is a money-only partial refund.
	CancelTickets bool
	// NotifyBuyer is stored for the buyer letter (PAY-07).
	NotifyBuyer bool
	// IdempotencyKey is the Idempotency-Key of the create call, unique per
	// organization: a replay answers the first batch and writes nothing.
	IdempotencyKey string
	Actor          Actor
	// Via is the client channel (X-Client-Channel), for the audit trail.
	Via string
	// Approved: the caller holds refund.approve, so the rows skip
	// 'requested' and are driven at once (spec §7 step 2).
	Approved bool
	// Origin is refunds.origin of the rows written: empty means OriginArena.
	// OriginReferralCashback marks a "refer a friend" cashback (spec 52): a
	// money-only partial refund of the referrer's own payment. With
	// CancelTickets false it is NOT held back by a scan of the ticket (owner
	// decision R-RF3: the ticket may have been bought at the door), see
	// scanBlocksBatch.
	Origin string
	// Prepare, when set, runs inside the writing transaction, under the
	// payment's lock, once the request is known to be a fresh batch (never
	// on an idempotent replay), and returns the items to plan. It may read
	// anything the lock protects (sums of refunds of the payment) to decide
	// the amounts; an error rolls everything back and is returned as it is.
	// The referral cashback uses it to apply its cap race-free.
	Prepare func(ctx context.Context, tx pgx.Tx, pay Payment) ([]Item, error)

	// paymentID, when set, is the payment the refund must go through (a
	// retry goes through the payment of the refund it replaces, not the
	// order's newest one).
	paymentID *uuid.UUID
	// beforePlan runs inside the writing transaction, under the payment lock,
	// before a fresh batch is planned; an error rolls everything back.
	beforePlan func(ctx context.Context, tx pgx.Tx) error
	// retryOf is the refund a retry replaces: a superadmin's scan exception
	// that refund spent moved no money (only a refund that provably moved no
	// money is retried), so the replacement inherits it.
	retryOf *uuid.UUID
	// afterInsert runs inside the same transaction once a fresh batch is
	// written; an error rolls everything back.
	afterInsert func(ctx context.Context, tx pgx.Tx, created BatchResult) error
}

// BatchResult is the outcome of CreateBatch.
type BatchResult struct {
	BatchID  uuid.UUID
	OrderID  uuid.UUID
	Replayed bool
	Refunds  []Refund
}

// order is the slice of orders CreateBatch needs.
type order struct {
	ID                uuid.UUID
	OrgID             uuid.UUID
	CheckoutSessionID uuid.UUID
	Source            string
	Currency          string
}

const maxBatchItems = 200

// Values of refunds.origin written by the engine.
const (
	OriginArena            = "arena"
	OriginReferralCashback = "referral_cashback"
)

// scanBlocksBatch reports whether a scan of a ticket stops the batch. Only a
// referral cashback that leaves the ticket valid is exempt (spec 52, R-RF3).
func scanBlocksBatch(in BatchInput) bool {
	return in.Origin != OriginReferralCashback || in.CancelTickets
}

func batchOrigin(in BatchInput) string {
	if in.Origin == "" {
		return OriginArena
	}
	return in.Origin
}

func validateBatch(in BatchInput) *Error {
	bad := func(msg string) *Error { return refusal(http.StatusBadRequest, CodeInvalidRequest, msg, nil) }
	key := strings.TrimSpace(in.IdempotencyKey)
	switch {
	case in.Origin != "" && in.Origin != OriginArena && in.Origin != OriginReferralCashback:
		return bad("unknown refund origin")
	case key == "" || len(key) > 255:
		return bad("an Idempotency-Key of 1 to 255 characters is required")
	case strings.TrimSpace(in.Reason) == "":
		return bad("reason is required")
	case len(in.Items) == 0:
		return bad("at least one ticket is required")
	case len(in.Items) > maxBatchItems:
		return bad(fmt.Sprintf("at most %d tickets per refund", maxBatchItems))
	}
	seen := make(map[uuid.UUID]bool, len(in.Items))
	for _, it := range in.Items {
		if it.TicketID == uuid.Nil || seen[it.TicketID] {
			return bad("every ticket must be named once")
		}
		seen[it.TicketID] = true
		if it.Amount != nil && *it.Amount <= 0 {
			return bad("an amount must be a positive number of minor units")
		}
	}
	return nil
}

// CreateBatch records a refund operation and, when Approved, drives it.
// A returned *Error means nothing was written.
func (e *Engine) CreateBatch(ctx context.Context, in BatchInput) (BatchResult, error) {
	if verr := validateBatch(in); verr != nil {
		return BatchResult{}, verr
	}
	in.IdempotencyKey = strings.TrimSpace(in.IdempotencyKey)
	in.Reason = strings.TrimSpace(in.Reason)

	// Read the order and its payment first: the advisory lock below must be
	// the first statement of the writing transaction, and it is keyed on the
	// payment.
	var (
		ord order
		pay Payment
	)
	if err := e.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		ord, pay, err = loadOrderPayment(ctx, tx, in.OrgID, in.OrderID)
		if err == nil && in.paymentID != nil && *in.paymentID != pay.ID {
			pay, err = scanPayment(tx.QueryRow(ctx, `SELECT `+paymentColumns+` FROM payment_intents
				WHERE id = $1 AND org_id = $2 AND checkout_session_id = $3 AND state = 'succeeded'`,
				*in.paymentID, in.OrgID, ord.CheckoutSessionID))
			if errors.Is(err, pgx.ErrNoRows) {
				err = refusal(http.StatusConflict, CodeNothingToRefund, "the refund's payment is no longer refundable", nil)
			}
		}
		return err
	}); err != nil {
		return BatchResult{}, err
	}
	// One spelling of the provider everywhere below: the descriptor lookup,
	// the stored refunds.provider and the module the engine builds.
	pay.Provider = payments.NormalizeProviderName(pay.Provider)
	route := e.RouteFor(pay.Provider, ord.Source)
	if ref := RouteRefusal(route, pay.Provider); ref != nil {
		return BatchResult{}, ref
	}
	desc, _ := e.modules.Descriptor(pay.Provider)

	var res BatchResult
	err := e.inTx(ctx, func(tx pgx.Tx) error {
		if err := LockPayment(ctx, tx, pay.ID); err != nil {
			return err
		}
		replay, found, err := findBatch(ctx, tx, in.OrgID, in.IdempotencyKey)
		if err != nil {
			return err
		}
		if found {
			if rerr := replayMatches(replay, in); rerr != nil {
				return rerr
			}
			res = replay.BatchResult
			return nil
		}
		if in.beforePlan != nil {
			if err := in.beforePlan(ctx, tx); err != nil {
				return err
			}
		}
		if in.Prepare != nil {
			items, err := in.Prepare(ctx, tx, pay)
			if err != nil {
				return err
			}
			in.Items = items
			if verr := validateBatch(in); verr != nil {
				return verr
			}
		}
		plan, perr := planBatch(ctx, tx, in, ord, pay, desc.Capabilities.PartialRefund)
		if perr != nil {
			return perr
		}
		created, err := insertBatch(ctx, tx, in, pay, plan)
		if err != nil {
			return err
		}
		res = created
		if in.afterInsert != nil {
			if err := in.afterInsert(ctx, tx, created); err != nil {
				return err
			}
		}
		ids := make([]string, 0, len(created.Refunds))
		tickets := make([]string, 0, len(created.Refunds))
		var total int64
		for _, r := range created.Refunds {
			ids = append(ids, r.ID.String())
			if r.TicketID != nil {
				tickets = append(tickets, r.TicketID.String())
			}
			total += r.Amount
		}
		return e.writeAudit(ctx, tx, audit.Event{
			ActorType: in.Actor.Type, ActorID: in.Actor.ID,
			Action: "v1.refund.batch_create", ResourceType: "refund_batch", ResourceID: created.BatchID.String(),
			Metadata: map[string]any{
				"order_id": in.OrderID.String(), "payment_intent_id": pay.ID.String(), "provider": pay.Provider,
				"refund_ids": ids, "ticket_ids": tickets, "amount": total, "currency": pay.Currency,
				"cancel_tickets": in.CancelTickets, "notify_buyer": in.NotifyBuyer, "approved": in.Approved,
				"via": in.Via,
			},
		})
	})
	if errors.Is(err, errBatchKeyRace) {
		// A concurrent call with the same key (for another order, so under
		// another payment's lock) committed first: answer as its replay.
		err = e.inTx(ctx, func(tx pgx.Tx) error {
			replay, found, ferr := findBatch(ctx, tx, in.OrgID, in.IdempotencyKey)
			if ferr != nil {
				return ferr
			}
			if !found {
				return errBatchKeyRace
			}
			if rerr := replayMatches(replay, in); rerr != nil {
				return rerr
			}
			res = replay.BatchResult
			return nil
		})
	}
	if err != nil {
		var refErr *Error
		if errors.As(err, &refErr) {
			if refErr.Code == CodeTicketScanned {
				if id, perr := uuid.Parse(fmt.Sprint(refErr.Details["ticket_id"])); perr == nil {
					refErr = ScannedRefusalWithNotice(id, e.RecordScannedBlock(ctx, in.OrgID, id, in.Actor, in.Via))
				}
			}
			return BatchResult{}, refErr
		}
		return BatchResult{}, err
	}
	if res.Replayed || !in.Approved {
		return res, nil
	}
	for i, r := range res.Refunds {
		if !e.timeForCall(ctx) {
			// Too little of the caller's budget is left for a whole provider
			// call: a call cut short would be an unknown outcome and a manual
			// check. The rest stay provider_pending, never attempted, and
			// refund.sweep sends them within minutes.
			e.logger.Info("refunds: drive left to the sweep, the work budget is spent", "refund_id", r.ID.String())
			continue
		}
		driven, derr := e.Drive(ctx, r.ID)
		if derr != nil {
			// The row is committed provider_pending; refund.sweep picks it
			// up. The caller still gets the batch.
			e.logger.Error("refunds: drive after create failed", "refund_id", r.ID.String(), "error", derr.Error())
			continue
		}
		res.Refunds[i] = driven
	}
	return res, nil
}

func loadOrderPayment(ctx context.Context, tx pgx.Tx, orgID, orderID uuid.UUID) (order, Payment, error) {
	var o order
	err := tx.QueryRow(ctx,
		`SELECT id, org_id, checkout_session_id, source, currency FROM orders WHERE id = $1 AND org_id = $2`,
		orderID, orgID).Scan(&o.ID, &o.OrgID, &o.CheckoutSessionID, &o.Source, &o.Currency)
	if errors.Is(err, pgx.ErrNoRows) {
		return o, Payment{}, refusal(http.StatusNotFound, CodeOrderNotFound, "order not found", nil)
	}
	if err != nil {
		return o, Payment{}, err
	}
	pay, err := scanPayment(tx.QueryRow(ctx, `SELECT `+paymentColumns+` FROM payment_intents
		WHERE checkout_session_id = $1 AND org_id = $2 AND state = 'succeeded'
		ORDER BY `+paidByAnotherSQL("payment_intents")+`, succeeded_at DESC NULLS LAST, created_at DESC LIMIT 1`, o.CheckoutSessionID, orgID))
	if errors.Is(err, pgx.ErrNoRows) {
		if o.Source == orderSourceGateway {
			return o, Payment{}, RouteRefusal(RouteSellerSite, providerManual)
		}
		return o, Payment{}, refusal(http.StatusConflict, CodeNothingToRefund,
			"the order has no payment arena took", nil)
	}
	return o, pay, err
}

// errBatchKeyRace: the batch insert lost a race on the (org, key) unique
// constraint to a concurrent call; CreateBatch answers that call's batch.
var errBatchKeyRace = errors.New("refunds: idempotency key taken by a concurrent call")

// storedBatch is a batch found by its Idempotency-Key, with the request
// fields a replay must repeat.
type storedBatch struct {
	BatchResult
	Reason        string
	CancelTickets bool
	NotifyBuyer   bool
}

// replayMatches refuses a replay whose request differs from the first one:
// same key, different order, tickets, amounts, reason or flags is a client
// bug, never "the same operation" (PAY-03 review).
func replayMatches(b storedBatch, in BatchInput) *Error {
	reused := func(what string) *Error {
		return refusal(http.StatusConflict, CodeIdempotencyKeyReused,
			"this Idempotency-Key was already used for a different refund request", map[string]any{"differs": what})
	}
	if b.OrderID != in.OrderID {
		return reused("order")
	}
	if b.Reason != in.Reason {
		return reused("reason")
	}
	if b.CancelTickets != in.CancelTickets || b.NotifyBuyer != in.NotifyBuyer {
		return reused("flags")
	}
	byTicket := make(map[uuid.UUID]int64, len(b.Refunds))
	for _, r := range b.Refunds {
		if unit := r.refundUnit(); unit != nil {
			byTicket[*unit] = r.Amount
		}
	}
	if len(byTicket) != len(in.Items) {
		return reused("tickets")
	}
	for _, it := range in.Items {
		amount, ok := byTicket[it.TicketID]
		if !ok {
			return reused("tickets")
		}
		if it.Amount != nil && *it.Amount != amount {
			return reused("amounts")
		}
	}
	return nil
}

func findBatch(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, key string) (storedBatch, bool, error) {
	var res storedBatch
	err := tx.QueryRow(ctx, `SELECT id, order_id, reason, cancel_tickets, notify_buyer
		FROM refund_batches WHERE org_id = $1 AND idempotency_key = $2`,
		orgID, key).Scan(&res.BatchID, &res.OrderID, &res.Reason, &res.CancelTickets, &res.NotifyBuyer)
	if errors.Is(err, pgx.ErrNoRows) {
		return res, false, nil
	}
	if err != nil {
		return res, false, err
	}
	rows, err := tx.Query(ctx, `SELECT `+refundColumns+` FROM refunds WHERE batch_id = $1 ORDER BY created_at, id`, res.BatchID)
	if err != nil {
		return res, false, err
	}
	res.Refunds, err = scanRefunds(rows)
	res.Replayed = true
	return res, true, err
}

// plannedRefund is one row insertBatch writes. TicketID is uuid.Nil for the
// whole of an order without tickets (unissued.go).
type plannedRefund struct {
	TicketID uuid.UUID
	Amount   int64
}

// planBatch runs every check of spec §7 step 1 under the lock and returns
// the rows to write.
func planBatch(ctx context.Context, tx pgx.Tx, in BatchInput, ord order, pay Payment, partialOK bool) ([]plannedRefund, error) {
	whole := wholeOrder(in)
	ids := make([]uuid.UUID, len(in.Items))
	for i, it := range in.Items {
		ids[i] = it.TicketID
	}
	type ticketInfo struct {
		status     string
		paid       *int64
		refunded   int64
		liveCancel bool
		onHold     bool
		scanned    bool
	}
	info := make(map[uuid.UUID]*ticketInfo, len(ids))
	// The order row first (insertBatch references it): a ticket reissue holds
	// the order and then closes its tickets.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM orders WHERE id = $1 FOR KEY SHARE`, ord.ID); err != nil {
		return nil, err
	}
	// Before the scan state is read: a scan being written now is waited for.
	if err := lockTicketsTx(ctx, tx, ids); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `
		SELECT t.id, t.status, oi.total,
		       COALESCE((SELECT SUM(r.amount) FROM refunds r
		                  WHERE r.ticket_id = t.id AND r.state NOT IN ('failed', 'rejected')
		                  AND `+countsAgainstBudgetSQL+`), 0)::bigint,
		       EXISTS (SELECT 1 FROM refunds r
		                WHERE r.ticket_id = t.id AND r.cancel_ticket AND r.state NOT IN ('failed', 'rejected')),
		       t.review_hold, $5::boolean AND `+ticketBlockedSQL+`
		         AND NOT EXISTS (SELECT 1 FROM refund_scan_exceptions sx
		                         WHERE sx.ticket_id = t.id AND $4::uuid IS NOT NULL AND sx.used_by_refund = $4::uuid)
		FROM   tickets t
		LEFT JOIN order_items oi ON oi.ticket_id = t.id AND oi.order_id = $2
		WHERE  t.id = ANY($1) AND t.checkout_session_id = $3`, ids, ord.ID, ord.CheckoutSessionID, in.retryOf, scanBlocksBatch(in))
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id uuid.UUID
		ti := &ticketInfo{}
		if err := rows.Scan(&id, &ti.status, &ti.paid, &ti.refunded, &ti.liveCancel, &ti.onHold, &ti.scanned); err != nil {
			rows.Close()
			return nil, err
		}
		info[id] = ti
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	notRefundable := func(id uuid.UUID, why string) *Error {
		return refusal(http.StatusConflict, CodeTicketNotRefundable, "the ticket cannot be refunded: "+why,
			map[string]any{"ticket_id": id.String(), "reason": why})
	}
	plan := make([]plannedRefund, 0, len(in.Items))
	var batchTotal int64
	for _, it := range in.Items {
		if whole {
			break
		}
		ti, ok := info[it.TicketID]
		switch {
		case !ok:
			return nil, notRefundable(it.TicketID, "not_in_order")
		case ti.status != "active":
			return nil, notRefundable(it.TicketID, "not_active")
		case ti.paid == nil:
			return nil, notRefundable(it.TicketID, "no_price")
		case ti.scanned:
			return nil, scannedRefusal(it.TicketID)
		case ti.onHold:
			// A refund made outside arena left this order's tickets under
			// review: how much of that money belongs to this ticket is a
			// person's call, so no refund is sent for it until they decide.
			return nil, notRefundable(it.TicketID, "review_hold")
		case ti.liveCancel:
			return nil, refusal(http.StatusConflict, CodeInProgress, "a refund of this ticket is already in progress",
				map[string]any{"ticket_id": it.TicketID.String()})
		}
		remaining := *ti.paid - ti.refunded
		if remaining <= 0 {
			return nil, refusal(http.StatusConflict, CodeNothingToRefund, "nothing is left to refund on this ticket",
				map[string]any{"ticket_id": it.TicketID.String()})
		}
		amount := remaining
		if it.Amount != nil {
			amount = *it.Amount
		}
		if amount > remaining {
			return nil, refusal(http.StatusConflict, CodeAmountExceeds, "the amount exceeds what is left to refund on this ticket",
				map[string]any{"ticket_id": it.TicketID.String(), "requested": amount, "remaining": remaining})
		}
		plan = append(plan, plannedRefund{TicketID: it.TicketID, Amount: amount})
		batchTotal += amount
	}

	var paymentTaken, shopTaken int64
	if err := tx.QueryRow(ctx, `SELECT (COALESCE(SUM(amount), 0) + `+externalOnPaymentSQL("$1")+`)::bigint,
		COALESCE(SUM(amount) FILTER (WHERE shop_order_id IS NOT NULL), 0)::bigint FROM refunds
		WHERE payment_intent_id = $1 AND state NOT IN ('failed', 'rejected')
		  AND `+countsAgainstBudgetSQL, pay.ID).Scan(&paymentTaken, &shopTaken); err != nil {
		return nil, err
	}
	// A dispute at the buyer's bank (disputed.go): an open one refuses every
	// refund, a lost one already returned its amount out of the whole charge.
	hold, err := DisputeHoldOf(ctx, tx, pay.ID)
	if err != nil {
		return nil, err
	}
	// Match Options: product refunds spend the charge but leave the ticket
	// allocation available. The charge still caps the sum of all refunds.
	ticketTaken := paymentTaken - shopTaken
	remaining := max(0, min(pay.TicketAmount()-ticketTaken, pay.Amount-paymentTaken))
	if whole {
		// The amount comes before the dispute check, which needs it.
		if plan, err = planWholeOrder(ctx, tx, in, remaining); err != nil {
			return nil, err
		}
		batchTotal = plan[0].Amount
	}
	if ref := DisputeRefusal(hold, paymentTaken, batchTotal, pay.Amount); ref != nil {
		return nil, ref
	}
	if batchTotal > remaining {
		return nil, refusal(http.StatusConflict, CodeAmountExceeds, "the refunds would exceed the payment",
			map[string]any{"requested": batchTotal, "remaining": remaining})
	}
	// A whole-only provider can take a full ticket batch when the charge
	// paid only for tickets and there have been no earlier refunds.
	if !partialOK && (pay.ShopAmount != 0 || paymentTaken != 0 || batchTotal != pay.TicketAmount()) {
		return nil, refusal(http.StatusUnprocessableEntity, CodePartialNotSupported,
			"this payment provider can only refund the whole payment at once", nil)
	}
	return plan, nil
}

func insertBatch(ctx context.Context, tx pgx.Tx, in BatchInput, pay Payment, plan []plannedRefund) (BatchResult, error) {
	res := BatchResult{OrderID: in.OrderID}
	if err := tx.QueryRow(ctx, `
		INSERT INTO refund_batches (org_id, order_id, payment_intent_id, idempotency_key, reason,
		                            notify_buyer, cancel_tickets, created_by, via)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) RETURNING id`,
		in.OrgID, in.OrderID, pay.ID, in.IdempotencyKey, in.Reason, in.NotifyBuyer, in.CancelTickets,
		strPtr(in.Actor.ID), strPtr(in.Via)).Scan(&res.BatchID); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "refund_batches_org_idempotency_key_uq" {
			return res, errBatchKeyRace
		}
		return res, err
	}
	state := StateRequested
	if in.Approved {
		state = StateProviderPending
	}
	requestedBy := strPtr(in.Actor.ID)
	origin := batchOrigin(in)
	for _, p := range plan {
		var ticketID *uuid.UUID
		if p.TicketID != uuid.Nil {
			ticketID = &p.TicketID
		}
		r, err := scanRefund(tx.QueryRow(ctx, `
			INSERT INTO refunds (payment_intent_id, org_id, order_id, ticket_id, batch_id, amount, currency, reason,
			                     requested_by, state, approved_at, settlement, provider, origin, cancel_ticket)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10,
			        CASE WHEN $10 = 'provider_pending' THEN now() END, 'provider', $11, $13, $12)
			RETURNING `+refundColumns,
			pay.ID, in.OrgID, in.OrderID, ticketID, res.BatchID, p.Amount, pay.Currency, in.Reason,
			requestedBy, state, pay.Provider, in.CancelTickets && ticketID != nil, origin))
		if err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				return res, refusal(http.StatusConflict, CodeInProgress, "a refund of this ticket is already in progress",
					map[string]any{"ticket_id": p.TicketID.String()})
			}
			return res, err
		}
		if !scanBlocksBatch(in) || ticketID == nil {
			// Without a ticket there is no scan. A referral cashback ignores scans: it neither spends nor needs
			// a superadmin's exception.
			res.Refunds = append(res.Refunds, r)
			continue
		}
		// A scanned ticket got here on a superadmin's exception: this refund
		// spends it, or takes over the one the refund it retries spent.
		if _, err := tx.Exec(ctx, spendScanExceptionSQL, r.ID, p.TicketID); err != nil {
			return res, err
		}
		if in.retryOf != nil {
			if _, err := tx.Exec(ctx, `UPDATE refund_scan_exceptions SET used_by_refund = $1
				WHERE ticket_id = $2 AND used_by_refund = $3`, r.ID, p.TicketID, *in.retryOf); err != nil {
				return res, err
			}
		}
		// A scanned ticket must now own its exception. When a concurrent
		// writer (a manual cancellation, say) spent it first, the UPDATE above
		// changed nothing and this refund is refused: one exception never
		// covers two money decisions.
		var unowned bool
		if err := tx.QueryRow(ctx, `SELECT `+ticketScannedSQL+` AND NOT EXISTS (SELECT 1 FROM refund_scan_exceptions sx
			WHERE sx.ticket_id = t.id AND sx.used_by_refund = $2) FROM tickets t WHERE t.id = $1`, p.TicketID, r.ID).Scan(&unowned); err != nil {
			return res, err
		}
		if unowned {
			return res, scannedRefusal(p.TicketID)
		}
		res.Refunds = append(res.Refunds, r)
	}
	return res, nil
}

// driveSlack is what a drive needs besides the provider call itself (the
// claim before it).
const driveSlack = 2 * time.Second

// timeForCall reports whether ctx leaves room for one whole provider call.
func (e *Engine) timeForCall(ctx context.Context) bool {
	dl, ok := ctx.Deadline()
	return !ok || time.Until(dl) >= e.callTimeout+driveSlack
}
