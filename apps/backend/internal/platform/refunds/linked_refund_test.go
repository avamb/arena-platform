package refunds

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func TestProjectOrderTxProjectsLinkedRefundInCallersTransaction(t *testing.T) {
	type transaction struct{ pgx.Tx }
	tx := &transaction{}
	payID, checkoutID, shopID := uuid.New(), uuid.New(), uuid.New()
	projectionError := errors.New("shop projection failed")
	calls := 0
	engine := New(Options{ProjectPayment: func(_ context.Context, gotTx pgx.Tx, gotID uuid.UUID) error {
		calls++
		if gotTx != tx || gotID != payID {
			t.Fatalf("projection used transaction %p and payment %s", gotTx, gotID)
		}
		return projectionError
	}})
	r := Refund{ShopOrderID: &shopID}
	pay := Payment{ID: payID, CheckoutSessionID: &checkoutID}
	err := engine.ProjectOrderTx(t.Context(), tx, r, pay)
	if !errors.Is(err, projectionError) || calls != 1 {
		t.Fatalf("projection calls = %d, error = %v", calls, err)
	}
}
