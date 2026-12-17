package shopsub

// subscribe.go — subscribing with the first payment (spec 73 §8.1, stage S2).
//
// One request of the storefront ("subscribe and pay") creates the
// subscription in pending_payment, its first cycle and the cycle's link
// attempt in ONE transaction, keyed by the storefront's Idempotency-Key, and
// only then asks the provider for the page (card form only). The same key
// with the same request answers the same subscription and the same page — a
// page whose answer was lost is asked for again under the same reference,
// never a second time under a new one. The first cycle is paid through the
// ordinary payment webhook (settle_first.go); the card is saved afterwards by
// the shop_subscription.capture_card job (card_job.go).
//
// Nothing here charges a saved card: the token charge comes with stage S4.

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// SubscribeInput is one "subscribe and pay" of the storefront.
type SubscribeInput struct {
	Start StartInput
	// ReturnURL is where the buyer comes back after the payment page; the
	// caller already checked it against the allowed origins ("" uses the
	// starter's default).
	ReturnURL string
}

// SubscribeResult is the subscription, its first cycle and the payment page.
type SubscribeResult struct {
	Subscription gen.ShopSubscriptionRow
	Cycle        gen.ShopSubscriptionCycleRow
	// Link is the first cycle's payment link. Its URL is empty while the
	// page is being created (the same request retried asks again) and once
	// the cycle is paid.
	Link PayLink
	// Paid: the first cycle is already paid (a replay after the payment).
	Paid bool
	// Replayed: the request repeated an earlier one with the same key.
	Replayed bool
}

// Subscribe creates the subscription and opens the payment page of its first
// cycle. A typed *Error is the HTTP answer. When the provider could not
// create the page the subscription exists and the result is returned TOGETHER
// with ErrPaymentPageUnavailable: the storefront retries with the same key.
func (s *Service) Subscribe(ctx context.Context, in SubscribeInput) (SubscribeResult, error) {
	ch, err := s.prepare(ctx, in.Start.OrgID)
	if err != nil {
		return SubscribeResult{}, err
	}
	if !s.o.Vault.Enabled() {
		// Without the card key no card is ever saved: the subscription is
		// paid by link every month (spec 73 §3.3).
		in.Start.PaymentMode = PaymentLink
	}
	if in.Start.Now.IsZero() {
		in.Start.Now = s.o.Now()
	}
	buyer := Actor{Type: ActorBuyer}
	var res SubscribeResult
	var slot linkSlot
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		started, err := Start(ctx, tx, in.Start)
		if err != nil {
			return err
		}
		res.Subscription, res.Cycle, res.Replayed = started.Subscription, started.Cycle, started.Replayed
		q := gen.New(tx)
		sub, err := lockSubscription(ctx, q, started.Subscription.ID, in.Start.OrgID)
		if err != nil {
			return err
		}
		res.Subscription = sub
		cycle, err := q.GetShopSubscriptionCycleForUpdate(ctx, started.Cycle.ID, sub.ID)
		if err != nil {
			return err
		}
		res.Cycle = cycle
		if started.Replayed {
			// A replay after the money arrived answers "paid", also while the
			// cycle waits in review (paid without stock, paid late): the buyer
			// paid, there is nothing to pay again.
			paid := cycle.State == CyclePaid || cycle.CreditedChargeID != nil
			if !paid {
				if paid, err = q.ShopSubscriptionCycleHasPaidCharge(ctx, cycle.ID); err != nil {
					return err
				}
			}
			if paid {
				res.Paid = true
				return nil
			}
		}
		// A new subscription refuses itself when its first cycle cannot be
		// paid (out of stock, ...): nothing is kept. A replay of one whose
		// first page is still being created takes the same slot again.
		slot, err = s.reserveLinkSlotTx(ctx, tx, sub, cycle, ch, buyer, !started.Replayed)
		return err
	})
	if err != nil {
		return SubscribeResult{}, err
	}
	if res.Paid {
		return res, nil
	}
	if slot.blocked != nil {
		return res, blockedError(slot.blocked)
	}
	link, err := s.openLink(ctx, slot, ch, in.ReturnURL, true, buyer)
	res.Link = link
	return res, err
}
