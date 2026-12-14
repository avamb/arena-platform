package hcheckout

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

func TestLinkedDecisionTicketState(t *testing.T) {
	currency, total := "EUR", int64(800)
	pi := gen.PaymentIntentRow{OrgID: uuid.New(), Amount: 1000, ShopAmount: 200, Currency: currency}
	cs := gen.CheckoutSessionRow{ID: uuid.New(), ReservationID: uuid.New(), Total: &total, Currency: &currency}
	ord := gen.OrderRow{CheckoutSessionID: cs.ID, ReservationID: cs.ReservationID, Status: "manual_review", Total: total, Currency: currency}
	for _, tc := range []struct {
		state            string
		success, failure bool
	}{
		{"active", true, true}, {"converted", false, false}, {"expired", false, true}, {"cancelled", false, true}, {"draft", false, true},
	} {
		hold := gen.HoldCheckoutRow{OrgID: pi.OrgID, State: tc.state}
		if canDecideLinked(pi, cs, hold, ord, "succeeded") != tc.success || canDecideLinked(pi, cs, hold, ord, "failed") != tc.failure {
			t.Errorf("unexpected decision for %s", tc.state)
		}
	}
	hold := gen.HoldCheckoutRow{OrgID: pi.OrgID, State: "active"}
	ord.Total = pi.Amount
	if canDecideLinked(pi, cs, hold, ord, "succeeded") {
		t.Error("accepted product amount as part of ticket total")
	}
	ord.Total = total
	ord.Status = "paid"
	if canDecideLinked(pi, cs, hold, ord, "failed") {
		t.Error("allowed cancellation of paid tickets")
	}
}

// Only reads are implemented. A write or an unexpected lock fails the test.
type decisionReadTx struct {
	pgx.Tx
	state    string
	recorded bool
	returned bool
}

type decisionScan func(...any) error

func (s decisionScan) Scan(dest ...any) error { return s(dest...) }

func (tx decisionReadTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	return decisionScan(func(dest ...any) error {
		switch {
		case strings.Contains(sql, "GetPaymentIntentByIDForUpdate"):
			id := uuid.New()
			*dest[0].(*uuid.UUID) = args[0].(uuid.UUID)
			*dest[1].(**uuid.UUID) = &id
			*dest[6].(*int64) = 100
			*dest[8].(*string) = tx.state
		case strings.Contains(sql, "payment_intent_events") && args[1] == "operator.linked."+tx.state:
			*dest[0].(*bool) = tx.recorded
		case strings.Contains(sql, "late_payments") && args[1] == "operator.linked.external_refund":
			*dest[0].(*bool) = tx.returned
			*dest[1].(*bool) = false
		default:
			return errors.New("unexpected query: " + sql)
		}
		return nil
	})
}

func TestDecideLinkedPurchaseReplay(t *testing.T) {
	h := &Handler{}
	pi, changed, err := h.DecideLinkedPurchaseTx(t.Context(), decisionReadTx{state: "succeeded", returned: true}, uuid.New(), "succeeded", uuid.New())
	if err != nil || changed || pi.State != "succeeded" {
		t.Fatalf("returned replay: changed=%v err=%v", changed, err)
	}
	for _, outcome := range []string{"succeeded", "failed"} {
		id := uuid.New()
		tx := decisionReadTx{state: outcome, recorded: true}
		pi, changed, err := h.DecideLinkedPurchaseTx(t.Context(), tx, id, outcome, uuid.New())
		if err != nil || changed || pi.ID != id || pi.State != outcome {
			t.Fatalf("replay %s: changed=%v err=%v", outcome, changed, err)
		}
		tx.recorded = false
		if _, _, err = h.DecideLinkedPurchaseTx(t.Context(), tx, id, outcome, uuid.New()); !errors.Is(err, errNotLinkedPurchase) {
			t.Fatalf("ordinary terminal transition: %v", err)
		}
		tx.state = "manual_review"
		if _, _, err = h.DecideLinkedPurchaseTx(t.Context(), tx, id, outcome, uuid.Nil); !errors.Is(err, errLinkedDecisionConflict) {
			t.Fatalf("missing operator: %v", err)
		}
	}
}
