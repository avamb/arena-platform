package stripe

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

func TestReadPaymentPage(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		want       payments.PaymentPageState
	}{
		{"paid", `{"id":"cs_1","status":"complete","payment_status":"paid","amount_total":5000,"currency":"eur","payment_intent":{"id":"pi_1","status":"succeeded"}}`, 200, payments.PaymentPagePaid},
		{"complete, money on its way", `{"id":"cs_1","status":"complete","payment_status":"unpaid","payment_intent":{"id":"pi_1","status":"processing"}}`, 200, payments.PaymentPageOpen},
		{"open", `{"id":"cs_1","status":"open","payment_status":"unpaid"}`, 200, payments.PaymentPageOpen},
		{"expired", `{"id":"cs_1","status":"expired","payment_status":"unpaid"}`, 200, payments.PaymentPageClosedUnpaid},
		{"nothing to pay", `{"id":"cs_1","status":"complete","payment_status":"no_payment_required"}`, 200, payments.PaymentPageClosedUnpaid},
		{"another account", `{"error":{"code":"resource_missing","message":"No such checkout.session"}}`, 404, ""},
		{"outage", `{}`, 500, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			got, err := New(Config{SecretKey: "sk_test", BaseURL: srv.URL}).ReadPaymentPage(t.Context(), "cs_1")
			if tc.name == "paid" && (got.ChargeRef != "pi_1" || got.AmountMinor != 5000 || got.Currency != "EUR") {
				t.Fatalf("paid page = %+v", got)
			}
			if got.State != tc.want || (err != nil) != (tc.want == "") {
				t.Fatalf("= %+v, %v; want %q", got, err, tc.want)
			}
		})
	}
	if _, err := New(Config{SecretKey: "sk_test"}).ReadPaymentPage(t.Context(), "pi_1"); !errors.Is(err, payments.ErrNotAPaymentPage) {
		t.Fatalf("a pi_ id: %v", err)
	}
}
