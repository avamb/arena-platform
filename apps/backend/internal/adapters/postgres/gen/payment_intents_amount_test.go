package gen

import "testing"

func TestPaymentIntentRowTicketAmount(t *testing.T) {
	for _, tc := range []struct {
		name       string
		amount     int64
		shopAmount int64
		want       int64
	}{
		{name: "no shop amount", amount: 1250, want: 1250},
		{name: "shop amount", amount: 1850, shopAmount: 600, want: 1250},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := (PaymentIntentRow{Amount: tc.amount, ShopAmount: tc.shopAmount}).TicketAmount()
			if got != tc.want {
				t.Fatalf("TicketAmount() = %d, want %d", got, tc.want)
			}
		})
	}
}
