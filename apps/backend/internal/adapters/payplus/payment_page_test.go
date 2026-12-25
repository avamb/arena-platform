package payplus

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

func TestReadPaymentPage(t *testing.T) {
	const ok = `{"results":{"status":"success","code":0},"data":`
	for _, tc := range []struct {
		name, body string
		status     int
		want       payments.PaymentPageState
	}{
		{"paid after a declined card", ok + `[{"transaction":{"uid":"a","status_code":"101"}},{"transaction":{"uid":"b","status_code":"000"}}]}`, 200, payments.PaymentPagePaid},
		{"declined only", ok + `{"transaction":{"uid":"a","status_code":"101"}}}`, 200, payments.PaymentPageOpen},
		{"cancelled charge", ok + `{"transaction":{"uid":"a","status_code":"000","transaction_is_cancelled":true}}}`, 200, payments.PaymentPageOpen},
		{"nothing", ok + `[]}`, 200, payments.PaymentPageNoPayment},
		{"not found", `{"results":{"status":"error","code":1,"description":"transaction not found"}}`, 200, payments.PaymentPageNoPayment},
		{"keys refused", `{"message":"MISSING API_KEY"}`, 422, ""},
		{"outage", `{}`, 502, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			got, err := New(Config{APIKey: "k", SecretKey: "s", BaseURL: srv.URL}).ReadPaymentPage(t.Context(), "page-1")
			if got.State != tc.want || (err != nil) != (tc.want == "") {
				t.Fatalf("= %+v, %v; want %q", got, err, tc.want)
			}
		})
	}
}
