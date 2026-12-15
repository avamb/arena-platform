package shop

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// fakeRestock mimics RestockRefundedShopOrder: sold is what the order's
// 'sale' moves took per variant; done is the refund-once unique key.
type fakeRestock struct {
	sold    map[uuid.UUID]int32
	done    map[uuid.UUID]bool
	stock   map[uuid.UUID]int32
	calls   []string
	lockErr error
}

func (f *fakeRestock) LockShopOrderVariants(context.Context, uuid.UUID) error {
	f.calls = append(f.calls, "lock")
	return f.lockErr
}

func (f *fakeRestock) RestockRefundedShopOrder(_ context.Context, _, _ uuid.UUID) ([]gen.ShopRestockMove, error) {
	f.calls = append(f.calls, "restock")
	var out []gen.ShopRestockMove
	for v, qty := range f.sold {
		if f.done[v] {
			continue
		}
		f.done[v] = true
		f.stock[v] += qty
		out = append(out, gen.ShopRestockMove{VariantID: v, Qty: qty})
	}
	return out, nil
}

func newFakeRestock(sold map[uuid.UUID]int32) *fakeRestock {
	return &fakeRestock{sold: sold, done: map[uuid.UUID]bool{}, stock: map[uuid.UUID]int32{}}
}

func refundedOrder() gen.ShopOrderRow {
	return gen.ShopOrderRow{ID: uuid.New(), OrgID: uuid.New(), Status: StatusRefunded,
		DeliveryKind: DeliveryPickup, Source: "web"}
}

func TestRestockRefunded_FullRefundRestocksOnce(t *testing.T) {
	v1, v2 := uuid.New(), uuid.New()
	f := newFakeRestock(map[uuid.UUID]int32{v1: 2, v2: 1})
	s := New(nil, nil)
	o := refundedOrder()
	if err := s.restockRefundedTx(context.Background(), f, o); err != nil {
		t.Fatal(err)
	}
	if f.stock[v1] != 2 || f.stock[v2] != 1 {
		t.Fatalf("stock after restock = %v, want v1=2 v2=1", f.stock)
	}
	if len(f.calls) != 2 || f.calls[0] != "lock" || f.calls[1] != "restock" {
		t.Fatalf("calls = %v, want lock then restock", f.calls)
	}
	// A replay of the same refund (webhook redelivery, sweep repair).
	if err := s.restockRefundedTx(context.Background(), f, o); err != nil {
		t.Fatal(err)
	}
	if f.stock[v1] != 2 || f.stock[v2] != 1 {
		t.Fatalf("stock after replay = %v, want unchanged", f.stock)
	}
}

func TestRestockRefunded_NothingWhenNotDue(t *testing.T) {
	now := time.Now()
	handed := StepHandedOver
	delivered := StepDelivered
	failed := StepFailed
	cases := map[string]func(o *gen.ShopOrderRow){
		"partially refunded":   func(o *gen.ShopOrderRow) { o.Status = StatusPartiallyRefunded },
		"paid":                 func(o *gen.ShopOrderRow) { o.Status = StatusPaid },
		"manual review":        func(o *gen.ShopOrderRow) { o.Status = StatusManualReview },
		"pickup handed over":   func(o *gen.ShopOrderRow) { o.FulfillmentStep = &handed },
		"courier delivered":    func(o *gen.ShopOrderRow) { o.DeliveryKind = DeliveryShipping; o.FulfillmentStep = &delivered },
		"shipped before steps": func(o *gen.ShopOrderRow) { o.DeliveryKind = DeliveryShipping; o.ShippedAt = &now },
		"failed after shipping": func(o *gen.ShopOrderRow) {
			o.DeliveryKind = DeliveryShipping
			o.FulfillmentStep = &failed
			o.ShippedAt = &now
		},
		"imported order": func(o *gen.ShopOrderRow) { o.Source = OrderSourceShopify },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeRestock(map[uuid.UUID]int32{uuid.New(): 3})
			o := refundedOrder()
			mut(&o)
			if err := New(nil, nil).restockRefundedTx(context.Background(), f, o); err != nil {
				t.Fatal(err)
			}
			if len(f.calls) != 0 {
				t.Fatalf("calls = %v, want none", f.calls)
			}
		})
	}
}

func TestRestockRefunded_DueCases(t *testing.T) {
	waiting, packed, failed := StepWaiting, StepPacked, StepFailed
	cases := map[string]func(o *gen.ShopOrderRow){
		"pickup waiting":            func(o *gen.ShopOrderRow) { o.FulfillmentStep = &waiting },
		"pickup mark undone":        func(o *gen.ShopOrderRow) { o.FulfillmentStep = &waiting },
		"courier packed":            func(o *gen.ShopOrderRow) { o.DeliveryKind = DeliveryShipping; o.FulfillmentStep = &packed },
		"courier failed before out": func(o *gen.ShopOrderRow) { o.DeliveryKind = DeliveryShipping; o.FulfillmentStep = &failed },
		"no delivery":               func(o *gen.ShopOrderRow) { o.DeliveryKind = DeliveryNone },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			o := refundedOrder()
			mut(&o)
			if !restockDue(o) {
				t.Fatal("restockDue = false, want true")
			}
		})
	}
}

func TestRestockRefunded_LockErrorFailsTheSettle(t *testing.T) {
	f := newFakeRestock(map[uuid.UUID]int32{uuid.New(): 1})
	f.lockErr = errors.New("boom")
	if err := New(nil, nil).restockRefundedTx(context.Background(), f, refundedOrder()); err == nil {
		t.Fatal("want the lock error to fail the settle")
	}
	if len(f.calls) != 1 {
		t.Fatalf("calls = %v, want only the lock", f.calls)
	}
}
