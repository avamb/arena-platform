package flitt

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

func TestReadPaymentPage(t *testing.T) {
	for status, want := range map[string]payments.PaymentPageState{
		StatusApproved: payments.PaymentPagePaid, StatusExpired: payments.PaymentPageClosedUnpaid,
		StatusReversed: payments.PaymentPageClosedUnpaid, StatusDeclined: payments.PaymentPageOpen,
		StatusCreated: payments.PaymentPageOpen, StatusProcessing: payments.PaymentPageOpen,
		"new_status": "", "failure": "",
	} {
		t.Run(status, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var in struct {
					Request map[string]any `json:"request"`
				}
				_ = json.NewDecoder(r.Body).Decode(&in)
				if r.URL.Path != "/status/order_id" || in.Request["order_id"] != "order-1" || in.Request["signature"] == nil {
					t.Errorf("request %s %v", r.URL.Path, in.Request)
				}
				if status == "failure" {
					_, _ = fmt.Fprint(w, `{"response":{"response_status":"failure","error_code":1018,"error_message":"Order not found"}}`)
					return
				}
				_, _ = fmt.Fprintf(w, `{"response":{"response_status":"success","order_status":%q}}`, status)
			}))
			defer srv.Close()
			got, err := New(Config{MerchantID: "1", PaymentKey: "k", BaseURL: srv.URL}).ReadPaymentPage(t.Context(), "order-1")
			if got.State != want || (err != nil) != (want == "") {
				t.Fatalf("= %+v, %v; want %q", got, err, want)
			}
		})
	}
}
