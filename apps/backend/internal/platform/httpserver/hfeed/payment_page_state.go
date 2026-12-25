// payment_page_state.go — may the buyer still pay on a payment page of this
// checkout?
package hfeed

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// paymentPage is what arena knows about one provider page of a checkout,
// without asking the provider.
type paymentPage struct {
	// payable: the page may be offered to the buyer. It has not ended, arena
	// has not asked the provider to close it, and it asks for what the
	// checkout costs now.
	payable bool
	// ended: the page's time is over, so a cancel need not wait for it.
	ended bool
}

// paymentPages reads the pages of a checkout by payment intent.
//
// A page ends at page_expires_at. Without one it was opened to end the payment
// grace before the hold it is for (hostedPaymentInput.pageExpiry): it is
// offered until then, and not after POST .../recover gave the checkout a newer
// hold. In the grace itself a payment may still be on its way, so such a page
// does not count as ended.
func (h *Handler) paymentPages(ctx context.Context, checkoutSessionID uuid.UUID) (map[uuid.UUID]paymentPage, error) {
	rows, err := h.checkoutQueries.DB().Query(ctx, `
		SELECT p.id,
		       p.live
		         AND NOT EXISTS (SELECT 1 FROM payment_link_cancellations c WHERE c.payment_intent_id = p.id)
		         AND (p.total IS NULL OR p.amount = p.total)
		         AND (p.cs_currency IS NULL OR upper(p.currency) = upper(p.cs_currency)),
		       COALESCE(NOT p.live AND (p.recovered OR p.page_expires_at + make_interval(secs => $2::float8) <= now()), false)
		  FROM (SELECT pi.id, pi.amount - pi.shop_amount AS amount, pi.currency::text AS currency, pi.page_expires_at,
		               cs.total, cs.currency::text AS cs_currency,
		               r.created_at > pi.created_at AS recovered,
		               COALESCE(pi.page_expires_at > now(), r.created_at <= pi.created_at
		                 AND r.expires_at - make_interval(secs => $2::float8) > now()) AS live
		          FROM payment_intents pi
		          JOIN checkout_sessions cs ON cs.id = pi.checkout_session_id
		          JOIN reservations r ON r.id = cs.reservation_id
		         WHERE cs.id = $1) p`, checkoutSessionID, h.paymentGrace.Seconds())
	if err != nil {
		return nil, fmt.Errorf("read the payment pages: %w", err)
	}
	defer rows.Close()
	out := map[uuid.UUID]paymentPage{}
	for rows.Next() {
		var id uuid.UUID
		var p paymentPage
		if err := rows.Scan(&id, &p.payable, &p.ended); err != nil {
			return nil, fmt.Errorf("scan a payment page: %w", err)
		}
		out[id] = p
	}
	return out, rows.Err()
}
