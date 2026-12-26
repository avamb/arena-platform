package flitt

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

func TestLookupHostedPayment(t *testing.T) {
	ok := func(fields string) string {
		return `{"response":{"response_status":"success","order_id":"o-1",` + fields + `}}`
	}
	for _, tc := range []struct {
		name, body string
		status     int
		want       payments.HostedPaymentState
		kind       payments.EventKind
		wantErr    bool
	}{
		{name: "created", body: ok(`"order_status":"created"`), want: payments.HostedPaymentUnpaid},
		{name: "declined", body: ok(`"order_status":"declined"`), want: payments.HostedPaymentUnpaid},
		{name: "expired", body: ok(`"order_status":"expired"`), want: payments.HostedPaymentUnpaid},
		{name: "reversed", body: ok(`"order_status":"reversed"`), want: payments.HostedPaymentUnpaid},
		{name: "processing", body: ok(`"order_status":"processing"`), want: payments.HostedPaymentPending},
		{name: "approved", body: ok(`"order_status":"approved","amount":"5000","currency":"EUR","payment_id":77`), want: payments.HostedPaymentSettled, kind: payments.EventPaymentSucceeded},
		{name: "approved, part reversed", body: ok(`"order_status":"approved","amount":"5000","currency":"EUR","reversal_amount":"100"`), want: payments.HostedPaymentSettled, kind: payments.EventPaymentManualReview},
		{name: "approved without an amount", body: ok(`"order_status":"approved"`), want: payments.HostedPaymentPending},
		{name: "unknown status", body: ok(`"order_status":"new"`), wantErr: true},
		{name: "another order", body: `{"response":{"response_status":"success","order_id":"o-2","order_status":"created"}}`, wantErr: true},
		{name: "not found", body: `{"response":{"response_status":"failure","error_code":1018,"error_message":"Order not found"}}`, wantErr: true},
		{name: "outage", body: `{}`, status: http.StatusBadGateway, wantErr: true},
		{name: "not JSON", body: `<html>`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
				_, _ = fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			got, err := New(Config{MerchantID: "1", PaymentKey: "k", BaseURL: srv.URL}).LookupHostedPayment(t.Context(), "o-1")
			if (err != nil) != tc.wantErr || (err == nil && got.State != tc.want) {
				t.Fatalf("= %+v, %v", got, err)
			}
			if ev := got.Event; ev.Kind != tc.kind || (tc.kind != "" && (ev.ProviderPaymentID != "o-1" || ev.AmountMinor != 5000 || ev.Currency != "EUR")) {
				t.Fatalf("event = %+v", ev)
			}
		})
	}
}
