package ordering

import (
	"context"
	"math/rand"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

func sum(v []int64) int64 {
	var s int64
	for _, x := range v {
		s += x
	}
	return s
}

func TestSplitMoney_LimitedCodeStaysOnItsLines(t *testing.T) {
	// 100 % off the first category, 5 % charge on the rest.
	d, c := SplitMoney([]int64{90000, 125000}, []bool{true, false}, 90000, 6250)
	if !slices.Equal(d, []int64{90000, 0}) || !slices.Equal(c, []int64{0, 6250}) {
		t.Fatalf("discounts %v charges %v", d, c)
	}
	// A partial discount: the charge follows what is left of each line.
	d, c = SplitMoney([]int64{1000, 1000, 1000}, []bool{true, true, false}, 1001, 200)
	if !slices.Equal(d, []int64{501, 500, 0}) || !slices.Equal(c, []int64{50, 50, 100}) {
		t.Fatalf("discounts %v charges %v", d, c)
	}
}

func TestSplitMoney_WholeCartKeepsItsSplit(t *testing.T) {
	prices := []int64{700, 1300, 0, 999}
	for _, eligible := range [][]bool{nil, {true, true, true, true}} {
		d, c := SplitMoney(prices, eligible, 333, 77)
		if !slices.Equal(d, prorate(333, prices)) || !slices.Equal(c, prorate(77, prices)) {
			t.Fatalf("discounts %v charges %v", d, c)
		}
	}
	// More discount than its lines are worth: no line may fall below zero.
	if d, _ := SplitMoney(prices, []bool{true, false, false, false}, 800, 0); !slices.Equal(d, prorate(800, prices)) {
		t.Fatalf("discounts %v", d)
	}
}

func TestSplitMoney_AlwaysExact(t *testing.T) {
	r := rand.New(rand.NewSource(1)) //nolint:gosec // a repeatable test
	for range 5000 {
		n := 1 + r.Intn(8)
		prices, eligible := make([]int64, n), make([]bool, n)
		var limit int64
		for i := range prices {
			prices[i], eligible[i] = int64(r.Intn(5000)), r.Intn(2) == 0
			if eligible[i] {
				limit += prices[i]
			}
		}
		if limit == 0 {
			continue
		}
		discount := r.Int63n(limit + 1)
		charge := r.Int63n(sum(prices) - discount + 1)
		d, c := SplitMoney(prices, eligible, discount, charge)
		if sum(d) != discount || sum(c) != charge {
			t.Fatalf("%v %v %d %d: %v %v", prices, eligible, discount, charge, d, c)
		}
		for i := range prices {
			if d[i] < 0 || c[i] < 0 || d[i] > prices[i] || (!eligible[i] && d[i] != 0) {
				t.Fatalf("%v %v %d %d: %v %v", prices, eligible, discount, charge, d, c)
			}
		}
	}
}

// An order taken up again without a new calculation keeps the split its lines
// already have, even when the code was edited since.
func TestUpdateOrderFromCheckout_KeepsOrRecalculatesTheSplit(t *testing.T) {
	early, full := uuid.New(), uuid.New()
	code := uuid.New()
	setup := func() (*updateFake, uuid.UUID) {
		f, _ := storeWithGACart(t)
		f.checkout.PromoCodeID = &code
		f.promo = &gen.PromoCodeRow{ID: code, AppliesToTierIDs: []string{early.String()}}
		f.gaItems = []gen.ReservationGAItemRow{
			{TierID: early, Quantity: 1, UnitPrice: 2000}, {TierID: full, Quantity: 2, UnitPrice: 2000},
		}
		id := uuid.New()
		f.orders[id] = gen.OrderRow{ID: id, OrgID: f.checkout.OrgID, Status: StatusPendingPayment}
		return &updateFake{fakeStore: f, stored: []gen.OrderItemRow{
			{TierID: early, UnitPrice: 2000, Discount: 200, Charge: 59},
			{TierID: full, UnitPrice: 2000, Discount: 200, Charge: 58},
			{TierID: full, UnitPrice: 2000, Discount: 200, Charge: 58},
		}}, id
	}
	run := func(u *updateFake, id uuid.UUID, repriced bool) []int64 {
		t.Helper()
		res, err := UpdateOrderFromCheckout(context.Background(), u, UpdateInput{
			OrderID: id, OrgID: u.checkout.OrgID, Repriced: repriced,
			CreateInput: CreateInput{CheckoutSessionID: u.checkout.ID},
		})
		if err != nil {
			t.Fatal(err)
		}
		var out []int64
		var total int64
		for _, it := range res.Items {
			out = append(out, it.Discount)
			total += it.Total
		}
		if total != res.Order.Total {
			t.Fatalf("lines %d, order %d", total, res.Order.Total)
		}
		return out
	}
	u, id := setup()
	if got := run(u, id, false); !slices.Equal(got, []int64{200, 200, 200}) {
		t.Fatalf("kept split = %v", got)
	}
	u, id = setup()
	if got := run(u, id, true); !slices.Equal(got, []int64{600, 0, 0}) {
		t.Fatalf("new split = %v", got)
	}
	// Another cart than the stored one is calculated again.
	u, id = setup()
	u.stored = u.stored[:2]
	if got := run(u, id, false); !slices.Equal(got, []int64{600, 0, 0}) {
		t.Fatalf("changed cart split = %v", got)
	}
}
