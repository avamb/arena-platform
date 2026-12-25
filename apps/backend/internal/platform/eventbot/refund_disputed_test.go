package eventbot

import (
	"net/http"
	"strings"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

// A refund of a payment with a dispute at the buyer's bank
// (refund.payment_disputed): the create, the queue retry and the refund
// screen tell an open dispute from a lost one, in every bot language.
func TestRefundDisputedTexts(t *testing.T) {
	t.Parallel()
	b := ecTestBot(t)
	open := &APIError{Status: http.StatusConflict, Code: "refund.payment_disputed", Reason: "open"}
	lost := &APIError{Status: http.StatusConflict, Code: "refund.payment_disputed", Reason: "lost"}
	for _, c := range []struct {
		ae   *APIError
		want string
	}{{open, "bot.ref.err_disputed"}, {lost, "bot.ref.err_disputed_lost"}} {
		if got := b.refundErrorKey(c.ae); got != c.want {
			t.Errorf("create %s: %q; want %q", c.ae.Reason, got, c.want)
		}
		if got := b.queueRetryErrorKey(c.ae); got != c.want {
			t.Errorf("queue retry %s: %q; want %q", c.ae.Reason, got, c.want)
		}
	}

	reason := "payment_disputed"
	ticket := openapi.OrderRefundTicketOption{NotRefundableReason: &reason}
	if got := disputedOptionsKey(openapi.OrderRefundOptions{PaymentLeft: 5000, Tickets: []openapi.OrderRefundTicketOption{ticket}}); got != "bot.ref.err_disputed" {
		t.Errorf("options with money left: %q; want bot.ref.err_disputed", got)
	}
	if got := disputedOptionsKey(openapi.OrderRefundOptions{PaymentLeft: 0, Tickets: []openapi.OrderRefundTicketOption{ticket}}); got != "bot.ref.err_disputed_lost" {
		t.Errorf("options with nothing left: %q; want bot.ref.err_disputed_lost", got)
	}
	if got := disputedOptionsKey(openapi.OrderRefundOptions{PaymentLeft: 5000, Tickets: []openapi.OrderRefundTicketOption{{}}}); got != "" {
		t.Errorf("options without a dispute: %q; want none", got)
	}

	for _, loc := range []string{"en", "ru", "es", "uk"} {
		for _, key := range []string{"bot.ref.err_disputed", "bot.ref.err_disputed_lost"} {
			if text := b.texts.T(loc, key, nil); text == "" || text == key || strings.Contains(text, "<no value>") {
				t.Errorf("%s %s: %q", loc, key, text)
			}
		}
	}
	if got := b.texts.T("ru", "bot.ref.err_disputed", nil); !strings.Contains(got, "покупатель получит их дважды") {
		t.Errorf("ru open text: %q", got)
	}
}
