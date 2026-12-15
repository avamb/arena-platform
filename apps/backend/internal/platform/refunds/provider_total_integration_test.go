//go:build integration

package refunds_test

import (
	"context"
	"strings"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// notSent stands for allpay.NotSentRefundCodes in these tests.
var notSent = []string{"allpay_refund_unexplained"}

// A provider without refund events (AllPay) is swept: arena's books are read
// under the payment lock, the unexplained difference is recorded as a
// dashboard refund under a guard, a replay changes nothing, and a stale or
// unsettled state writes nothing. An external refund counts in the budget,
// never in what went back through the provider; an arena refund the module
// refused unsent counts in neither and gets a note.
func TestEngine_ProviderTotalSweepPrimitives(t *testing.T) {
	f := newFixture(t, testPool(t), "pay03fake")
	f.cleanProviderEvents(t)
	ctx := context.Background()
	ref := f.paymentRef(t)
	first := "allpay-dash:" + ref + ":0-2500"
	m := &fakeModule{lookupByID: map[string]payments.RefundResult{
		first:                            {Status: payments.RefundSucceeded, AmountMinor: 2500, Currency: "EUR", ProviderChargeRef: ref},
		"allpay-dash:" + ref + ":0-5000": {Status: payments.RefundSucceeded, AmountMinor: 5000, Currency: "EUR", ProviderChargeRef: ref},
	}}
	e := f.engine(m, true)

	// The selling site returned ticket 0's money itself.
	reason, by := "returned by the site", "gateway:1"
	if _, err := gen.New(f.pool).InsertExternalRefund(ctx, f.org, &f.order, f.tickets[0], 2500, "EUR", &reason, &by); err != nil {
		t.Fatalf("external refund: %v", err)
	}
	// An arena refund AllPay's module refused before sending anything.
	parked := f.rawRefund(t, f.payment, 1000, "manual_review",
		`provider_status = 'declined', provider_attempts = 1, failure_code = 'allpay_refund_unexplained', failure_reason = 'needs a human'`)

	if books, err := e.KnownProviderRefunds(ctx, f.payment, nil); err != nil || books.Unsettled != 1000 {
		t.Fatalf("without the codes the parked refund is unsettled: %+v, %v", books, err)
	}
	books, err := e.KnownProviderRefunds(ctx, f.payment, notSent)
	if err != nil {
		t.Fatal(err)
	}
	if books.ProviderKnown != 0 || books.Budget != 2500 || books.Unsettled != 0 || books.Payment.ID != f.payment || books.Payment.Amount != 5000 {
		t.Fatalf("books = %+v; want provider-known 0, budget 2500 (the external refund), nothing unsettled", books)
	}
	opts := refunds.DashboardRecordOptions{Guard: refunds.ExpectKnownRefunds(f.payment, 0, notSent), NotSentCodes: notSent}
	ev := payments.NormalizedEvent{ProviderRefundID: first, ProviderChargeRef: ref, RefundStatus: payments.RefundSucceeded,
		AmountMinor: 2500, Currency: "EUR"}
	res, err := e.RecordDashboardRefundGuarded(ctx, f.org, "pay03fake", ev, opts, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Half of a two-ticket payment matches no whole allocation: recorded in
	// full (the budget left 2500), not full, owed to an operator.
	if !res.Created || res.Full || res.Skipped || res.Capped || res.Refund.Amount != 2500 ||
		res.Refund.FailureCode == nil || *res.Refund.FailureCode != refunds.DashboardPartial {
		t.Fatalf("first record = %+v", res)
	}
	if books, err = e.KnownProviderRefunds(ctx, f.payment, notSent); err != nil || books.ProviderKnown != 2500 || books.Budget != 5000 {
		t.Fatalf("books after the record = %+v, %v; want 2500 provider-known, 5000 budget", books, err)
	}
	var note string
	if err := f.pool.QueryRow(ctx, `SELECT COALESCE(failure_reason, '') FROM refunds WHERE id = $1`, parked).Scan(&note); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(note, refunds.DashboardBehindNote+res.Refund.ID.String()) || !strings.HasPrefix(note, "needs a human") {
		t.Fatalf("parked refund's note = %q; want the dashboard refund named after the original reason", note)
	}

	// A replay of the same id writes nothing.
	res, err = e.RecordDashboardRefundGuarded(ctx, f.org, "pay03fake", ev, opts, nil)
	if err != nil || res.Created {
		t.Fatalf("replay = %+v, %v; want nothing written", res, err)
	}

	// An event computed from books that changed since is skipped.
	stale := ev
	stale.ProviderRefundID, stale.AmountMinor = "allpay-dash:"+ref+":0-5000", 5000
	res, err = e.RecordDashboardRefundGuarded(ctx, f.org, "pay03fake", stale, opts, nil)
	if err != nil || !res.Skipped || res.Created {
		t.Fatalf("stale event = %+v, %v; want skipped", res, err)
	}
	// A refund call without an answer makes the books unsettled: the guard
	// refuses even an event computed from the right known total.
	f.rawRefund(t, f.payment, 1000, "provider_pending", `provider_attempts = 1, provider_attempted_at = now()`)
	if books, err = e.KnownProviderRefunds(ctx, f.payment, notSent); err != nil || books.Unsettled != 1000 {
		t.Fatalf("books with a call in flight = %+v, %v", books, err)
	}
	res, err = e.RecordDashboardRefundGuarded(ctx, f.org, "pay03fake", stale, refunds.DashboardRecordOptions{
		Guard: refunds.ExpectKnownRefunds(f.payment, books.ProviderKnown, notSent), NotSentCodes: notSent}, nil)
	if err != nil || !res.Skipped {
		t.Fatalf("event over an unsettled call = %+v, %v; want skipped", res, err)
	}
	if n := f.count(t, `SELECT count(*) FROM refunds WHERE org_id = $1 AND origin = 'provider_dashboard'`); n != 1 {
		t.Fatalf("%d dashboard refunds; want exactly the first one", n)
	}
}
