// transactions.go — AllPay's own list of money movements (gettransactions, API
// reference "List Transactions"): payments, refunds, chargebacks
// and chargeback reversals of one API login, and the mode of that login
// (checkkeys). Read-only: this file sends no other method.
//
// AllPay returns the customer's name, e-mail, phone, ID number and card mask
// with every row. None of them is ever copied out of the decoded answer, and
// no error text quotes a value of a row except AllPay's transaction id.
//
// The answer is money, so nothing in it is guessed at: a page whose counters
// cannot be read fails, and a row whose id, type, time, amount or currency
// cannot be read exactly says so (Transaction.Problem) and carries none of
// them. The caller decides by the row's order: such a row of another site is
// not its business, one of its own must not be read as anything. Fields that
// only describe a movement are left empty when they cannot be read.
package allpay

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // Asia/Jerusalem must resolve in an image without system tzdata
)

const methodGetTransactions = "gettransactions"

// Types of a transaction. The chargeback types are the webhook's
// (TypeChargeback, TypeChargebackRevert).
const (
	TransactionPayment          = "payment"
	TransactionRefund           = "refund"
	TransactionChargeback       = TypeChargeback
	TransactionChargebackRevert = TypeChargebackRevert
)

const (
	// MaxTransactionDays is the longest period of one request, both days
	// included ("The period can be at most 31 days").
	MaxTransactionDays = 31

	allpayDateLayout = "2006-01-02"
	// maxTransactionMinor bounds an amount well inside the exact range of a
	// float64.
	maxTransactionMinor = int64(1e14)
)

// ErrTransactionPeriod: the asked period is empty or longer than AllPay's 31
// days. Nothing was sent.
var ErrTransactionPeriod = errors.New("allpay: the transaction period must be 1 to 31 days")

// ErrTransactionsUnreadable: AllPay answered, but the page (or a row the caller
// needs) cannot be read exactly. Nothing of the page may be used.
var ErrTransactionsUnreadable = errors.New("allpay: the transaction list cannot be read exactly")

// Transaction is one money movement. It carries no customer data.
type Transaction struct {
	// Problem names the first field that cannot be read exactly, never its
	// value. When it is set, only ID (may be empty) and OrderID may be used.
	Problem string
	// ID is AllPay's transaction id, unique.
	ID string
	// Type is one of the Transaction* constants, or whatever new type AllPay
	// may add (the caller must not treat an unknown one as money it knows).
	Type string
	// ParentID is the original payment of a refund or chargeback; it may be
	// outside the period.
	ParentID string
	// OrderID is the order_id of the original payment; empty for a payment
	// made without one.
	OrderID string
	// OccurredAt is the moment (ts).
	OccurredAt time.Time
	// AmountMinor is signed, in Currency: positive for a payment and a
	// chargeback reversal, negative for a refund and a chargeback.
	AmountMinor int64
	// Currency is the currency the card was charged in (currency_payment).
	Currency string
	// OrderAmountMinor and DisplayCurrency are the order's price in the
	// display currency. The amount is stated for payments only; nil when
	// absent or unreadable.
	OrderAmountMinor *int64
	DisplayCurrency  string
	// Course is the exchange rate display → charge currency, as AllPay wrote
	// it; "" when absent.
	Course string
	// Status is the payment's state now (1, 3, 4), 0 when absent.
	Status int
	// RefundedMinor is what went back on the payment so far; nil when absent
	// or unreadable.
	RefundedMinor *int64
	// Method, CardBrand, Installments and ForeignCard are empty / 0 / nil when
	// unknown.
	Method       string
	CardBrand    string
	Installments int
	ForeignCard  *bool
	// TestMode is nil when AllPay did not say.
	TestMode *bool
}

// TransactionPage is one page of the list, oldest first.
type TransactionPage struct {
	Transactions []Transaction
	// Total is the number of transactions of the period on all pages.
	Total int
	// NextPage is the next page number, 0 on the last page.
	NextPage int
}

// israelTZ is the zone AllPay counts days in. The zone data is embedded, so
// the fallback is unreachable.
var israelTZ = func() *time.Location {
	loc, err := time.LoadLocation("Asia/Jerusalem")
	if err != nil {
		return time.UTC
	}
	return loc
}()

// IsraelDay is the calendar day of the instant t in Israel, as midnight UTC of
// that day: the form ListTransactions and a PostgreSQL date use.
func IsraelDay(t time.Time) time.Time { return civilDay(t.In(israelTZ)) }

// ListTransactions reads one page (from 1) of the transactions of the days
// from..to, both included. The days are calendar days in Israel (IsraelDay);
// only their year, month and day are used.
//
// HTTP 429 is a *payments.RateLimitedError; an answer that cannot be read
// exactly is ErrTransactionsUnreadable.
func (a *Adapter) ListTransactions(ctx context.Context, from, to time.Time, page int) (TransactionPage, error) {
	if err := a.requireCredentials("ListTransactions"); err != nil {
		return TransactionPage{}, err
	}
	first, last := civilDay(from), civilDay(to)
	days := int(last.Sub(first)/(24*time.Hour)) + 1
	if last.Before(first) || days > MaxTransactionDays {
		return TransactionPage{}, ErrTransactionPeriod
	}
	if page < 1 {
		return TransactionPage{}, fmt.Errorf("allpay: ListTransactions: page %d does not exist", page)
	}
	dateFrom := first.Format(allpayDateLayout) // allow:timeformat — AllPay's date parameter
	dateTo := last.Format(allpayDateLayout)    // allow:timeformat — AllPay's date parameter
	ans, callErr := a.call(ctx, methodGetTransactions, map[string]any{
		"date_from": dateFrom,
		"date_to":   dateTo,
		"page":      page,
	})
	if err := answerError(methodGetTransactions, ans, callErr); err != nil {
		return TransactionPage{}, err
	}
	return readTransactionPage(ans.body, dateFrom, dateTo, page)
}

// LoginInTestMode asks AllPay (checkkeys) whether the Test mode switch of this
// API login is on: then no real card can be charged through it. An answer that
// does not say is false. Nothing is created and no money moves.
func (a *Adapter) LoginInTestMode(ctx context.Context) (bool, error) {
	if err := a.requireCredentials("LoginInTestMode"); err != nil {
		return false, err
	}
	ans, callErr := a.call(ctx, methodCheckKeys, map[string]any{})
	if err := answerError(methodCheckKeys, ans, callErr); err != nil {
		return false, err
	}
	test := testModeOf(ans.body)
	return test != nil && *test, nil
}

func civilDay(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func unreadable(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrTransactionsUnreadable, fmt.Sprintf(format, args...))
}

func readTransactionPage(body map[string]any, dateFrom, dateTo string, page int) (TransactionPage, error) {
	if got := strOf(body, "date_from"); got != "" && got != dateFrom {
		return TransactionPage{}, unreadable("the answer is for another period")
	}
	if got := strOf(body, "date_to"); got != "" && got != dateTo {
		return TransactionPage{}, unreadable("the answer is for another period")
	}
	if got := strOf(body, "page"); got != "" && got != strconv.Itoa(page) {
		return TransactionPage{}, unreadable("the answer is another page than %d", page)
	}
	total, ok := countOf(body, "total_n")
	if !ok {
		return TransactionPage{}, unreadable("total_n is missing or not a number")
	}
	next, ok := countOf(body, "next_page")
	if !ok || (next != 0 && next != page+1) {
		return TransactionPage{}, unreadable("next_page of page %d is missing or not the following page", page)
	}
	raw, isList := body["transactions"].([]any)
	if !isList && (body["transactions"] != nil || total != 0) {
		return TransactionPage{}, unreadable("the list of transactions is missing")
	}
	if len(raw) == 0 && next != 0 {
		return TransactionPage{}, unreadable("page %d is empty but not the last one", page)
	}
	out := TransactionPage{Total: total, NextPage: next, Transactions: make([]Transaction, 0, len(raw))}
	seen := make(map[string]bool, len(raw))
	for i, item := range raw {
		m, isObject := item.(map[string]any)
		if !isObject {
			return TransactionPage{}, unreadable("row %d of page %d is not an object", i+1, page)
		}
		tx := transactionOf(m)
		if tx.ID != "" && seen[tx.ID] {
			return TransactionPage{}, unreadable("page %d lists transaction %s twice", page, tx.ID)
		}
		seen[tx.ID] = true
		out.Transactions = append(out.Transactions, tx)
	}
	return out, nil
}

// transactionOf reads one row.
func transactionOf(m map[string]any) Transaction {
	tx, problem := readTransaction(m)
	if problem != "" {
		return Transaction{Problem: problem, ID: tx.ID, OrderID: tx.OrderID}
	}
	return tx
}

func readTransaction(m map[string]any) (tx Transaction, problem string) {
	tx.OrderID = strings.TrimSpace(strOf(m, "order_id"))
	if tx.ID = positiveIntText(m, "transaction_id"); tx.ID == "" {
		return tx, "transaction_id is missing or not a number"
	}
	typeText, _ := m["type"].(string)
	if tx.Type = cleanText(strings.ToLower(typeText), 40); tx.Type == "" {
		return tx, "type is missing"
	}
	tx.ParentID = positiveIntText(m, "parent_transaction_id")
	ts, err := strconv.ParseInt(strOf(m, "ts"), 10, 64)
	// Seconds, between 2001 and 2286: a value in milliseconds is refused.
	if err != nil || ts < 1e9 || ts >= 1e10 {
		return tx, "ts is missing or not a Unix time in seconds"
	}
	tx.OccurredAt = time.Unix(ts, 0).UTC()
	amount, ok := exactMinor(strOf(m, "amount"))
	if !ok {
		return tx, "amount is missing or not an exact amount"
	}
	tx.AmountMinor = amount
	incoming := tx.Type == TransactionPayment || tx.Type == TransactionChargebackRevert
	outgoing := tx.Type == TransactionRefund || tx.Type == TransactionChargeback
	if (incoming && amount < 0) || (outgoing && amount > 0) {
		return tx, "amount has the wrong sign for its type"
	}
	if tx.Currency = currencyOf(m, "currency_payment"); tx.Currency == "" {
		return tx, "currency_payment is missing or not a currency"
	}
	tx.DisplayCurrency = currencyOf(m, "currency_display")
	tx.OrderAmountMinor = optionalMinor(m, "order_amount")
	tx.RefundedMinor = optionalMinor(m, "refunded")
	course := strOf(m, "currency_course")
	if f, err := strconv.ParseFloat(course, 64); err == nil && f > 0 && !math.IsInf(f, 0) {
		tx.Course = course
	}
	tx.Status, _ = strconv.Atoi(strOf(m, "status"))
	// Of the attempt's details only these four: the card's digits stay behind.
	details := attemptDetails(m)
	tx.Method, tx.CardBrand = details.Method, details.CardBrand
	tx.Installments, tx.ForeignCard = details.Installments, details.ForeignCard
	tx.TestMode = testModeOf(m)
	return tx, ""
}

// exactMinor reads a major-unit amount into minor units. Unlike MajorToMinor
// it refuses a value that is not a whole number of minor units, beyond the
// float noise AllPay's own arithmetic leaves (99.89999999999999).
func exactMinor(major string) (int64, bool) {
	f, err := strconv.ParseFloat(strings.TrimSpace(major), 64)
	if err != nil || math.IsNaN(f) || math.Abs(f) > float64(maxTransactionMinor/100) {
		return 0, false
	}
	minor, ok := MajorToMinor(major)
	if !ok || math.Abs(f*100-float64(minor)) > 1e-3 {
		return 0, false
	}
	return minor, true
}

// optionalMinor is nil for an amount that is absent or cannot be read.
func optionalMinor(m map[string]any, key string) *int64 {
	minor, ok := exactMinor(strOf(m, key))
	if !ok {
		return nil
	}
	return &minor
}

// currencyOf is a three-letter currency code in upper case, or "".
func currencyOf(m map[string]any, key string) string {
	s := strings.ToUpper(strings.TrimSpace(strOf(m, key)))
	if len(s) != 3 || strings.ContainsFunc(s, func(r rune) bool { return r < 'A' || r > 'Z' }) {
		return ""
	}
	return s
}

// positiveIntText is a positive integer field as text, or "".
func positiveIntText(m map[string]any, key string) string {
	n, err := strconv.ParseInt(strOf(m, key), 10, 64)
	if err != nil || n <= 0 {
		return ""
	}
	return strconv.FormatInt(n, 10)
}

func countOf(m map[string]any, key string) (int, bool) {
	n, err := strconv.Atoi(strOf(m, key))
	return n, err == nil && n >= 0
}
