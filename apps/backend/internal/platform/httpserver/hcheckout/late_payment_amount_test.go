package hcheckout

import (
	"errors"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

func TestValidateLatePaymentTicketAmount(t *testing.T) {
	cases := []struct {
		name       string
		amount     int64
		shopAmount int64
		wantErr    bool
	}{
		{name: "shop portion excluded", amount: 800, shopAmount: 200},
		{name: "ticket amount mismatch", amount: 801, shopAmount: 200, wantErr: true},
		{name: "no shop portion keeps full amount", amount: 1000},
		{name: "no shop portion mismatch", amount: 999, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pi := gen.PaymentIntentRow{Amount: 1000, ShopAmount: tc.shopAmount}
			err := validateLatePaymentTicketAmount(tc.amount, pi)
			if tc.wantErr {
				if !errors.Is(err, errLateAmountMismatch) {
					t.Fatalf("error = %v, want %v", err, errLateAmountMismatch)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
