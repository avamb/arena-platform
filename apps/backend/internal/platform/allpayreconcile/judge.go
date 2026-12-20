package allpayreconcile

import (
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// Findings of a transaction (provider_transactions.finding).
const (
	FindingPending     = "pending"
	FindingOK          = "ok"
	FindingUnexplained = "unexplained"
	FindingChargeback  = "chargeback"
)

// Reasons of a finding (provider_transactions.finding_reason). A payment can
// have several, comma-separated.
const (
	ReasonPaymentMatches     = "payment_matches"
	ReasonWaitingForArena    = "waiting_for_arena"
	ReasonNotPaidInArena     = "not_paid_in_arena"
	ReasonAmountDiffers      = "amount_differs"
	ReasonCurrencyDiffers    = "currency_differs"
	ReasonTestOnLive         = "test_payment_on_live_config"
	ReasonRefundKnownInArena = "refund_known_in_arena"
	ReasonRefundUnsettled    = "arena_refund_unsettled"
	ReasonRefundInDashboard  = "refund_made_in_dashboard"
	ReasonWaitingForWebhook  = "waiting_for_webhook"
	ReasonDisputeRecorded    = "dispute_recorded"
	ReasonDisputeNotInArena  = "no_dispute_in_arena"
)

const (
	intentSucceeded    = "succeeded"
	intentManualReview = "manual_review"
	configModeLive     = "live"
)

// Row is one stored transaction of a payment.
type Row struct {
	ID          uuid.UUID
	TxID        string
	Type        string
	AmountMinor int64
	Currency    string
	OccurredAt  time.Time
	TestMode    *bool
	Finding     string
	Reason      string
	// Alerted: the row is final. An operator was told about it, or it belongs
	// to a test configuration, where nobody is told.
	Alerted bool
}

// Dispute is arena's payment_disputes row of a payment.
type Dispute struct {
	ID             uuid.UUID
	State          string
	ProviderStatus string
}

// Payment is everything arena knows about one payment that AllPay listed.
type Payment struct {
	ID       uuid.UUID
	OrgID    uuid.UUID
	OrderRef string
	State    string
	Amount   int64
	Currency string
	// OrderNumber and ShopOrderNumber are the numbers people know the order
	// by; 0 when there is none.
	OrderNumber     int64
	ShopOrderNumber int64
	Rows            []Row
	Refunds         []refunds.PaymentRefund
	Dispute         *Dispute
}

// Finding is the judgement of one row.
type Finding struct {
	Row     Row
	Finding string
	Reason  string
}

// needsAlert: an operator must be told, once (for a live configuration).
func (f Finding) needsAlert() bool {
	return f.Finding == FindingUnexplained || f.Finding == FindingChargeback
}

// judge compares the payment's transactions with arena's books. It is pure.
// A final row (Row.Alerted) is left out; a row found ok stays ok (it only keeps
// its arena refund taken). mode is the mode of the configuration.
func judge(p Payment, mode string, grace time.Duration, now time.Time) []Finding {
	var out []Finding
	for _, r := range p.Rows {
		if r.Alerted || r.Finding == FindingOK {
			continue
		}
		fresh := now.Sub(r.OccurredAt) < grace
		switch r.Type {
		case allpay.TransactionPayment:
			out = append(out, judgePayment(p, r, mode, fresh))
		case allpay.TransactionChargeback, allpay.TransactionChargebackRevert:
			out = append(out, judgeChargeback(p, r, fresh))
		}
	}
	return append(out, judgeRefunds(p)...)
}

func judgePayment(p Payment, r Row, mode string, fresh bool) Finding {
	paid := p.State == intentSucceeded || p.State == intentManualReview
	if !paid && fresh {
		return Finding{Row: r, Finding: FindingPending, Reason: ReasonWaitingForArena}
	}
	var reasons []string
	if !paid {
		reasons = append(reasons, ReasonNotPaidInArena)
	}
	switch {
	case !strings.EqualFold(r.Currency, p.Currency):
		reasons = append(reasons, ReasonCurrencyDiffers)
	case r.AmountMinor != p.Amount:
		reasons = append(reasons, ReasonAmountDiffers)
	}
	if mode == configModeLive && r.TestMode != nil && *r.TestMode && p.State == intentSucceeded {
		reasons = append(reasons, ReasonTestOnLive)
	}
	if len(reasons) == 0 {
		return Finding{Row: r, Finding: FindingOK, Reason: ReasonPaymentMatches}
	}
	return Finding{Row: r, Finding: FindingUnexplained, Reason: strings.Join(reasons, ",")}
}

// judgeChargeback: a chargeback arena has a dispute for is fine here, because
// the dispute.watch job tells the operator about every new dispute
// (disputes/watch.go, notice "opened"). It does not tell him about a closed
// one, so a reversal always ends in an alert, and so does a chargeback without
// a dispute. A minutes-old one without a dispute waits: its webhook may still
// be on the way.
func judgeChargeback(p Payment, r Row, fresh bool) Finding {
	switch {
	case disputeCovers(p.Dispute, r.Type) && r.Type == allpay.TransactionChargeback:
		return Finding{Row: r, Finding: FindingOK, Reason: ReasonDisputeRecorded}
	case disputeCovers(p.Dispute, r.Type):
		return Finding{Row: r, Finding: FindingChargeback, Reason: ReasonDisputeRecorded}
	case fresh:
		return Finding{Row: r, Finding: FindingPending, Reason: ReasonWaitingForWebhook}
	}
	return Finding{Row: r, Finding: FindingChargeback, Reason: ReasonDisputeNotInArena}
}

// disputeCovers reports whether arena's dispute shows that the webhook of this
// movement arrived. A dispute opened by the chargeback says nothing about its
// reversal until the reversal's own status reaches it.
func disputeCovers(d *Dispute, txType string) bool {
	if d == nil {
		return false
	}
	return txType != allpay.TransactionChargebackRevert || strings.EqualFold(d.ProviderStatus, allpay.TypeChargebackRevert)
}

// judgeRefunds matches AllPay's refunds with arena's, one to one, by equal
// amount and currency. When amounts repeat, rows already found ok keep a
// refund first, then the pairs closest in time are taken: the refund somebody
// made by hand yesterday must not be mistaken for the one arena made today.
// Settled arena refunds are handed out before unsettled ones; a row that only
// an unsettled refund can explain is pending.
func judgeRefunds(p Payment) []Finding {
	type pair struct {
		row, refund int
		class       int
		gap         time.Duration
	}
	var pairs []pair
	for i, r := range p.Rows {
		if r.Type != allpay.TransactionRefund || r.Alerted {
			continue
		}
		for j, known := range p.Refunds {
			if known.Dashboard || known.Amount != -r.AmountMinor || !strings.EqualFold(known.Currency, r.Currency) {
				continue
			}
			class := 0
			if known.Unsettled {
				class = 2
			}
			if r.Finding != FindingOK {
				class++
			}
			pairs = append(pairs, pair{row: i, refund: j, class: class, gap: r.OccurredAt.Sub(known.At).Abs()})
		}
	}
	sort.SliceStable(pairs, func(a, b int) bool {
		if pairs[a].class != pairs[b].class {
			return pairs[a].class < pairs[b].class
		}
		return pairs[a].gap < pairs[b].gap
	})
	matched := map[int]int{} // row → refund
	taken := map[int]bool{}
	for _, c := range pairs {
		if _, done := matched[c.row]; done || taken[c.refund] {
			continue
		}
		matched[c.row], taken[c.refund] = c.refund, true
	}
	var out []Finding
	for i, r := range p.Rows {
		if r.Type != allpay.TransactionRefund || r.Alerted || r.Finding == FindingOK {
			continue
		}
		f := Finding{Row: r, Finding: FindingUnexplained, Reason: ReasonRefundInDashboard}
		if j, ok := matched[i]; ok {
			f.Finding, f.Reason = FindingOK, ReasonRefundKnownInArena
			if p.Refunds[j].Unsettled {
				f.Finding, f.Reason = FindingPending, ReasonRefundUnsettled
			}
		}
		out = append(out, f)
	}
	return out
}

// dashboardRecorded says whether the dashboard-refund sweep already wrote the
// payment's unexplained refunds into arena. The sweep records the difference
// of two totals, so several dashboard refunds may be one arena row: sums are
// compared, not rows.
func dashboardRecorded(p Payment, judged []Finding) string {
	var unexplained, recorded int64
	for _, r := range p.Rows {
		if r.Type == allpay.TransactionRefund && r.Alerted {
			unexplained -= r.AmountMinor
		}
	}
	for _, f := range judged {
		if f.Row.Type == allpay.TransactionRefund && f.Finding == FindingUnexplained {
			unexplained -= f.Row.AmountMinor
		}
	}
	for _, r := range p.Refunds {
		if r.Dashboard {
			recorded += r.Amount
		}
	}
	switch {
	case recorded == 0:
		return "no, arena has not recorded it yet"
	case recorded < unexplained:
		return "only in part"
	}
	return "yes, as a dashboard refund"
}

// paymentTitle names the most important thing wrong with a payment; all the
// reasons are in the message's details.
func paymentTitle(reasons string) string {
	switch {
	case strings.Contains(reasons, ReasonNotPaidInArena):
		return "Paid at AllPay, not paid in arena"
	case strings.Contains(reasons, ReasonTestOnLive):
		return "A test payment counts as paid on a live AllPay configuration"
	}
	return "AllPay charged another amount or currency than arena's payment"
}
