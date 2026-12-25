package refunds

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStaticTicketAmountUses(t *testing.T) {
	forbidden := []struct {
		file string
		text string
	}{
		{"settle.go", "r.Amount >= pay.Amount"},
		{"drive.go", "updated.Amount < pay.Amount"},
		{"options.go", "pay.Amount-taken"},
		{"dashboard.go", "total >= pay.Amount"},
		{"dashboard.go", "left := pay.TicketAmount()"},
		{"create.go", "batchTotal != pay.Amount"},
	}
	for _, tc := range forbidden {
		data, err := os.ReadFile(tc.file)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), tc.text) {
			t.Errorf("ticket amount read regressed in %s: %s", tc.file, tc.text)
		}
	}

	hcheckout := filepath.Join("..", "httpserver", "hcheckout", "refunds.go")
	data, err := os.ReadFile(hcheckout)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "refund.Amount < pi.Amount") {
		t.Error("refundNeedsManualReview must compare against pi.TicketAmount()")
	}
	if strings.Contains(string(data), "updated.Amount < pay.Amount") {
		t.Error("partial refund review must compare against the ticket allocation")
	}
	if strings.Contains(string(data), "updated.Amount < pi.Amount") {
		t.Error("inbound refund review must compare against the ticket allocation")
	}
	shopUnattributed, err := os.ReadFile("unattributed.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(shopUnattributed), "r.shop_order_id IS NULL") {
		t.Error("shop refunds must be excluded from ticket refund attribution")
	}

	// These amount reads are deliberately retained: each enforces or reports
	// the whole payment total, not the ticket allocation.
	exceptions := []struct {
		file, text, reason string
	}{
		{"create.go", "pay.Amount-paymentTaken", "aggregate refund ceiling covers tickets and products"},
		{"create.go", "pay.TicketAmount()-ticketTaken", "a ticket batch uses the remaining ticket allocation"},
		{"create.go", "pay.ShopAmount != 0 || paymentTaken != 0 || batchTotal != pay.TicketAmount()", "a whole-only provider requires an untouched charge for tickets alone"},
		{"dashboard.go", "left := pay.Amount - taken", "a dashboard refund spends the whole payment's provider budget"},
		{"dashboard.go", "AND shop_order_id IS NULL", "ticket refunds alone decide a full ticket refund"},
		{"options.go", "SUM(amount) FILTER (WHERE shop_order_id IS NULL)", "shop refunds spend the shop part, not the tickets' budget"},
		{"settle.go", "return nil, nil // a shop-order refund returns goods money and covers no ticket", "a shop-order refund covers no ticket"},
		{"drive.go", "PaymentAmountMinor:  pay.Amount", "the provider receives the original whole charge for its payment-level refund budget"},
		{"drive.go", "payUsed+cur.Amount > pay.Amount", "provider acceptance cannot exceed the whole payment"},
		{"resolve.go", "live <= pay.Amount", "provider reconciliation checks the whole payment total"},
		{"resolve.go", "live > pay.Amount", "provider reconciliation checks the whole payment total"},
		{filepath.Join("..", "httpserver", "hcheckout", "refunds.go"), "remaining = pi.Amount - existingSum", "generic refund endpoint retains the whole-payment ceiling"},
		{filepath.Join("..", "httpserver", "hcheckout", "refunds.go"), "totalNonFailed > pi.Amount", "generic approval path retains the whole-payment ceiling"},
		{filepath.Join("..", "httpserver", "hcheckout", "payment_intents.go"), "Amount:            pi.Amount", "payment-intent API reports the actual whole charge"},
		{filepath.Join("..", "httpserver", "hcheckout", "payment_apply.go"), "paidAmountMismatch(*route.Event, pi.Amount, pi.Currency)", "provider event must match the whole charge"},
		{filepath.Join("..", "httpserver", "htickets", "cancel.go"), "already+amount > intent.Amount", "automatic ticket refund is capped by all refunds on the payment"},
		{filepath.Join("..", "httpserver", "horders", "detail.go"), "\"amount\":              pi.Amount", "order details report the whole charge"},
	}
	for _, tc := range exceptions {
		data, err := os.ReadFile(tc.file)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), tc.text) {
			t.Errorf("documented whole-payment exception changed in %s (%s): %s", tc.file, tc.reason, tc.text)
		}
	}
}
