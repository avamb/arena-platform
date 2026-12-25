// dashboard.go — a refund the organizer made in the provider's own dashboard
// (spec 36 section 7, PAY-05). The provider tells arena through the
// per-config webhook route; no refunds row of arena carries its id, so the
// engine writes one with origin 'provider_dashboard'. It is already
// succeeded and already settled: the money is back, and which tickets it
// covers is a human's call (the caller applies the AB-49 policy), so the
// engine's own settlement and repair passes must never touch it.
package refunds

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
)

// ErrCannotConfirm: the provider's refund could not be read back, so
// nothing was written. The caller answers 500 and the provider redelivers.
var ErrCannotConfirm = errors.New("refunds: the provider's refund could not be confirmed")

// DashboardRefund is what RecordDashboardRefund decided.
type DashboardRefund struct {
	// Found: the refund belongs to a payment of this organization.
	Found bool
	// Created: a new row was written (false on a replayed delivery).
	Created bool
	// MaybeOurs: the provider's refund carries an arena refund id (it was
	// created by arena) that no row has recorded yet. Nothing is written:
	// the sweep reads the refund back when its call's outcome is known.
	MaybeOurs bool
	Refund    Refund
	Payment   Payment
	// Full: this delivery completes the refund of the payment's ticket part.
	Full bool
	// Capped: the provider's amount exceeded what was still refundable and
	// the row was written with the remainder (an alert is owed).
	Capped bool
	// Parked: the payment was already fully refunded; the refund was written
	// in manual_review for an operator and nothing else moved.
	Parked bool
	// LegacyParked: refunds of the payment parked without a provider, which
	// this dashboard refund may duplicate (an alert is owed).
	LegacyParked []uuid.UUID
	// Unconfirmed: the refund belongs to a payment of this organization but
	// could not be read back from the provider after MaxDashboardConfirmAttempts
	// deliveries. No refund is written; a provider_event_unresolved record is,
	// the sweep alerts the operator, and the delivery is acknowledged so the
	// provider stops retrying.
	Unconfirmed bool
	// Skipped: the guard of RecordDashboardRefundGuarded refused under the
	// payment lock (arena's books changed since the event was computed).
	// Nothing was written; the next sweep computes the event again.
	Skipped bool
}

// failure_code of a dashboard refund row: why an operator is alerted.
const (
	DashboardPartial = "dashboard_partial"
	DashboardCapped  = "dashboard_capped"
	// DashboardGoodsReturned: nothing is left of the payment of a cart with
	// goods, but no refund names the goods; their order stays open and
	// shop.refundHold keeps them on the shelf.
	DashboardGoodsReturned = "dashboard_goods_returned"
	DashboardOverPayment   = "dashboard_over_payment"
	DashboardLegacyParked  = "dashboard_with_parked_legacy_refund"
)

// legacyParkedSQL selects refunds parked by migration 0138 before the refund
// engine existed: no provider, manual_review. None of them called a provider.
const legacyParkedSQL = `(provider IS NULL AND state = 'manual_review')`

// reachedProviderSQL selects refunds whose money may have moved: the
// provider was called for them, it answered with a refund id, or the money
// is already back (succeeded, an external settlement among them). A refund
// still requested, approved or claimed but never sent moved nothing, and the
// engine's own budget check parks it if a dashboard refund took its money.
const reachedProviderSQL = `(state = 'succeeded' OR provider_attempts > 0 OR provider_refund_id IS NOT NULL)`

// MaxDashboardConfirmAttempts is how many deliveries of one dashboard refund
// may fail to be read back before arena stops asking the provider to retry.
const MaxDashboardConfirmAttempts = 8

// DashboardApply handles the ticket side INSIDE the transaction that wrote
// the row, so the refund, cancellations and ticket order status commit
// together or not at all. An error rolls everything back: the caller
// answers 500 and the provider redelivers.
type DashboardApply func(ctx context.Context, tx pgx.Tx, res DashboardRefund) error

// RecordDashboardRefund writes the row for a SUCCEEDED refund event of the
// provider that no arena refund carries. The payment is found by the charge
// reference the event names, inside the organization whose config verified
// the delivery. Before anything is written the refund is read back from the
// provider (RefundLookup): the event only says where to look, the amount,
// currency and payment come from the provider's own answer. A pending or
// failed refund writes nothing; the provider sends another event when it
// settles.
func (e *Engine) RecordDashboardRefund(ctx context.Context, orgID uuid.UUID, provider string, ev payments.NormalizedEvent, apply DashboardApply) (DashboardRefund, error) {
	return e.RecordDashboardRefundGuarded(ctx, orgID, provider, ev, DashboardRecordOptions{}, apply)
}

// DashboardGuard runs inside RecordDashboardRefundGuarded's transaction,
// under the payment's lock, after a replay was ruled out and before anything
// is written. false skips the event: nothing is written (DashboardRefund.Skipped).
type DashboardGuard func(ctx context.Context, tx pgx.Tx, pay Payment) (bool, error)

// DashboardRecordOptions are the extras of RecordDashboardRefundGuarded.
type DashboardRecordOptions struct {
	// Guard re-reads arena's books under the payment lock (see
	// ExpectKnownRefunds); nil records unconditionally.
	Guard DashboardGuard
	// NotSentCodes are failure codes with which the provider's module refused
	// a refund BEFORE sending anything (AllPay: allpay.NotSentRefundCodes). An
	// arena refund parked with one of them after a single attempt moved no
	// money: it does not count against the budget of this dashboard refund,
	// and its review note says a dashboard refund was recorded behind it.
	NotSentCodes []string
}

// RecordDashboardRefundGuarded is RecordDashboardRefund with options. A caller
// that derived the event from arena's own books (a provider without refund
// events, whose sweep compares the provider's refunded total with arena's)
// passes a guard that re-reads those books under the payment lock, so a refund
// arena recorded meanwhile is never counted a second time.
func (e *Engine) RecordDashboardRefundGuarded(ctx context.Context, orgID uuid.UUID, provider string, ev payments.NormalizedEvent, opts DashboardRecordOptions, apply DashboardApply) (DashboardRefund, error) {
	var out DashboardRefund
	guard := opts.Guard
	chargeRef := strings.TrimSpace(ev.ProviderChargeRef)
	refundID := strings.TrimSpace(ev.ProviderRefundID)
	if provider == "" || refundID == "" || ev.RefundStatus != payments.RefundSucceeded {
		return out, nil
	}
	if arenaID := strings.TrimSpace(ev.ArenaRefundID); arenaID != "" {
		// Created by arena. If this organization has that refund the engine
		// owns the outcome; if not, it belongs to another arena environment
		// sharing the provider account and is not ours.
		var exists bool
		if err := e.inTx(ctx, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM refunds WHERE id::text = $1 AND org_id = $2)`,
				arenaID, orgID).Scan(&exists)
		}); err != nil {
			return out, err
		}
		if exists {
			out.MaybeOurs = true
			e.logger.Error("refunds: REFUND EVENT FOR AN ARENA REFUND THAT HAS NO PROVIDER ID RECORDED YET; the sweep reads it back",
				"event", "refund_event_before_record", "refund_id", arenaID, "provider_refund_id", refundID, "provider", provider)
		}
		return out, nil
	}
	// Look for the payment the event names BEFORE asking the provider: the
	// organizer's account also refunds payments of their other sites, and
	// those must cost neither a provider call nor a log line.
	if chargeRef != "" {
		known, err := e.knownPayment(ctx, orgID, provider, chargeRef)
		if err != nil {
			return out, err
		}
		if !known {
			// A payment that only knows its checkout id (no charge
			// reference stored) cannot be matched by the reference the
			// event names: resolve those first, then look again.
			remaining, terr, err := e.resolveMissingChargeRefs(ctx, orgID, provider)
			if err != nil {
				return out, err
			}
			if known, err = e.knownPayment(ctx, orgID, provider, chargeRef); err != nil {
				return out, err
			}
			if !known && remaining == 0 {
				// Not a payment of this organization YET: a hosted payment
				// learns its charge reference only from its success, and the
				// refund may have been delivered first (D2). It is remembered
				// while some payment still waits for its success, so that
				// success parks the order instead of issuing tickets. Under
				// the shared lock a success that committed meanwhile makes the
				// reference known: record the refund the usual way then.
				if known, err = e.RememberEarlyRefund(ctx, orgID, provider, chargeRef, refundID, ev.AmountMinor, ev.Currency); err != nil {
					return out, err
				}
				if !known {
					return out, nil
				}
			}
			if !known {
				if terr != nil {
					// A transient failure: the provider redelivers, bounded.
					attempts, cerr := e.noteUnconfirmed(ctx, orgID, provider, refundID, terr)
					if cerr != nil {
						return out, errors.Join(terr, cerr)
					}
					if attempts < MaxDashboardConfirmAttempts {
						return out, errors.Join(ErrCannotConfirm, terr)
					}
				}
				detail := "payments without a stored charge reference: " + strconv.Itoa(remaining)
				if terr != nil {
					detail += "; " + terr.Error()
				}
				if rerr := e.recordUnresolved(ctx, UnresolvedEvent{OrgID: orgID, Provider: provider, ProviderRefundID: refundID,
					Kind: UnresolvedNoChargeRef, ChargeRef: chargeRef, Detail: detail}); rerr != nil {
					return out, rerr
				}
				out.Unconfirmed = true
				return out, nil
			}
		}
	}
	confirmed, ok, err := e.confirmProviderRefund(ctx, orgID, provider, refundID)
	if err != nil {
		if errors.Is(err, ErrCannotConfirm) {
			// Bounded whether or not the event names a payment: one that
			// names none would otherwise be redelivered for days.
			attempts, cerr := e.noteUnconfirmed(ctx, orgID, provider, refundID, err)
			if cerr != nil {
				return out, errors.Join(err, cerr)
			}
			if attempts >= MaxDashboardConfirmAttempts {
				// A visible record and an ops alert (sent by the sweep);
				// only once it is written is the delivery acknowledged.
				kind := UnresolvedUnconfirmed
				if chargeRef == "" {
					kind = UnresolvedNoPayment
				}
				if rerr := e.recordUnresolved(ctx, UnresolvedEvent{OrgID: orgID, Provider: provider, ProviderRefundID: refundID,
					Kind: kind, ChargeRef: chargeRef, Attempts: attempts, Detail: err.Error()}); rerr != nil {
					return out, errors.Join(err, rerr)
				}
				out.Unconfirmed = true
				return out, nil
			}
		}
		return out, err
	}
	if !ok {
		return out, nil
	}
	if confirmed.ProviderChargeRef != "" {
		chargeRef = confirmed.ProviderChargeRef
	}
	if chargeRef == "" || confirmed.AmountMinor <= 0 {
		return out, nil
	}
	err = e.inTx(ctx, func(tx pgx.Tx) error {
		var payID uuid.UUID
		err := tx.QueryRow(ctx, `SELECT pi.id FROM payment_intents pi
			WHERE org_id = $1 AND provider = $2 AND (provider_charge_ref = $3 OR provider_payment_id = $3)`+spokenForSQL("$4")+`
			ORDER BY created_at DESC LIMIT 1`, orgID, provider, chargeRef, configArg(ctx)).Scan(&payID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // not a payment of this organization
		}
		if err != nil {
			return err
		}
		if err := LockPaymentGroupTx(ctx, tx, payID); err != nil {
			return err
		}
		// Read under the lock: a refund of another payment of the checkout may
		// have changed which one pays for the tickets.
		pay, err := getPayment(ctx, tx, payID)
		if err != nil {
			return err
		}
		out.Found, out.Payment = true, pay
		if cur := strings.ToUpper(strings.TrimSpace(confirmed.Currency)); cur != "" && cur != strings.ToUpper(pay.Currency) {
			out.Found = false // not this payment's money
			return nil
		}
		// A replayed delivery is recognised BEFORE the budget: a refund that
		// is already recorded must never look like money beyond the payment.
		var seen bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM refunds WHERE provider = $1 AND provider_refund_id = $2)`,
			provider, refundID).Scan(&seen); err != nil {
			return err
		}
		if seen {
			// The projection is recomputed from the payment's refunds, so a
			// repeat changes nothing that is already in place and catches up
			// an order that did not follow the recorded refund.
			return e.projectPaymentTx(ctx, tx, pay)
		}
		// What is still refundable: the payment minus every refund that
		// counts against its budget (arena's own, earlier dashboard ones, and
		// the external refunds of the payment's order, externalOnPaymentSQL). A
		// refused refund moved no money. A refund parked before the refund
		// engine existed (no provider, manual_review) never called a provider
		// either: this dashboard refund may well be that money, so it is not
		// counted, and the operator is told to resolve the parked one. Only
		// refunds that reached the provider count (reachedProviderSQL).
		taken, legacy, err := dashboardTakenTx(ctx, tx, pay.ID, opts.NotSentCodes)
		if err != nil {
			return err
		}
		if guard != nil {
			// The caller computed the event from arena's books (the AllPay
			// sweep): it is recorded only if they still read the same under
			// this lock, or the same money could be counted twice.
			proceed, err := guard(ctx, tx, pay)
			if err != nil {
				return err
			}
			if !proceed {
				out.Found, out.Skipped = false, true
				return nil
			}
		}
		// A payment that did not complete the checkout bought nothing of the
		// order: its refund names no order and asks nobody to attribute it.
		var orderID *uuid.UUID
		if pay.CheckoutSessionID != nil && !pay.PaidByAnother {
			if err := tx.QueryRow(ctx, `SELECT id FROM orders WHERE checkout_session_id = $1 AND org_id = $2`,
				*pay.CheckoutSessionID, orgID).Scan(&orderID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		amount := confirmed.AmountMinor
		left := pay.Amount - taken // payment-level: the provider refunds the whole charge
		if left <= 0 {
			// The payment is already fully refunded, yet the provider says
			// more money went back: recorded as a parked row for an operator
			// (the buyer may have been refunded twice). Nothing else moves.
			r, err := scanRefund(tx.QueryRow(ctx, `
				INSERT INTO refunds (payment_intent_id, org_id, order_id, amount, currency, reason, requested_by,
				                     state, settlement, provider, provider_refund_id, provider_status, origin,
				                     cancel_ticket, failure_code, failure_reason, alert_due_at)
				VALUES ($1, $2, $3, $4, $5, 'refund made in the provider dashboard', 'provider_dashboard',
				        'manual_review', 'provider', $6, $7, 'succeeded', 'provider_dashboard', false, $8,
				        'the provider reports this refund after the payment was already fully refunded', now())
				ON CONFLICT (provider, provider_refund_id) WHERE provider IS NOT NULL AND provider_refund_id IS NOT NULL DO NOTHING
				RETURNING `+refundColumns, pay.ID, orgID, orderID, amount, pay.Currency, provider, refundID, DashboardOverPayment))
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			out.Parked, out.Refund = true, r
			e.logReview(r)
			return e.writeAudit(ctx, tx, audit.Event{ActorType: "system", Action: "v1.refund.dashboard",
				ResourceType: "refund", ResourceID: r.ID.String(),
				Metadata: map[string]any{"provider": provider, "amount": r.Amount, "currency": r.Currency,
					"order_id": uuidString(r.OrderID), "over_payment": true}})
		}
		if amount > left {
			out.Capped = true
			amount = left
		}
		var shopOrderID *uuid.UUID
		var goods int64
		shared := pay.CheckoutSessionID != nil && pay.ShopAmount > 0
		if shared && !out.Capped {
			if amount == pay.ShopAmount || amount == pay.Amount {
				err := tx.QueryRow(ctx, `SELECT id FROM shop_orders
					WHERE payment_intent_id = $1 AND org_id = $2 AND checkout_session_id = $3
					  AND origin = 'ticket_cart' AND total = $4 AND currency = $5
					FOR UPDATE`, pay.ID, orgID, *pay.CheckoutSessionID, pay.ShopAmount, pay.Currency).Scan(&shopOrderID)
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
			}
			live := pay.ShopAmount
			if shopOrderID != nil {
				totals, err := gen.New(tx).SumShopOrderPaymentRefunds(ctx, *shopOrderID)
				if err != nil {
					return err
				}
				live = totals.Live
			}
			amount, goods, out.Full = dashboardAllocation(pay, amount, live)
			if goods == 0 {
				shopOrderID = nil
			} else if amount == 0 {
				orderID = nil
				amount, goods = goods, 0
			}
		}
		// The ticket row owns the provider id and gates both inserts on replay.
		var splitShopID *uuid.UUID
		if goods > 0 {
			splitShopID, shopOrderID = shopOrderID, nil
		}
		// An alert is owed when the row is capped, when the recorded refunds
		// cover only part of the ticket allocation (tickets go under review
		// hold), or when a parked refund may be the same money.
		r, err := scanRefund(tx.QueryRow(ctx, `
			INSERT INTO refunds (payment_intent_id, org_id, order_id, shop_order_id, amount, currency, reason, requested_by,
			                     state, settlement, provider, provider_refund_id, provider_status, origin,
			                     cancel_ticket, succeeded_at, settled_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'refund made in the provider dashboard', 'provider_dashboard',
			        'succeeded', 'provider', $7, $8, 'succeeded', 'provider_dashboard', false, now(), now())
			ON CONFLICT (provider, provider_refund_id) WHERE provider IS NOT NULL AND provider_refund_id IS NOT NULL DO NOTHING
			RETURNING `+refundColumns, pay.ID, orgID, orderID, shopOrderID, amount, pay.Currency, provider, refundID))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // a delivery that raced this one home
		}
		if err != nil {
			return err
		}
		if splitShopID != nil {
			part, err := scanRefund(tx.QueryRow(ctx, `
				INSERT INTO refunds (payment_intent_id, org_id, shop_order_id, amount, currency, reason, requested_by,
					state, settlement, provider, provider_status, origin, cancel_ticket, succeeded_at, settled_at)
				SELECT payment_intent_id, org_id, $2, $3, currency, 'shop part of refund ' || id::text, requested_by,
					state, settlement, provider, provider_status, origin, cancel_ticket, succeeded_at, settled_at
				FROM refunds WHERE id = $1 RETURNING `+refundColumns, r.ID, *splitShopID, goods))
			if err != nil {
				return err
			}
			if err := e.ProjectOrderTx(ctx, tx, part, pay); err != nil {
				return err
			}
		}
		if err := QueueLossCheckTx(ctx, tx, pay.ID); err != nil {
			return err
		}
		out.LegacyParked = legacy
		out.Created, out.Refund = true, r
		if len(opts.NotSentCodes) > 0 {
			e.noteDashboardBehindNotSent(ctx, tx, pay.ID, r, opts.NotSentCodes)
		}
		if !shared {
			// Keep cumulative settlement for a payment with one part.
			var total int64
			if err := tx.QueryRow(ctx, `SELECT COALESCE(SUM(amount), 0)::bigint FROM refunds
				WHERE payment_intent_id = $1 AND state = 'succeeded' AND shop_order_id IS NULL`, pay.ID).Scan(&total); err != nil {
				return err
			}
			out.Full = total >= pay.TicketAmount()
		}
		// goodsOpen: the ticket money is back, and with it money of goods that
		// no refund names; the shop order did not follow.
		goodsOpen := false
		if !pay.PaidByAnother && pay.CheckoutSessionID != nil && shopOrderID == nil {
			money, several, err := PaymentCheckoutMoneyTx(ctx, tx, pay.ID, pay.CheckoutSessionID)
			if err != nil {
				return err
			}
			all := money.AllReturned && money.ByUnnamed
			goodsOpen = shared && all && !out.Full
			// Of several payments another one may still pay a part of the tickets.
			out.Full = all || (out.Full && !several)
		}
		code := ""
		switch {
		case len(legacy) > 0:
			code = DashboardLegacyParked
		case out.Capped:
			code = DashboardCapped
		case goodsOpen:
			code = DashboardGoodsReturned
		case !out.Full && shopOrderID == nil && !pay.PaidByAnother:
			code = DashboardPartial
		}
		if code != "" {
			if r, err = scanRefund(tx.QueryRow(ctx, `UPDATE refunds SET alert_due_at = now(), failure_code = $2
				WHERE id = $1 RETURNING `+refundColumns, r.ID, code)); err != nil {
				return err
			}
			out.Refund = r
		}
		meta := map[string]any{"provider": provider, "amount": r.Amount, "provider_amount": confirmed.AmountMinor,
			"currency": r.Currency, "order_id": uuidString(r.OrderID), "shop_order_id": uuidString(r.ShopOrderID),
			"full": out.Full, "capped": out.Capped}
		if splitShopID != nil {
			meta["shop_order_id"], meta["shop_amount"] = splitShopID.String(), goods
		}
		if len(legacy) > 0 {
			ids := make([]string, 0, len(legacy))
			for _, id := range legacy {
				ids = append(ids, id.String())
			}
			meta["parked_pre_engine_refunds"] = ids
		}
		if err := e.writeAudit(ctx, tx, audit.Event{ActorType: "system", Action: "v1.refund.dashboard",
			ResourceType: "refund", ResourceID: r.ID.String(), Metadata: meta}); err != nil {
			return err
		}
		if r.ShopOrderID != nil {
			return e.ProjectOrderTx(ctx, tx, r, pay)
		}
		// Standalone shop orders also follow the refund in this transaction.
		if err := e.projectPaymentTx(ctx, tx, pay); err != nil {
			return err
		}
		if apply != nil {
			return apply(ctx, tx, out)
		}
		return nil
	})
	return out, err
}

func dashboardAllocation(pay Payment, amount, live int64) (tickets, goods int64, full bool) {
	switch {
	case amount == pay.Amount && live == 0:
		return pay.TicketAmount(), pay.ShopAmount, true
	case amount == pay.TicketAmount() && amount != pay.ShopAmount:
		return amount, 0, true
	case amount == pay.ShopAmount && amount != pay.TicketAmount() && live == 0:
		return 0, amount, false
	}
	return amount, 0, false
}

// projectPaymentTx runs Options.ProjectPayment on tx for a payment without a
// checkout session (a shop order); the payment lock is already held, so the
// order row is locked after it, as every refund writer does.
func (e *Engine) projectPaymentTx(ctx context.Context, tx pgx.Tx, pay Payment) error {
	if pay.CheckoutSessionID != nil || e.projectPayment == nil || pay.ID == uuid.Nil {
		return nil
	}
	return e.projectPayment(ctx, tx, pay.ID)
}

// knownPayment reports whether chargeRef names a payment of this organization.
func (e *Engine) knownPayment(ctx context.Context, orgID uuid.UUID, provider, chargeRef string) (bool, error) {
	var known bool
	err := e.inTx(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payment_intents pi
			WHERE org_id = $1 AND provider = $2 AND (provider_charge_ref = $3 OR provider_payment_id = $3)`+spokenForSQL("$4")+`)`,
			orgID, provider, chargeRef, configArg(ctx)).Scan(&known)
	})
	return known, err
}

// missingChargeRefWindow and missingChargeRefPerEvent bound which payments
// without a stored charge reference one refund event tries to resolve.
const (
	missingChargeRefWindow   = "180 days"
	missingChargeRefPerEvent = 5
)

// resolveMissingChargeRefs reads the charge reference of the organization's
// recent succeeded payments that only know their provider payment id, and
// stores each one it gets (as the refund call does). remaining is how many
// such payments are still unresolved afterwards; transient is the last
// failure that a later attempt may not repeat; err is a database failure.
func (e *Engine) resolveMissingChargeRefs(ctx context.Context, orgID uuid.UUID, provider string) (remaining int, transient, err error) {
	type candidate struct {
		id  uuid.UUID
		ref string
	}
	var (
		cands []candidate
		total int
	)
	if err := e.inTx(ctx, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM payment_intents pi
			WHERE org_id = $1 AND provider = $2 AND state = 'succeeded' AND provider_charge_ref IS NULL
			  AND COALESCE(provider_payment_id, '') <> '' AND created_at > now() - $3::interval`+spokenForSQL("$4"),
			orgID, provider, missingChargeRefWindow, configArg(ctx)).Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT id, provider_payment_id FROM payment_intents pi
			WHERE org_id = $1 AND provider = $2 AND state = 'succeeded' AND provider_charge_ref IS NULL
			  AND COALESCE(provider_payment_id, '') <> '' AND created_at > now() - $3::interval`+spokenForSQL("$4")+`
			ORDER BY created_at DESC LIMIT `+strconv.Itoa(missingChargeRefPerEvent), orgID, provider, missingChargeRefWindow, configArg(ctx))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c candidate
			if err := rows.Scan(&c.id, &c.ref); err != nil {
				return err
			}
			cands = append(cands, c)
		}
		return rows.Err()
	}); err != nil {
		return 0, nil, err
	}
	if total == 0 {
		return 0, nil, nil
	}
	callCtx, cancel := context.WithTimeout(ctx, e.callTimeout)
	defer cancel()
	module, berr := e.modules.Build(callCtx, orgID, provider)
	if berr != nil {
		return total, berr, nil
	}
	resolver, ok := module.(payments.ChargeRefResolver)
	if !ok {
		return total, nil, nil
	}
	remaining = total
	for _, c := range cands {
		ref, rerr := resolver.ResolveChargeRef(callCtx, c.ref)
		if rerr != nil {
			if _, _, declined := payments.RefundDeclined(rerr); !declined {
				transient = rerr
			}
			continue
		}
		if ref == "" {
			continue
		}
		if err := e.inTx(ctx, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE payment_intents SET provider_charge_ref = $2, updated_at = now()
				WHERE id = $1 AND provider_charge_ref IS NULL`, c.id, ref)
			return err
		}); err != nil {
			return remaining, transient, err
		}
		remaining--
	}
	return remaining, transient, nil
}

// noteUnconfirmed records one delivery whose refund could not be read back
// and returns how many such deliveries this refund has had.
func (e *Engine) noteUnconfirmed(ctx context.Context, orgID uuid.UUID, provider, refundID string, cause error) (int, error) {
	var n int
	err := e.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO audit_events (occurred_at, actor_type, action, resource_type, resource_id, metadata)
			VALUES (now(), 'system', 'v1.refund.dashboard_unconfirmed', 'provider_refund', $1,
			        jsonb_build_object('org_id', $2::text, 'provider', $3::text, 'error', $4::text))`,
			refundID, orgID, provider, truncate(cause.Error(), 300)); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM audit_events
			WHERE action = 'v1.refund.dashboard_unconfirmed' AND resource_type = 'provider_refund'
			  AND resource_id = $1 AND metadata->>'org_id' = $2::text`, refundID, orgID).Scan(&n)
	})
	return n, err
}

// confirmProviderRefund reads the refund back from the provider. ok is false
// when it is not a succeeded refund of a provider that can be asked (nothing
// to record); a read that fails is ErrCannotConfirm so the delivery is
// retried rather than trusted.
func (e *Engine) confirmProviderRefund(ctx context.Context, orgID uuid.UUID, provider, refundID string) (payments.RefundResult, bool, error) {
	desc, hasModule := e.modules.Descriptor(provider)
	if !hasModule || !desc.Capabilities.RefundLookup {
		return payments.RefundResult{}, false, nil
	}
	callCtx, cancel := context.WithTimeout(ctx, e.callTimeout)
	defer cancel()
	module, err := e.modules.Build(callCtx, orgID, provider)
	if err != nil {
		return payments.RefundResult{}, false, errors.Join(ErrCannotConfirm, err)
	}
	looker, ok := module.(payments.RefundLookup)
	if !ok {
		return payments.RefundResult{}, false, nil
	}
	res, err := looker.RefundStatus(callCtx, refundID)
	if errors.Is(err, payments.ErrRefundNotFound) {
		// The provider says there is no such refund: nothing to record, and
		// redelivering cannot change that.
		return payments.RefundResult{}, false, nil
	}
	if err != nil {
		return payments.RefundResult{}, false, errors.Join(ErrCannotConfirm, err)
	}
	if res.Status != payments.RefundSucceeded {
		return payments.RefundResult{}, false, nil
	}
	return res, true, nil
}
