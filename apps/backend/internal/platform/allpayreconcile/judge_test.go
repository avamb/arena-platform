package allpayreconcile

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

var judgeNow = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

func row(id, typ string, amount int64, age time.Duration) Row {
	return Row{ID: uuid.New(), TxID: id, Type: typ, AmountMinor: amount, Currency: "ILS",
		OccurredAt: judgeNow.Add(-age), Finding: FindingPending}
}

func known(amount int64, age time.Duration) refunds.PaymentRefund {
	return refunds.PaymentRefund{RefundID: uuid.New(), Amount: amount, Currency: "ILS", At: judgeNow.Add(-age)}
}

func verdicts(fs []Finding) map[string]string {
	out := map[string]string{}
	for _, f := range fs {
		out[f.Row.TxID] = f.Finding + ":" + f.Reason
	}
	return out
}

func wantVerdicts(t *testing.T, got []Finding, want map[string]string) {
	t.Helper()
	g := verdicts(got)
	if len(g) != len(want) {
		t.Fatalf("judged %v, want %v", g, want)
	}
	for k, v := range want {
		if g[k] != v {
			t.Errorf("transaction %s = %s, want %s", k, g[k], v)
		}
	}
}

func TestJudge_Payment(t *testing.T) {
	yes, no := true, false
	const old = 2 * time.Hour
	for _, c := range []struct {
		name  string
		state string
		mode  string
		edit  func(*Row)
		want  string
	}{
		{"paid in both", "succeeded", "live", nil, "ok:payment_matches"},
		{"parked for review is known", "manual_review", "live", nil, "ok:payment_matches"},
		{"unpaid for hours", "created", "live", nil, "unexplained:not_paid_in_arena"},
		{"failed in arena", "failed", "live", nil, "unexplained:not_paid_in_arena"},
		{"unpaid for 29 minutes", "created", "live", func(r *Row) { r.OccurredAt = judgeNow.Add(-29 * time.Minute) }, "pending:waiting_for_arena"},
		{"unpaid for 30 minutes", "created", "live", func(r *Row) { r.OccurredAt = judgeNow.Add(-30 * time.Minute) }, "unexplained:not_paid_in_arena"},
		{"another amount", "succeeded", "live", func(r *Row) { r.AmountMinor = 9999 }, "unexplained:amount_differs"},
		{"another currency", "succeeded", "live", func(r *Row) { r.Currency = "USD" }, "unexplained:currency_differs"},
		{"unpaid and another amount", "created", "live", func(r *Row) { r.AmountMinor = 1 }, "unexplained:not_paid_in_arena,amount_differs"},
		{"test payment on a live config", "succeeded", "live", func(r *Row) { r.TestMode = &yes }, "unexplained:test_payment_on_live_config"},
		{"test payment on a test config", "succeeded", "test", func(r *Row) { r.TestMode = &yes }, "ok:payment_matches"},
		{"test payment parked for review", "manual_review", "live", func(r *Row) { r.TestMode = &yes }, "ok:payment_matches"},
		{"live payment says so", "succeeded", "live", func(r *Row) { r.TestMode = &no }, "ok:payment_matches"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := row("1", allpay.TransactionPayment, 10000, old)
			if c.edit != nil {
				c.edit(&r)
			}
			p := Payment{State: c.state, Amount: 10000, Currency: "ILS", Rows: []Row{r}}
			wantVerdicts(t, judge(p, c.mode, DefaultGrace, judgeNow), map[string]string{"1": c.want})
		})
	}
}

func TestJudge_RefundsMatchAsAMultiset(t *testing.T) {
	// Two refunds of 50 at AllPay, one in arena (made an hour ago): the older
	// one was made by hand.
	p := Payment{State: "succeeded", Amount: 20000, Currency: "ILS",
		Rows: []Row{
			row("10", allpay.TransactionRefund, -5000, 30*time.Hour),
			row("11", allpay.TransactionRefund, -5000, time.Hour),
			row("12", allpay.TransactionRefund, -2000, time.Hour),
		},
		Refunds: []refunds.PaymentRefund{known(5000, time.Hour), known(2000, time.Minute)},
	}
	wantVerdicts(t, judge(p, "live", DefaultGrace, judgeNow), map[string]string{
		"10": "unexplained:refund_made_in_dashboard", "11": "ok:refund_known_in_arena", "12": "ok:refund_known_in_arena",
	})
}

func TestJudge_RefundAmountAndCurrencyMustBeEqual(t *testing.T) {
	usd := known(5000, time.Hour)
	usd.Currency = "USD"
	p := Payment{State: "succeeded", Amount: 10000, Currency: "ILS",
		Rows:    []Row{row("1", allpay.TransactionRefund, -5000, time.Hour)},
		Refunds: []refunds.PaymentRefund{known(4999, time.Hour), usd}}
	wantVerdicts(t, judge(p, "live", DefaultGrace, judgeNow), map[string]string{"1": "unexplained:refund_made_in_dashboard"})
}

func TestJudge_UnsettledRefundIsPendingThenSettles(t *testing.T) {
	open := known(5000, time.Minute)
	open.Unsettled = true
	p := Payment{State: "succeeded", Amount: 10000, Currency: "ILS",
		Rows: []Row{row("1", allpay.TransactionRefund, -5000, time.Minute)}, Refunds: []refunds.PaymentRefund{open}}
	got := judge(p, "live", DefaultGrace, judgeNow)
	wantVerdicts(t, got, map[string]string{"1": "pending:arena_refund_unsettled"})
	if got[0].needsAlert() {
		t.Fatal("an unsettled arena refund must not raise an alert")
	}
	p.Refunds[0].Unsettled = false
	wantVerdicts(t, judge(p, "live", DefaultGrace, judgeNow), map[string]string{"1": "ok:refund_known_in_arena"})
	p.Refunds = nil // it failed: the money came from somewhere else
	wantVerdicts(t, judge(p, "live", DefaultGrace, judgeNow), map[string]string{"1": "unexplained:refund_made_in_dashboard"})
}

func TestJudge_ReportedAndMatchedRowsAreFinal(t *testing.T) {
	// The dashboard refund was reported yesterday; arena refunds the same
	// amount today. The reported row must not take arena's refund away from
	// the new row, and neither may a row matched earlier lose its own.
	reported := row("1", allpay.TransactionRefund, -5000, 20*time.Hour)
	reported.Finding, reported.Alerted = FindingUnexplained, true
	matched := row("2", allpay.TransactionRefund, -5000, 10*time.Hour)
	matched.Finding = FindingOK
	p := Payment{State: "succeeded", Amount: 20000, Currency: "ILS",
		Rows:    []Row{reported, matched, row("3", allpay.TransactionRefund, -5000, 0)},
		Refunds: []refunds.PaymentRefund{known(5000, 0)}}
	wantVerdicts(t, judge(p, "live", DefaultGrace, judgeNow), map[string]string{"3": "unexplained:refund_made_in_dashboard"})
	p.Refunds = append(p.Refunds, known(5000, 10*time.Hour))
	wantVerdicts(t, judge(p, "live", DefaultGrace, judgeNow), map[string]string{"3": "ok:refund_known_in_arena"})
}

func TestJudge_DashboardRefundExplainsNothingButIsNamed(t *testing.T) {
	dash := known(7000, time.Hour)
	dash.Dashboard = true
	p := Payment{State: "succeeded", Amount: 10000, Currency: "ILS",
		Rows: []Row{row("1", allpay.TransactionRefund, -5000, time.Hour), row("2", allpay.TransactionRefund, -2000, time.Hour)}}
	judged := judge(p, "live", DefaultGrace, judgeNow)
	if got := dashboardRecorded(p, judged); !strings.HasPrefix(got, "no") {
		t.Errorf("nothing recorded: %q", got)
	}
	p.Refunds = []refunds.PaymentRefund{dash} // the sweep wrote both as one row
	judged = judge(p, "live", DefaultGrace, judgeNow)
	wantVerdicts(t, judged, map[string]string{
		"1": "unexplained:refund_made_in_dashboard", "2": "unexplained:refund_made_in_dashboard"})
	if got := dashboardRecorded(p, judged); !strings.HasPrefix(got, "yes") {
		t.Errorf("recorded in full: %q", got)
	}
	p.Refunds[0].Amount = 5000
	if got := dashboardRecorded(p, judged); got != "only in part" {
		t.Errorf("recorded in part: %q", got)
	}
}

func TestJudge_Chargebacks(t *testing.T) {
	opened := &Dispute{ID: uuid.New(), State: "needs_response", ProviderStatus: "chargeback"}
	reverted := &Dispute{ID: uuid.New(), State: "closed", ProviderStatus: "chargeback_revert"}
	for _, c := range []struct {
		name, typ string
		d         *Dispute
		age       time.Duration
		want      string
	}{
		{"webhook arrived", allpay.TransactionChargeback, opened, time.Hour, "chargeback:dispute_recorded"},
		{"webhook arrived, minutes old", allpay.TransactionChargeback, opened, time.Minute, "chargeback:dispute_recorded"},
		{"second chargeback of a closed dispute", allpay.TransactionChargeback, reverted, time.Hour, "chargeback:dispute_recorded"},
		{"webhook lost", allpay.TransactionChargeback, nil, time.Hour, "chargeback:no_dispute_in_arena"},
		{"webhook may be on the way", allpay.TransactionChargeback, nil, time.Minute, "pending:waiting_for_webhook"},
		{"reversal arrived", allpay.TransactionChargebackRevert, reverted, time.Hour, "chargeback:dispute_recorded"},
		{"reversal lost", allpay.TransactionChargebackRevert, opened, time.Hour, "chargeback:no_dispute_in_arena"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := Payment{State: "succeeded", Amount: 100, Currency: "ILS", Dispute: c.d, Rows: []Row{row("1", c.typ, -100, c.age)}}
			wantVerdicts(t, judge(p, "live", DefaultGrace, judgeNow), map[string]string{"1": c.want})
		})
	}
}
