package payplus

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

func TestLookupHostedPayment(t *testing.T) {
	const ok = `{"results":{"status":"success","code":0},"data":`
	const charge = `{"transaction_type":"Charge","transaction":{"uid":"b","status_code":"000","amount":50,"currency":"ILS"}}`
	for _, tc := range []struct {
		name, body string
		status     int
		want       payments.HostedPaymentState
		kind       payments.EventKind
		wantErr    bool
		notFound   bool
	}{
		{name: "paid after a declined card", body: ok + `[{"transaction":{"uid":"a","status_code":"101"}},` + charge + `]}`, want: payments.HostedPaymentSettled, kind: payments.EventPaymentSucceeded},
		{name: "paid and returned", body: ok + `[` + charge + `,{"transaction_type":"Refund","transaction":{"uid":"r","status_code":"000","amount":50}}]}`, want: payments.HostedPaymentSettled, kind: payments.EventPaymentManualReview},
		{name: "paid without an amount", body: ok + `{"transaction":{"uid":"a","status_code":"000"}}}`, want: payments.HostedPaymentPending},
		{name: "reserved only", body: ok + `{"transaction_type":"Approval","transaction":{"uid":"a","status_code":"000","amount":50,"currency":"ILS"}}}`, want: payments.HostedPaymentPending},
		{name: "declined only", body: ok + `{"transaction":{"uid":"a","status_code":"101"}}}`, want: payments.HostedPaymentUnpaid},
		{name: "nothing", body: ok + `[]}`, want: payments.HostedPaymentUnpaid, notFound: true},
		{name: "not found", body: `{"results":{"status":"error","code":1,"description":"payment request not found"}}`, want: payments.HostedPaymentUnpaid, notFound: true},
		{name: "unreadable data", body: ok + `{"items":[{"id":1}]}}`, wantErr: true},
		{name: "no data", body: `{}`, wantErr: true},
		{name: "keys refused", body: `{"message":"MISSING API_KEY"}`, status: 422, wantErr: true},
		{name: "outage", body: `{}`, status: 502, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			got, err := New(Config{APIKey: "k", SecretKey: "s", BaseURL: srv.URL}).LookupHostedPayment(t.Context(), "page-1")
			if (err != nil) != tc.wantErr || (err == nil && got.State != tc.want) || got.NotFound != tc.notFound {
				t.Fatalf("= %+v, %v", got, err)
			}
			if ev := got.Event; ev.Kind != tc.kind || (tc.kind != "" && (ev.ProviderPaymentID != "page-1" || ev.ProviderChargeRef != "b" || ev.AmountMinor != 5000)) {
				t.Fatalf("event = %+v", ev)
			}
		})
	}
}
