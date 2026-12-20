// payment_attempts.go — the record of every payment attempt a provider
// reports (payment_attempt_outcomes, migration 0259): a declined card with
// its reason, and the paid attempt with its method. It only feeds the sales
// funnel. Nothing here decides a payment: the state machine runs first, every
// write is best effort and outside any money transaction, and a failure is
// only logged.
package hcheckout

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

// attemptRecordTimeout bounds the write, so a slow database cannot hold the
// provider's answer back.
const attemptRecordTimeout = 3 * time.Second

// paidAttemptKey is the dedup key of a paid attempt. A payment intent is paid
// once, whether its webhook or a read-back says so first.
const paidAttemptKey = "paid"

// PolledDeclineStore writes a decline read back from the provider
// (gen.Queries).
type PolledDeclineStore interface {
	RecordPolledDeclineOutcome(ctx context.Context, p gen.PaymentAttemptOutcomeParams) error
}

// RecordPolledDecline records the last decline a provider answered to a
// status question about the payment. Asking again about the same decline
// writes nothing. Organization and provider are those of the payment's own
// row, which the caller has read.
func RecordPolledDecline(ctx context.Context, store PolledDeclineStore, paymentIntentID, orgID uuid.UUID, provider string, at *payments.PaymentAttempt) error {
	if at == nil || at.Outcome != payments.PaymentAttemptDeclined {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, attemptRecordTimeout)
	defer cancel()
	p := attemptParams(paymentIntentID, orgID, provider, at)
	p.DedupKey = "status:" + at.DeclineCode + ":" + at.Method
	return store.RecordPolledDeclineOutcome(ctx, p)
}

// recordPaymentAttempt records the attempt of a verified event. body is the
// delivery as received: a redelivery is byte-identical, so its hash tells a
// repeated notification from another attempt. The payment is looked up and
// checked against the route exactly as planProviderEvent does; an event of
// another organization or provider records nothing.
//
// Call it outside any transaction; for a paid event, after the commit.
func (h *Handler) recordPaymentAttempt(ctx context.Context, route WebhookRoute, body []byte) {
	ev := route.Event
	if ev == nil || ev.Attempt == nil || ev.ProviderPaymentID == "" || route.ExpectedOrgID == nil || h.paymentIntentQueries == nil {
		return
	}
	// The payment is already decided: a client that hung up must not lose the
	// record.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), attemptRecordTimeout)
	defer cancel()

	pi, err := h.paymentIntentQueries.GetPaymentIntentByProviderID(ctx, ev.ProviderPaymentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return
	}
	if err == nil {
		if h.intentOutsideRoute(route, ev.ProviderPaymentID, pi) {
			return
		}
		p := attemptParams(pi.ID, pi.OrgID, pi.Provider, ev.Attempt)
		p.Source = gen.PaymentAttemptSourceWebhook
		if route.readBack {
			p.Source = gen.PaymentAttemptSourceStatus
		}
		if ev.Attempt.Outcome == payments.PaymentAttemptPaid {
			p.DedupKey = paidAttemptKey
		} else {
			sum := sha256.Sum256(body)
			p.DedupKey = hex.EncodeToString(sum[:])
		}
		err = h.paymentIntentQueries.RecordPaymentAttemptOutcome(ctx, p)
	}
	if err != nil {
		h.logger.Warn("webhook: recording the payment attempt failed (the payment is not affected)",
			slog.String("provider_payment_id", ev.ProviderPaymentID),
			slog.String("outcome", string(ev.Attempt.Outcome)),
			slog.String("error", err.Error()),
		)
	}
}

func attemptParams(paymentIntentID, orgID uuid.UUID, provider string, at *payments.PaymentAttempt) gen.PaymentAttemptOutcomeParams {
	text := func(s string) *string {
		if s == "" {
			return nil
		}
		return &s
	}
	p := gen.PaymentAttemptOutcomeParams{
		PaymentIntentID: paymentIntentID,
		OrgID:           orgID,
		Provider:        provider,
		Outcome:         string(at.Outcome),
		DeclineCode:     text(at.DeclineCode),
		DeclineReason:   text(at.DeclineReason),
		Method:          text(at.Method),
		CardBrand:       text(at.CardBrand),
		ForeignCard:     at.ForeignCard,
		CardLast4:       text(at.CardLast4),
	}
	if at.Installments >= 1 && at.Installments <= 99 {
		n := int32(at.Installments)
		p.Installments = &n
	}
	return p
}
