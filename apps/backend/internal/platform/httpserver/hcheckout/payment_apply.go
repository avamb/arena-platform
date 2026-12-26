// payment_apply.go — applying one verified payment event without HTTP
// (spec 73, stage S3.5).
//
// The payment webhook's state machine used to live inside the HTTP handler
// (processPaymentWebhook), so a payment outcome arena learned any other way —
// the answer of a charge arena made itself, a status read back from the
// provider — could only reach it through a fake request. It is split here
// into three parts that every caller shares:
//
//   - planProviderEvent: the decisions that need no lock (event kind and type,
//     the payment intent the event names, tenant scope, terminal and parked
//     states, the amount guard, the transition table). It answers either a
//     final result (ignored, not ours) or a plan;
//   - applyPlanTx (payment_intents.go): the writes, all on the caller's
//     transaction, in the same order and under the same locks as before;
//   - AfterProviderEventCommit (payment_intents.go): what runs after the
//     caller committed.
//
// The webhook (processPaymentWebhook) is now a wrapper over these parts: it
// plans on the pool outside a transaction, opens the transaction, applies,
// commits and maps the result to the same HTTP answer as before.
// ApplyProviderEventTx is the entry point for a caller that already holds a
// transaction; it plans on that transaction (never on the pool).
//
// Stage S2 of spec 73 connects the shop subscription: a Capture Token event
// (payments.EventCardSaved) is matched against the subscription's card
// requests before any payment intent is looked up (applyCardSavedTx), and the
// payment of a subscription attempt is handed to the subscription core
// instead of the shop's own fulfilment (shop_payments.go).
package hcheckout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shopsub"
)

// ApplyOutcome says how a payment event resolved.
type ApplyOutcome string

const (
	// ApplyProcessed — the event moved the payment intent. The caller
	// commits and then runs AfterProviderEventCommit.
	ApplyProcessed ApplyOutcome = "processed"
	// ApplyIgnored — understood and deliberately not acted on (unknown
	// type or kind, terminal or parked intent, unreachable transition, an
	// unpaid checkout.session.completed). Nothing was written.
	ApplyIgnored ApplyOutcome = "ignored"
	// ApplyNotOurs — the event names no payment of this organization and
	// provider. Nothing was written.
	ApplyNotOurs ApplyOutcome = "not_ours"
	// ApplyDuplicate — the (provider_payment_id, event_type) pair was
	// already applied. The caller must roll back: earlier statements of the
	// same call may have written (an early refund taken).
	ApplyDuplicate ApplyOutcome = "duplicate"
)

// ApplyResult is what applying one payment event decided.
type ApplyResult struct {
	Outcome ApplyOutcome
	// EventType is the provider's event name (the idempotency key half).
	EventType string
	// Reason explains an ignored, not-ours or duplicate outcome.
	Reason string
	// ProviderPaymentID is the provider id the event named.
	ProviderPaymentID string
	// PreviousState is the intent's state before the event (processed only).
	PreviousState string
	// PaymentIntent is the intent after the event (processed only).
	PaymentIntent gen.PaymentIntentRow
	// CheckoutCompleted: the ticket checkout of this payment completed on
	// the transaction.
	CheckoutCompleted bool
	// ShopOrderUpdated: a shop order of this payment was moved.
	ShopOrderUpdated bool
	// dateGone: the payment is recorded for a cancelled date (date_gone.go).
	dateGone bool
	// metric replaces the outcome label of a not-ours result; empty keeps it.
	metric string
}

// ApplyError is a failure while applying a payment event. Status is the HTTP
// status the webhook answers with it: a 4xx means the event itself is
// unusable, a 5xx that the transaction is aborted and the event must be
// applied again later. The caller always rolls back.
type ApplyError struct {
	Status  int
	Code    string
	Message string
	// metric is the webhook outcome label counted with the error; empty
	// means the error is not counted.
	metric string
}

func (e *ApplyError) Error() string {
	return fmt.Sprintf("hcheckout: payment event: %s (%d): %s", e.Code, e.Status, e.Message)
}

// Retryable reports whether applying the event again later may succeed.
func (e *ApplyError) Retryable() bool { return e.Status >= http.StatusInternalServerError }

func applyErr(status int, code, message, metric string) *ApplyError {
	return &ApplyError{Status: status, Code: code, Message: message, metric: metric}
}

// ErrEventNotApplicable is returned by ApplyProviderEventTx for a refund or a
// dispute event: those are not payment state changes and keep their own
// paths (processRefundWebhook, processDisputeWebhook).
var ErrEventNotApplicable = errors.New("hcheckout: refund and dispute events are not applied by ApplyProviderEventTx")

// applyPlan is what planProviderEvent decided for an event that moves a
// payment intent: everything applyPlanTx needs.
type applyPlan struct {
	route        WebhookRoute
	req          webhookPaymentIntentRequest
	pi           gen.PaymentIntentRow
	currentState string
	targetState  string
	paidEvent    bool
	parkCheckout bool
	// cardSaved: a Capture Token event (spec 73 §4.4). It names no payment
	// intent; applyPlanTx hands it to applyCardSavedTx.
	cardSaved bool
}

// eventRequest turns a module's verified event into the request the state
// machine runs on. body is the raw delivery: for a Stripe event on its config
// route (no ExpectedProvider) the envelope still names what was charged.
func eventRequest(ev payments.NormalizedEvent, expectedProvider string, body []byte) webhookPaymentIntentRequest {
	req := webhookRequestFromEvent(ev)
	if expectedProvider == "" {
		// A Stripe event on its config route: the module normalizes
		// the kind, the envelope still names what was charged (D-01).
		// Its signature was checked with a Stripe secret, and Stripe
		// always sends an envelope: the amount is required whatever
		// the body's shape.
		req.StripeEnvelope = true
		if env, err := parseWebhookPaymentIntentRequest(body); err == nil {
			req.PaidAmountMinor, req.PaidCurrency = env.PaidAmountMinor, env.PaidCurrency
			req.BuyerEmail = env.BuyerEmail
		}
	}
	return req
}

// ApplyProviderEventTx applies one VERIFIED payment event on the caller's
// transaction tx: the same state machine, locks and writes as the payment
// webhook, without HTTP. route scopes the event exactly as a webhook route
// scopes a delivery (organization, provider, configuration); ev is the
// module's normalization of the event and becomes route.Event.
//
// Contract:
//   - Every read and write runs inside a SAVEPOINT of tx (a nested
//     transaction), never on the pool.
//   - ApplyProcessed: the savepoint is released; the writes become durable
//     when the caller commits tx, after which it calls
//     AfterProviderEventCommit.
//   - Any other outcome (ignored, not ours, duplicate) or an error: the
//     savepoint is rolled back, so nothing of this call is left on tx — not
//     even an early refund taken before a duplicate was found — and tx stays
//     usable. The caller's own writes before the call survive; it may commit
//     or roll back tx as it decides.
//   - ev.Raw must be one JSON value: otherwise *ApplyError 400
//     webhook.invalid_json, the webhook's own answer to such a body.
//   - A refund or dispute event answers ErrEventNotApplicable.
//
// The webhook does not go through this function: it owns its transaction
// and runs planProviderEvent and applyPlanTx directly, so its behaviour is
// unchanged.
func (h *Handler) ApplyProviderEventTx(ctx context.Context, tx pgx.Tx, route WebhookRoute, ev payments.NormalizedEvent) (ApplyResult, error) {
	if h == nil || tx == nil {
		return ApplyResult{}, errors.New("hcheckout: no handler or transaction to apply a payment event with")
	}
	if !json.Valid(ev.Raw) {
		return ApplyResult{}, applyErr(http.StatusBadRequest, "webhook.invalid_json", "request body is not valid JSON", "")
	}
	if ev.Kind == payments.EventRefundUpdated || isDisputeEvent(&ev) {
		return ApplyResult{}, ErrEventNotApplicable
	}
	route.Event = &ev
	req := eventRequest(ev, route.ExpectedProvider, ev.Raw)

	sp, err := tx.Begin(ctx)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("hcheckout: payment event savepoint: %w", err)
	}
	res, applyErr := h.applyInSavepoint(ctx, sp, route, req)
	if applyErr != nil || res.Outcome != ApplyProcessed {
		if rbErr := sp.Rollback(ctx); rbErr != nil {
			return ApplyResult{}, errors.Join(applyErr, fmt.Errorf("hcheckout: roll back the payment event savepoint: %w", rbErr))
		}
		return res, applyErr
	}
	if err := sp.Commit(ctx); err != nil {
		return ApplyResult{}, fmt.Errorf("hcheckout: release the payment event savepoint: %w", err)
	}
	return res, nil
}

// applyInSavepoint plans and applies one event on sp.
func (h *Handler) applyInSavepoint(ctx context.Context, sp pgx.Tx, route WebhookRoute, req webhookPaymentIntentRequest) (ApplyResult, error) {
	plan, final, err := h.planProviderEvent(ctx, gen.New(sp), route, req)
	if err != nil {
		return ApplyResult{}, err
	}
	if final != nil {
		return *final, nil
	}
	return h.applyPlanTx(ctx, sp, plan)
}

// planProviderEvent makes every decision that needs no lock. q is the pool
// for the webhook (outside any transaction, as before) and the caller's
// transaction for ApplyProviderEventTx. It answers a final result (nothing
// to write), an error, or the plan for applyPlanTx.
func (h *Handler) planProviderEvent(ctx context.Context, q *gen.Queries, route WebhookRoute, req webhookPaymentIntentRequest) (applyPlan, *ApplyResult, error) {
	ignored := func(reason string) (applyPlan, *ApplyResult, error) {
		return applyPlan{}, &ApplyResult{Outcome: ApplyIgnored, EventType: req.EventType, Reason: reason, ProviderPaymentID: req.ProviderPaymentID}, nil
	}
	notOurs := func() (applyPlan, *ApplyResult, error) {
		return applyPlan{}, &ApplyResult{Outcome: ApplyNotOurs, EventType: req.EventType, Reason: "not an arena payment", ProviderPaymentID: req.ProviderPaymentID}, nil
	}

	// A saved card (Capture Token, spec 73 §4.4) moves no money and has no
	// payment intent: it is matched against the subscription's card requests
	// BEFORE any intent is looked up, on the caller's transaction.
	if route.Event != nil && route.Event.Kind == payments.EventCardSaved {
		return applyPlan{route: route, req: req, cardSaved: true}, nil, nil
	}

	// A module's event is decided by its KIND alone (spec 36, warning M1): a
	// kind the core does not map — a refund, a dispute, an unpaid completed
	// session, an event type the module does not know — is acknowledged
	// without a transition, with no fallback to the event-type table and
	// before any payment id is demanded (a refund event names no payment).
	if route.Event != nil && req.TargetState == "" {
		return ignored("unknown event type; no state transition performed")
	}

	if req.ProviderPaymentID == "" {
		return applyPlan{}, nil, applyErr(http.StatusBadRequest, "webhook.missing_provider_payment_id", "provider_payment_id is required", "")
	}
	if req.EventType == "" {
		return applyPlan{}, nil, applyErr(http.StatusBadRequest, "webhook.missing_event_type", "event_type is required", "")
	}

	// Resolve target state.
	targetState := req.TargetState
	if targetState == "" {
		mapped, ok := webhookEventTypeToState[req.EventType]
		if !ok {
			// Unknown event type — acknowledge without processing (common for
			// provider events we don't handle, e.g. "payment_intent.created").
			return ignored("unknown event type; no state transition performed")
		}
		targetState = mapped
	}

	// Hosted Checkout Session gate. Stripe fires checkout.session.completed
	// as soon as the buyer finishes the hosted page — for an async payment
	// method that happens long BEFORE the money settles, and for a
	// zero-amount session no money moves at all. Only payment_status "paid"
	// means the funds are captured; anything else is acknowledged and left
	// for the matching async_payment_succeeded / _failed event.
	//
	// Note this deliberately runs BEFORE the idempotency insert: an
	// acknowledged-but-unprocessed event must NOT consume the
	// (provider_payment_id, event_type) key, or the later real event for the
	// same pair would be swallowed as a duplicate.
	if route.Event == nil && req.EventType == eventCheckoutSessionCompleted && req.PaymentStatus != checkoutSessionPaid {
		return ignored("checkout session completed but payment_status is not paid")
	}

	// A hosted session that expired unpaid fails the intent with a specific,
	// machine-readable code so the order-status surface can tell "the buyer
	// walked away" from "the card was declined".
	if req.EventType == eventCheckoutSessionExpired && req.FailureCode == nil {
		code := failureCodeSessionExpired
		msg := "the hosted checkout session expired before it was paid"
		req.FailureCode = &code
		req.FailureMessage = &msg
	}

	// Look up the payment intent by provider ID (on the webhook: outside the
	// transaction so we know the current state before acquiring a lock).
	pi, err := q.GetPaymentIntentByProviderID(ctx, req.ProviderPaymentID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			if route.ForeignEventIsOK {
				// Expected traffic, not an error: the organizer's provider
				// account is shared with their other sites, so events for
				// payments arena never created arrive constantly. A 404 here
				// would make the provider retry for days and warn the account
				// owner that our endpoint is failing.
				return notOurs()
			}
			return applyPlan{}, nil, applyErr(http.StatusNotFound, "webhook.intent_not_found", "no payment intent found for provider_payment_id", webhookOutcomeNotOurs)
		}
		h.logger.Error("webhook: intent lookup failed",
			slog.String("provider_payment_id", req.ProviderPaymentID),
			slog.String("error", err.Error()),
		)
		return applyPlan{}, nil, applyErr(http.StatusInternalServerError, "webhook.lookup_failed", "failed to locate payment intent", webhookOutcomeError)
	}

	// Tenant check. The signature proved the delivery came from the provider
	// account behind THIS config — it did not prove the payment belongs to
	// that organizer. Without this, organizer A could replay a genuine event
	// of their own account against a provider id belonging to organizer B and
	// move B's order. Treated as "not ours" rather than 403: the answer must
	// not tell the caller whether the id exists at all.
	if h.intentOutsideRoute(route, req.ProviderPaymentID, pi) {
		return notOurs()
	}
	if h.startedAfterDeletion(route, pi.ID, pi.CreatedAt) {
		return notOurs()
	}
	speaks, err := h.configSpeaksFor(ctx, q, route, pi.ID)
	if err != nil {
		h.logger.Error("webhook: reading the mode of a payment failed", slog.String("error", err.Error()))
		return applyPlan{}, nil, applyErr(http.StatusInternalServerError, "webhook.lookup_failed", "failed to locate payment intent", webhookOutcomeError)
	}
	if !speaks {
		return applyPlan{}, otherModeResult(req), nil
	}

	// Explicit rule (spec 65 §3.6): a payment_intents row created from a
	// Checkout Session (hosted OR embedded, keyed by its cs_… id) is moved
	// ONLY by checkout.session.completed / .expired / .async_payment_*. A
	// payment_intent.* event never changes it — above all a
	// payment_intent.payment_failed: a declined card leaves the session open
	// for another card, and a terminal intent would swallow the later
	// checkout.session.completed (a paid order lost). Today such an event
	// carries the pi_… and finds no row by provider_payment_id anyway; this
	// guard keeps it so if a lookup by pi_… is ever added.
	if paymentIntentEventOnCheckoutSession(req.EventType, pi) {
		return ignored("payment_intent events never move a checkout session payment")
	}

	// Apply state transition if the target state is reachable from the current state.
	currentState := pi.State
	// A paid event for an intent an earlier event already failed (D3,
	// money-checks 2026-12): Stripe does not guarantee event order, and the
	// money is captured. It is not dropped: it parks the payment, the
	// checkout and the order in manual_review below, and issues nothing
	// (applyPlanTx has the exception: a date that is cancelled).
	paidAfterFailure := currentState == "failed" && targetState == "succeeded"
	// The original verdict of the event, before any guard below parks it.
	paidEvent := targetState == "succeeded"
	if isTerminalPaymentIntentState(currentState) && !paidAfterFailure {
		// Already terminal — acknowledge without transitioning.
		return ignored("payment intent is already in a terminal state")
	}
	// A payment parked because its money was refunded before its success, or
	// paid after it had failed, waits for an operator: no later event moves
	// it — a paid one (async_payment_succeeded after completed) would release
	// it into a paid order with tickets, a failing one (expired, async
	// failure) would end the review and its alert without anyone deciding.
	if parkedUntilOperator(pi) {
		return ignored("payment is parked for manual review")
	}
	// D2 and D3 also park the ticket checkout. For a linked shop payment,
	// the checkout follows the intent into review for an amount mismatch too.
	parkCheckout := false

	// A paid event must name the amount arena asked for
	// (payment_amount_guard.go). A disagreement parks the payment for a
	// human instead of shipping tickets. A module's event is checked on its
	// config route. A Stripe event is checked on both routes, and one that
	// names no amount is a disagreement too: Stripe states amount_total or
	// amount_received on every payment event. Only the flat mock shape on
	// the legacy route carries no amount and is not checked.
	if targetState == "succeeded" {
		why := ""
		switch {
		case route.Event != nil && route.ExpectedProvider != "":
			why = paidAmountMismatch(*route.Event, pi.Amount, pi.Currency)
		case route.ExpectedProvider == "" && req.StripeEnvelope && req.PaidAmountMinor == nil:
			why = "the provider reports a payment without an amount"
		case route.ExpectedProvider == "" && req.PaidAmountMinor != nil:
			why = paidAmountMismatch(payments.NormalizedEvent{
				AmountMinor: *req.PaidAmountMinor,
				Currency:    req.PaidCurrency,
			}, pi.Amount, pi.Currency)
		}
		if why != "" {
			h.logger.Error("PAYMENT AMOUNT MISMATCH: payment intent parked in manual_review",
				slog.String("payment_intent_id", pi.ID.String()),
				slog.String("provider", pi.Provider),
				slog.String("reason", why),
			)
			targetState = "manual_review"
			code := failureCodeAmountMismatch
			req.FailureCode, req.FailureMessage = &code, &why
		}
	}
	if paidAfterFailure {
		parkCheckout = true
		if targetState == "succeeded" {
			h.logger.Error("PAYMENT AFTER FAILURE: a paid event arrived for a failed payment intent; it goes to manual_review unless its date is cancelled",
				slog.String("payment_intent_id", pi.ID.String()),
				slog.String("provider", pi.Provider),
				slog.String("event_type", req.EventType),
			)
			targetState = "manual_review"
			code := failureCodePaidAfterFailure
			msg := "the provider reports this payment paid after an earlier event had failed it; check the provider dashboard, then issue the tickets or refund by hand"
			req.FailureCode, req.FailureMessage = &code, &msg
		}
	}

	if !validWebhookTransition(currentState, targetState) {
		// Transition not valid — acknowledge without transitioning.
		return ignored("state transition not valid from current state")
	}

	return applyPlan{
		route:        route,
		req:          req,
		pi:           pi,
		currentState: currentState,
		targetState:  targetState,
		paidEvent:    paidEvent,
		parkCheckout: parkCheckout,
	}, nil, nil
}

// intentOutsideRoute reports whether the payment intent belongs to another
// organization or provider than the route: the tenant check of
// planProviderEvent, shared with recordPaymentAttempt.
func (h *Handler) intentOutsideRoute(route WebhookRoute, providerPaymentID string, pi gen.PaymentIntentRow) bool {
	if route.ExpectedProvider != "" && !strings.EqualFold(pi.Provider, route.ExpectedProvider) {
		h.logger.Warn("webhook: payment intent belongs to a different provider than the config in the URL",
			slog.String("provider_payment_id", providerPaymentID),
			slog.String("config_provider", route.ExpectedProvider),
			slog.String("intent_provider", pi.Provider),
		)
		return true
	}
	if route.SignerProvider != "" && !strings.EqualFold(pi.Provider, route.SignerProvider) {
		h.logger.Warn("webhook: payment intent belongs to a different provider than the secret that verified the delivery",
			slog.String("provider_payment_id", providerPaymentID),
			slog.String("signer_provider", route.SignerProvider),
			slog.String("intent_provider", pi.Provider),
		)
		return true
	}
	if route.ExpectedOrgID != nil && pi.OrgID != *route.ExpectedOrgID {
		h.logger.Warn("webhook: payment intent belongs to a different organization than the config in the URL",
			slog.String("provider_payment_id", providerPaymentID),
			slog.String("config_org_id", route.ExpectedOrgID.String()),
			slog.String("intent_org_id", pi.OrgID.String()),
		)
		return true
	}
	return false
}

// WithCardVault wires the key that seals the card of a Capture Token webhook
// (SHOP_CARD_TOKEN_ENC_KEY, spec 73 §3.3). Without it such a webhook that
// matches a card request answers 503 and the provider redelivers it.
func (h *Handler) WithCardVault(v *shopsub.CardVault) *Handler {
	h.cardVault = v
	return h
}

// applyCardSavedTx attaches the card of a Capture Token webhook to the
// subscription that asked for it (spec 73 §4.4). The card request is matched
// by the webhook's order_id AND the organization of the configuration that
// verified it: only the per-config route can attach a card, never the legacy
// one, and another organization's integration never reaches this one's
// subscriptions. No payment intent is read or written.
func (h *Handler) applyCardSavedTx(ctx context.Context, tx pgx.Tx, plan applyPlan) (ApplyResult, error) {
	route, ev := plan.route, plan.route.Event
	res := ApplyResult{EventType: plan.req.EventType, ProviderPaymentID: plan.req.ProviderPaymentID}
	if ev == nil || ev.Card == nil || route.ExpectedOrgID == nil || route.ConfigID == nil {
		res.Outcome, res.Reason = ApplyNotOurs, "not an arena payment"
		return res, nil
	}
	q := gen.New(tx)
	cfg, err := q.GetPaymentProviderConfigByID(ctx, *route.ConfigID, *route.ExpectedOrgID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (cfg.DeletedAt != nil || !strings.EqualFold(cfg.Provider, shopsub.CardProvider))) {
		res.Outcome, res.Reason = ApplyNotOurs, "not an arena payment"
		return res, nil
	}
	if err != nil {
		return ApplyResult{}, applyErr(http.StatusInternalServerError, "webhook.lookup_failed", "failed to read the payment configuration", webhookOutcomeError)
	}
	outcome, err := shopsub.AttachCapturedCardTx(ctx, tx, h.cardVault, shopsub.CapturedCard{
		OrgID: *route.ExpectedOrgID, ConfigID: cfg.ID, ConfigLive: strings.EqualFold(cfg.Mode, "live"),
		RequestRef: ev.ProviderPaymentID, Card: *ev.Card,
	})
	if errors.Is(err, shopsub.ErrCardVaultDisabled) {
		h.logger.Error("webhook: a saved card arrived but SHOP_CARD_TOKEN_ENC_KEY is not configured; the provider will redeliver")
		return ApplyResult{}, applyErr(http.StatusServiceUnavailable, "webhook.card_vault_unavailable", "saved cards cannot be stored right now", webhookOutcomeError)
	}
	if err != nil {
		h.logger.Error("webhook: attaching a saved card failed", slog.String("error", err.Error()))
		return ApplyResult{}, applyErr(http.StatusInternalServerError, "webhook.card_save_failed", "failed to save the card", webhookOutcomeError)
	}
	switch outcome {
	case shopsub.CaptureAttached:
		res.Outcome = ApplyProcessed
	case shopsub.CaptureNotOurs:
		res.Outcome, res.Reason = ApplyNotOurs, "not an arena payment"
	default:
		res.Outcome, res.Reason = ApplyIgnored, "card request already closed"
	}
	return res, nil
}
