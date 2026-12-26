//go:build integration

package refunds_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

func TestScannerRefundPending201(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, testPool(t), "pay03fake")
	m := &fakeModule{partial: true, answers: []func(payments.RefundRequest) (payments.RefundResult, error){declined}}
	checked := false
	m.beforeRefund = func(req payments.RefundRequest) bool {
		checked = true
		for i, ticket := range f.tickets[:2] {
			pending, err := refunds.AdmissionPending(ctx, f.pool, ticket)
			if err != nil || pending != (i == 0) {
				t.Errorf("during provider call: ticket %d pending=%v err=%v", i, pending, err)
			}
		}
		return true
	}
	_, err := f.engine(m, true).CreateBatch(ctx, f.batch("scanner-guard", true, refunds.Item{TicketID: f.tickets[0]}))
	if err != nil || !checked {
		t.Fatalf("provider call missing: %v", err)
	}
	if pending, err := refunds.AdmissionPending(ctx, f.pool, f.tickets[0]); err != nil || pending {
		t.Fatalf("after decline: pending=%v err=%v", pending, err)
	}
}

func TestScannerRefundLock201(t *testing.T) {
	f := newFixture(t, testPool(t), "pay03fake")
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	id := f.tickets[0]
	if err := refunds.LockTicketTx(ctx, tx, id); err != nil {
		t.Fatal(err)
	}
	second, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	other, err := f.pool.Begin(second)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Rollback(ctx)
	if _, err = other.Exec(second, "SELECT id FROM tickets WHERE id=$1 FOR NO KEY UPDATE NOWAIT", id); err == nil {
		t.Fatal("scan could take lock during refund")
	} else {
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
			t.Fatalf("expected lock conflict: %v", err)
		}
	}
}

func TestScannerRefundPendingUntilTicketRepair201(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, testPool(t), "pay03fake")
	m := &fakeModule{partial: true}
	res, err := f.engine(m, false).CreateBatch(ctx, f.batch("scanner-repair", true, refunds.Item{TicketID: f.tickets[0]}))
	if err != nil || res.Refunds[0].State != refunds.StateSucceeded {
		t.Fatalf("repair candidate: %v", err)
	}
	if pending, err := refunds.AdmissionPending(ctx, f.pool, f.tickets[0]); err != nil || !pending {
		t.Fatalf("paid back but ticket still active: pending=%v err=%v", pending, err)
	}
}

func TestAdmissionRefundCheckoutOwner(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, testPool(t), "pay03fake")
	m := &fakeModule{partial: true}
	res, err := f.engine(m, false).CreateBatch(ctx, f.batch("whole-payment", true, refunds.Item{TicketID: f.tickets[0]}))
	if err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE refunds SET ticket_id=NULL, cancelled_ticket_id=NULL WHERE id=$1`, res.Refunds[0].ID)
	pending, err := refunds.AdmissionPending(ctx, f.pool, f.tickets[1])
	if err != nil || !pending {
		t.Fatalf("whole payment: pending=%v err=%v", pending, err)
	}
	ref := "duplicate_" + uuid.NewString()
	if _, err := gen.New(f.pool).InsertPaymentIntent(ctx, &f.cs, f.org, "pay03fake", &ref, 5000, "EUR", "succeeded", nil, nil); err != nil {
		t.Fatal(err)
	}
	pending, err = refunds.AdmissionPending(ctx, f.pool, f.tickets[1])
	if err != nil || pending {
		t.Fatalf("other payment owns tickets: pending=%v err=%v", pending, err)
	}
}
