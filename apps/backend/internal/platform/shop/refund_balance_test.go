package shop

import "testing"

func TestShopRefundBalance(t *testing.T) {
	tests := []struct {
		name        string
		orderLive   int64
		paymentLive int64
		want        int64
	}{
		{name: "ticket refund leaves the product balance available", paymentLive: 5000, want: 500},
		{name: "pending product refund reserves its amount", orderLive: 150, paymentLive: 3000, want: 350},
		{name: "payment balance can be lower than the product balance", paymentLive: 5200, want: 300},
		{name: "nothing left on the payment", paymentLive: 5500, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := shopRefundBalance(500, tt.orderLive, 5500, tt.paymentLive)
			if got != tt.want {
				t.Fatalf("balance = %d, want %d", got, tt.want)
			}
		})
	}
}
