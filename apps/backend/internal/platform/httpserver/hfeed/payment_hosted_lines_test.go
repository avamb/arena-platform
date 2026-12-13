package hfeed

import (
	"slices"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

func TestHostedLinesUseDiscountedTicketsAndSeparateFee(t *testing.T) {
	items := []gen.ShopOrderItemRow{
		{ProductTitle: "Programme", Qty: 2, TotalMinor: 600},
		{ProductTitle: "Badge", Qty: 1, TotalMinor: 150},
	}
	// The ticket part has already had its 200 discount and 50 fee applied.
	lines, err := hostedLines(850, 750, 50, items)
	want := []payments.HostedCheckoutLine{
		{Name: "Tickets", Amount: 800},
		{Name: "Service fee", Amount: 50},
		{Name: "Programme", Amount: 600, Quantity: 2},
		{Name: "Badge", Amount: 150, Quantity: 1},
	}
	if err != nil || !slices.Equal(lines, want) || !payments.LinesMatch(lines, 1600) {
		t.Fatalf("lines = %+v, error = %v, want %+v", lines, err, want)
	}
	if _, err := hostedLines(850, 751, 50, items); err == nil {
		t.Fatal("an inconsistent product subtotal was accepted")
	}
}

func TestHostedLinesLeaveFreeProductsOffThePage(t *testing.T) {
	items := []gen.ShopOrderItemRow{
		{ProductTitle: "Gift", Qty: 1, TotalMinor: 0},
		{ProductTitle: "Programme", Qty: 2, TotalMinor: 600},
	}
	lines, err := hostedLines(500, 600, 0, items)
	want := []payments.HostedCheckoutLine{
		{Name: "Tickets", Amount: 500},
		{Name: "Programme", Amount: 600, Quantity: 2},
	}
	if err != nil || !slices.Equal(lines, want) || !payments.LinesMatch(lines, 1100) {
		t.Fatalf("lines = %+v, error = %v, want %+v", lines, err, want)
	}
}

func TestHostedLinesWithFreeTicketsAndPaidProducts(t *testing.T) {
	items := []gen.ShopOrderItemRow{{ProductTitle: "Programme", Qty: 2, TotalMinor: 600}}
	lines, err := hostedLines(0, 600, 0, items)
	if err != nil || len(lines) != 1 || lines[0].Name != "Programme" || lines[0].Quantity != 2 || !payments.LinesMatch(lines, 600) {
		t.Fatalf("lines = %+v, error = %v", lines, err)
	}
}
