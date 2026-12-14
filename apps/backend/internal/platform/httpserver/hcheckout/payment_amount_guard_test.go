package hcheckout

import (
	"context"
	"math"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

type payableTotalDB struct {
	gen.DBTX
	total int64
}

func (d payableTotalDB) QueryRow(_ context.Context, _ string, _ ...any) pgx.Row { return d }

func (d payableTotalDB) Scan(dest ...any) error {
	*dest[0].(*int64) = d.total
	return nil
}

func TestPayableTotalPartitionsAndChecksOverflow(t *testing.T) {
	tests := []struct {
		name        string
		tickets     int64
		products    int64
		wantFailure bool
	}{
		{"tickets only", 600, 0, false},
		{"tickets and products", 600, 700, false},
		{"free tickets and paid products", 0, 700, false},
		{"combined overflow", math.MaxInt64, 1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cs := gen.CheckoutSessionRow{Total: &tt.tickets}
			tickets, products, err := PayableTotal(t.Context(), payableTotalDB{total: tt.products}, cs)
			if (err != nil) != tt.wantFailure {
				t.Fatalf("PayableTotal error = %v", err)
			}
			if err == nil && (tickets != tt.tickets || products != tt.products) {
				t.Fatalf("totals = %d and %d, want %d and %d", tickets, products, tt.tickets, tt.products)
			}
		})
	}
}

func TestAmountGuardForCombinedCart(t *testing.T) {
	cases := []struct {
		name        string
		intent      gen.PaymentIntentRow
		wantRefusal bool
	}{
		{"both portions agree", gen.PaymentIntentRow{Amount: 1300, ShopAmount: 700}, false},
		{"amount covers only tickets", gen.PaymentIntentRow{Amount: 600}, true},
		{"amount agrees but product portion differs", gen.PaymentIntentRow{Amount: 1300, ShopAmount: 600}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if why := IntentAmountMismatch(tc.intent, 600, 700); (why != "") != tc.wantRefusal {
				t.Fatalf("mismatch = %q, want refusal %v", why, tc.wantRefusal)
			}
		})
	}
}

// PAY-14b review L-C: the core judges every module that owns its webhook
// normalization (Flitt, AllPay) the same way, and a paid event without an
// amount or a currency is never trusted with tickets.
func TestPaidAmountMismatch(t *testing.T) {
	cases := []struct {
		name         string
		evAmount     int64
		evCurrency   string
		wantMismatch bool
	}{
		{"agrees", 5245, "ILS", false},
		{"currency in another case agrees", 5245, "ils", false},
		{"other amount", 5000, "ILS", true},
		{"other currency", 5245, "EUR", true},
		{"no amount", 0, "ILS", true},
		{"no currency", 5245, "", true},
		{"blank currency", 5245, "  ", true},
		{"neither", 0, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := payments.NormalizedEvent{Kind: payments.EventPaymentSucceeded, AmountMinor: tc.evAmount, Currency: tc.evCurrency}
			if got := paidAmountMismatch(ev, 5245, "ILS"); (got != "") != tc.wantMismatch {
				t.Fatalf("paidAmountMismatch = %q; want mismatch %v", got, tc.wantMismatch)
			}
		})
	}
}
