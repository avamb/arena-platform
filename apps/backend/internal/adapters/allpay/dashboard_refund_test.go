package allpay

import (
	"errors"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

func TestDashboardRefundID_RoundTrip(t *testing.T) {
	id := DashboardRefundID("6f1c0f6e-0000-4000-8000-000000000001", 2500, 5000)
	if id != "allpay-dash:6f1c0f6e-0000-4000-8000-000000000001:2500-5000" {
		t.Fatalf("id = %q", id)
	}
	order, from, to, ok := ParseDashboardRefundID(id)
	if !ok || order != "6f1c0f6e-0000-4000-8000-000000000001" || from != 2500 || to != 5000 {
		t.Fatalf("parse = %q %d %d %v", order, from, to, ok)
	}
	for _, bad := range []string{
		"", "o-1/8a1b", "allpay-dash:", "allpay-dash:o-1", "allpay-dash:o-1:", "allpay-dash::0-10",
		"allpay-dash:o-1:10-10", "allpay-dash:o-1:20-10", "allpay-dash:o-1:-5-10", "allpay-dash:o-1:x-10", "re_123",
	} {
		if _, _, _, ok := ParseDashboardRefundID(bad); ok {
			t.Errorf("ParseDashboardRefundID(%q) accepted", bad)
		}
	}
}

func TestRefundedTotal(t *testing.T) {
	cases := []struct {
		name     string
		answer   string
		refunded int64
		wantErr  error
	}{
		{"paid", `{"order_id":"o-1","status":1,"amount":100,"currency_display":"ILS","currency_payment":"ILS"}`, 0, nil},
		{"refunded in full", `{"order_id":"o-1","status":3,"amount":100,"currency_display":"ILS"}`, 10000, nil},
		{"refunded in part", `{"order_id":"o-1","status":4,"amount":100,"refunded":30.5,"currency_display":"ILS"}`, 3050, nil},
		{"discount", `{"order_id":"o-1","status":3,"amount":100,"discount":10,"currency_display":"ILS"}`, 9000, nil},
		{"part without a part", `{"order_id":"o-1","status":4,"amount":100,"currency_display":"ILS"}`, 0, ErrRefundedTotalUnclear},
		{"part that is everything", `{"order_id":"o-1","status":4,"amount":100,"refunded":100,"currency_display":"ILS"}`, 0, ErrRefundedTotalUnclear},
		{"no amount", `{"order_id":"o-1","status":3,"currency_display":"ILS"}`, 0, ErrRefundedTotalUnclear},
		{"charged elsewhere", `{"order_id":"o-1","status":3,"amount":100,"currency_display":"EUR","currency_payment":"ILS"}`, 0, ErrRefundedTotalUnclear},
		{"reserved", `{"order_id":"o-1","status":0,"preauth":"authorized","amount":100,"currency_display":"ILS"}`, 0, ErrRefundedTotalUnclear},
		{"unpaid", `{"order_id":"o-1","status":0,"amount":100,"currency_display":"ILS"}`, 0, ErrOrderNotPaid},
		{"unknown status", `{"order_id":"o-1","status":7,"amount":100,"currency_display":"ILS"}`, 0, ErrRefundedTotalUnclear},
		{"unknown order", `{"error_code":6,"error_msg":"Order not found"}`, 0, ErrOrderNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := newStubAllPay(t, "pp100", "KEY")
			stub.answer[methodPaymentStatus] = tc.answer
			got, err := newTestAdapter(stub, Config{}).RefundedTotal(t.Context(), "o-1")
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v; want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("RefundedTotal: %v", err)
			}
			if got.RefundedMinor != tc.refunded || got.Currency != "ILS" || got.OrderID != "o-1" {
				t.Fatalf("total = %+v; want refunded %d", got, tc.refunded)
			}
		})
	}
}

func TestRefundedTotal_Unreachable(t *testing.T) {
	stub := newStubAllPay(t, "pp100", "KEY")
	stub.server.Close()
	_, err := newTestAdapter(stub, Config{}).RefundedTotal(t.Context(), "o-1")
	if err == nil || errors.Is(err, ErrRefundedTotalUnclear) || errors.Is(err, ErrOrderNotFound) {
		t.Fatalf("an unreachable AllPay must be a failed read, got %v", err)
	}
}

// RefundStatus serves the dashboard ids the sweep mints from the order's
// refunded total; the sweep itself never sends a refund.
func TestRefundStatus_DashboardID(t *testing.T) {
	stub := newStubAllPay(t, "pp100", "KEY")
	stub.addOrder("o-dash", stubOrder{Status: StatusPaid, Amount: 10000, Refunded: 4000})
	a := newTestAdapter(stub, Config{})

	got, err := a.RefundStatus(t.Context(), DashboardRefundID("o-dash", 1000, 4000))
	if err != nil {
		t.Fatalf("RefundStatus: %v", err)
	}
	if got.Status != payments.RefundSucceeded || got.AmountMinor != 3000 || got.Currency != "ILS" ||
		got.ProviderChargeRef != "o-dash" || got.ProviderRefundID != DashboardRefundID("o-dash", 1000, 4000) {
		t.Fatalf("result = %+v", got)
	}
	// AllPay refunded more since: the step the id names still happened.
	if got, err := a.RefundStatus(t.Context(), DashboardRefundID("o-dash", 0, 2500)); err != nil || got.AmountMinor != 2500 {
		t.Fatalf("an id under the total = %+v, %v", got, err)
	}
	// An id above AllPay's total names a refund AllPay does not show.
	if _, err := a.RefundStatus(t.Context(), DashboardRefundID("o-dash", 4000, 5000)); !errors.Is(err, payments.ErrRefundNotFound) {
		t.Fatalf("an id over the total: err = %v; want ErrRefundNotFound", err)
	}
	if _, err := a.RefundStatus(t.Context(), DashboardRefundID("o-missing", 0, 100)); !errors.Is(err, payments.ErrRefundNotFound) {
		t.Fatalf("an unknown order: err = %v; want ErrRefundNotFound", err)
	}
	// Arena's own refund ids are never read back, and that is not a verdict.
	if _, err := a.RefundStatus(t.Context(), RefundID("o-dash", "8a1b")); err == nil || errors.Is(err, payments.ErrRefundNotFound) {
		t.Fatalf("an arena refund id: err = %v; want a plain error", err)
	}
	if n := stub.count(methodRefund); n != 0 {
		t.Fatalf("%d refund calls; the read-back must never send a refund", n)
	}
}

func TestRefundStatus_UnclearIsNotAVerdict(t *testing.T) {
	stub := newStubAllPay(t, "pp100", "KEY")
	stub.answer[methodPaymentStatus] = `{"order_id":"o-1","status":4,"amount":100,"currency_display":"ILS"}`
	_, err := newTestAdapter(stub, Config{}).RefundStatus(t.Context(), DashboardRefundID("o-1", 0, 100))
	if err == nil || errors.Is(err, payments.ErrRefundNotFound) {
		t.Fatalf("err = %v; an unclear answer is a failed read, not 'no such refund'", err)
	}
}

// Only codes Refund raises before its refund call may say "nothing was sent".
func TestNotSentRefundCodes(t *testing.T) {
	got := map[string]bool{}
	for _, c := range NotSentRefundCodes() {
		got[c] = true
	}
	if !got[RefundCodeUnexplained] || !got[RefundCodeKnowsLess] || len(got) != 7 {
		t.Fatalf("codes = %v", NotSentRefundCodes())
	}
	if got[RefundCodeAPIRefused] || got[RefundCodeProcessorRefused] {
		t.Fatal("a refusal in AllPay's answer to a sent call is not a not-sent code")
	}
}
