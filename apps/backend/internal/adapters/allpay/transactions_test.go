package allpay

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay/allpaytest"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

// Customer data AllPay sends with every row; none of it may survive.
var txPrivate = map[string]any{
	"client_name":    "Dana Private",
	"client_email":   "dana.private@example.test",
	"client_phone":   "0501234567",
	"client_tehudat": "123456789",
	"card_mask":      "458045******4580",
	"receipt":        "https://receipts.example.test/secret-receipt",
}

func txRow(over map[string]any) map[string]any {
	m := map[string]any{
		"transaction_id": json.Number("5120034"), "type": "payment", "order_id": tokRef,
		"date": "2026-10-12 13:05:41", "ts": json.Number("1791799541"), "amount": json.Number("240"),
		"currency_display": "USD", "currency_payment": "ILS", "currency_course": json.Number("3.75"),
		"order_amount": json.Number("64"), "status": json.Number("4"), "refunded": json.Number("40.5"),
		"method": "card", "inst": json.Number("3"), "foreign_card": json.Number("0"), "card_brand": "VISA",
		"test_mode": json.Number("0"),
	}
	maps.Copy(m, txPrivate)
	for k, v := range over {
		if v == nil {
			delete(m, k)
		} else {
			m[k] = v
		}
	}
	return m
}

func txPage(page, next, total int, rows ...map[string]any) allpaytest.Response {
	list := make([]any, 0, len(rows))
	for _, r := range rows {
		list = append(list, r)
	}
	return allpaytest.JSON(map[string]any{
		"date_from": "2026-10-12", "date_to": "2026-10-13", "total_n": total, "page": page, "next_page": next,
		"totals": []any{}, "transactions": list,
	})
}

var (
	txFrom = time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC)
	txTo   = time.Date(2026, 10, 13, 0, 0, 0, 0, time.UTC)
)

func noPrivateData(t *testing.T, what, s string) {
	t.Helper()
	for k, v := range txPrivate {
		if strings.Contains(s, v.(string)) {
			t.Errorf("%s carries %s: %s", what, k, s)
		}
	}
	for _, bad := range []string{"4580", tokKey} {
		if strings.Contains(s, bad) {
			t.Errorf("%s carries %q: %s", what, bad, s)
		}
	}
}

func TestListTransactions_PagesAndRows(t *testing.T) {
	stub, a := tokenStub(t)
	stub.Enqueue("gettransactions",
		txPage(1, 2, 3, txRow(nil), txRow(map[string]any{
			"transaction_id": "5120391", "type": "refund", "parent_transaction_id": json.Number("5120034"),
			"amount": json.Number("-40.10"), "currency_display": "ILS", "currency_course": json.Number("1"),
			"order_amount": nil, "status": nil, "refunded": nil, "foreign_card": json.Number("1"), "test_mode": nil,
			"method": "telepathy", "card_brand": "4580 1234",
		})),
		txPage(2, 0, 3, txRow(map[string]any{"transaction_id": json.Number("9"), "type": "chargeback",
			"amount": json.Number("-199.98999999999998"), "order_id": ""})))

	one, err := a.ListTransactions(t.Context(), txFrom, txTo, 1)
	if err != nil {
		t.Fatal(err)
	}
	if one.Total != 3 || one.NextPage != 2 || len(one.Transactions) != 2 {
		t.Fatalf("page 1: %+v", one)
	}
	pay, refund := one.Transactions[0], one.Transactions[1]
	no, yes, sixtyFour, part := false, true, int64(6400), int64(4050)
	if want := (Transaction{ID: "5120034", Type: "payment", OrderID: tokRef, OccurredAt: time.Unix(1791799541, 0).UTC(),
		AmountMinor: 24000, Currency: "ILS", OrderAmountMinor: &sixtyFour, DisplayCurrency: "USD", Course: "3.75",
		Status: 4, RefundedMinor: &part, Method: "card", CardBrand: "VISA", Installments: 3, ForeignCard: &no,
		TestMode: &no}); !reflect.DeepEqual(pay, want) {
		t.Errorf("payment\n got %+v\nwant %+v", pay, want)
	}
	if want := (Transaction{ID: "5120391", Type: "refund", ParentID: "5120034", OrderID: tokRef,
		OccurredAt: time.Unix(1791799541, 0).UTC(), AmountMinor: -4010, Currency: "ILS", DisplayCurrency: "ILS",
		Course: "1", Installments: 3, ForeignCard: &yes}); !reflect.DeepEqual(refund, want) {
		t.Errorf("refund\n got %+v\nwant %+v", refund, want)
	}
	two, err := a.ListTransactions(t.Context(), txFrom, txTo, 2)
	if err != nil || two.NextPage != 0 || len(two.Transactions) != 1 || two.Transactions[0].AmountMinor != -19999 {
		t.Fatalf("page 2: %+v, %v", two, err)
	}
	dump, _ := json.Marshal([]TransactionPage{one, two})
	noPrivateData(t, "the result", string(dump)+fmt.Sprintf("%+v%+v", one, two))

	reqs := stub.Requests("")
	if len(reqs) != 2 {
		t.Fatalf("%d requests", len(reqs))
	}
	for i, r := range reqs {
		if r.Method != "gettransactions" || r.Mode != "api16" || !r.SignOK || r.Str("date_from") != "2026-10-12" ||
			r.Str("date_to") != "2026-10-13" || r.Str("page") != fmt.Sprint(i+1) || len(r.Body) != 5 {
			t.Errorf("request %d: %+v", i+1, r)
		}
	}
}

func TestListTransactions_EmptyPeriod(t *testing.T) {
	stub, a := tokenStub(t)
	stub.Enqueue("gettransactions", txPage(1, 0, 0))
	got, err := a.ListTransactions(t.Context(), txFrom, txTo, 1)
	if err != nil || got.Total != 0 || got.NextPage != 0 || len(got.Transactions) != 0 {
		t.Errorf("%+v, %v", got, err)
	}
}

// A row that cannot be read exactly names the field and carries none of its
// values; it does not take the good rows of the page with it.
func TestListTransactions_BadRowSaysSo(t *testing.T) {
	for name, over := range map[string]map[string]any{
		"no id":               {"transaction_id": nil},
		"text id":             {"transaction_id": "Dana Private"},
		"zero id":             {"transaction_id": json.Number("0")},
		"no type":             {"type": nil},
		"no ts":               {"ts": nil},
		"date as ts":          {"ts": "2026-10-12 13:05:41"},
		"ts in milliseconds":  {"ts": json.Number("1791799541000")},
		"no amount":           {"amount": nil},
		"empty amount":        {"amount": ""},
		"text amount":         {"amount": "dana.private@example.test"},
		"thousands separator": {"amount": "1,240.00"},
		"half an agora":       {"amount": json.Number("12.345")},
		"not a number":        {"amount": "NaN"},
		"absurd amount":       {"amount": json.Number("1e300")},
		"negative payment":    {"amount": json.Number("-240")},
		"positive refund":     {"type": "refund"},
		"positive chargeback": {"type": "chargeback"},
		"negative revert":     {"type": "chargeback_revert", "amount": json.Number("-1")},
		"no currency":         {"currency_payment": nil},
		"not a currency":      {"currency_payment": "Dana Private"},
	} {
		t.Run(name, func(t *testing.T) {
			stub, a := tokenStub(t)
			stub.Enqueue("gettransactions", txPage(1, 0, 2, txRow(map[string]any{"transaction_id": json.Number("1")}), txRow(over)))
			got, err := a.ListTransactions(t.Context(), txFrom, txTo, 1)
			if err != nil || len(got.Transactions) != 2 {
				t.Fatalf("%+v, %v", got, err)
			}
			good, bad := got.Transactions[0], got.Transactions[1]
			if good.Problem != "" || good.AmountMinor != 24000 {
				t.Errorf("the good row: %+v", good)
			}
			if bad.Problem == "" || bad.OrderID != tokRef ||
				!reflect.DeepEqual(bad, Transaction{Problem: bad.Problem, ID: bad.ID, OrderID: tokRef}) {
				t.Errorf("the bad row must carry its problem, id and order only: %+v", bad)
			}
			noPrivateData(t, "the row", fmt.Sprintf("%+v", bad))
		})
	}
}

// Fields nobody compares never cost a row.
func TestListTransactions_DescriptiveFieldsMayBeUnreadable(t *testing.T) {
	stub, a := tokenStub(t)
	stub.Enqueue("gettransactions", txPage(1, 0, 1, txRow(map[string]any{
		"parent_transaction_id": "0501234567x", "refunded": "some", "order_amount": json.Number("12.345"),
		"currency_course": "n/a", "currency_display": "shekels", "status": "paid",
	})))
	got, err := a.ListTransactions(t.Context(), txFrom, txTo, 1)
	if err != nil || len(got.Transactions) != 1 {
		t.Fatalf("%+v, %v", got, err)
	}
	tx := got.Transactions[0]
	if tx.Problem != "" || tx.AmountMinor != 24000 || tx.Currency != "ILS" {
		t.Errorf("the money must stay readable: %+v", tx)
	}
	if tx.ParentID != "" || tx.RefundedMinor != nil || tx.OrderAmountMinor != nil || tx.Course != "" || tx.DisplayCurrency != "" || tx.Status != 0 {
		t.Errorf("unreadable fields must be empty: %+v", tx)
	}
}

func TestLoginInTestMode(t *testing.T) {
	stub, a := tokenStub(t)
	stub.Enqueue("checkkeys", allpaytest.JSON(map[string]any{"test_mode": 1}), allpaytest.JSON(map[string]any{"test_mode": "0"}),
		allpaytest.JSON(map[string]any{"last_paid_order_id": "-1"}), allpaytest.APIError(3, "Incorrect signature"),
		allpaytest.HTTPFailure(http.StatusBadGateway, "x"), allpaytest.TooManyRequests(5))
	for i, want := range []bool{true, false, false} {
		if got, err := a.LoginInTestMode(t.Context()); err != nil || got != want {
			t.Errorf("answer %d = %v, %v; want %v", i+1, got, err, want)
		}
	}
	if _, err := a.LoginInTestMode(t.Context()); err == nil || errors.Is(err, payments.ErrProviderUnreachable) {
		t.Errorf("a refusal: %v", err)
	}
	if _, err := a.LoginInTestMode(t.Context()); !errors.Is(err, payments.ErrProviderUnreachable) {
		t.Errorf("HTTP 502: %v", err)
	}
	var limited *payments.RateLimitedError
	if _, err := a.LoginInTestMode(t.Context()); !errors.As(err, &limited) {
		t.Errorf("429: %v", err)
	}
	if _, err := New(Config{BaseURL: stub.URL}).LoginInTestMode(t.Context()); err == nil || stub.Count("") != 6 {
		t.Errorf("no credentials must be refused without a call: %v, %d calls", err, stub.Count(""))
	}
}

func TestListTransactions_BadPage(t *testing.T) {
	body := func(over map[string]any) allpaytest.Response {
		r := txPage(1, 0, 1, txRow(nil))
		for k, v := range over {
			if v == nil {
				delete(r.Body, k)
			} else {
				r.Body[k] = v
			}
		}
		return r
	}
	for name, resp := range map[string]allpaytest.Response{
		"another period":       body(map[string]any{"date_from": "2026-10-11"}),
		"another page":         body(map[string]any{"page": 2}),
		"no total":             body(map[string]any{"total_n": nil}),
		"no next page":         body(map[string]any{"next_page": nil}),
		"a page that loops":    body(map[string]any{"next_page": 1}),
		"a page that jumps":    body(map[string]any{"next_page": 3}),
		"no list":              body(map[string]any{"transactions": nil}),
		"list is an object":    body(map[string]any{"transactions": map[string]any{}}),
		"row is text":          body(map[string]any{"transactions": []any{"Dana Private"}}),
		"the same row twice":   txPage(1, 0, 2, txRow(nil), txRow(nil)),
		"empty, not the last":  txPage(1, 2, 5),
		"total is not a count": body(map[string]any{"total_n": -1}),
	} {
		t.Run(name, func(t *testing.T) {
			stub, a := tokenStub(t)
			stub.Enqueue("gettransactions", resp)
			_, err := a.ListTransactions(t.Context(), txFrom, txTo, 1)
			if !errors.Is(err, ErrTransactionsUnreadable) {
				t.Fatalf("err = %v", err)
			}
			noPrivateData(t, "the error", err.Error())
		})
	}
}

func TestListTransactions_Refusals(t *testing.T) {
	stub, a := tokenStub(t)
	stub.Enqueue("gettransactions", allpaytest.TooManyRequests(17), allpaytest.HTTPFailure(http.StatusBadGateway, "dana.private@example.test"),
		allpaytest.HTTPFailure(http.StatusOK, "<html>dana.private@example.test"), allpaytest.APIError(2, "Wrong param value: date_from"))

	_, err := a.ListTransactions(t.Context(), txFrom, txTo, 1)
	var limited *payments.RateLimitedError
	if !errors.As(err, &limited) || limited.RetryAfter != 17*time.Second {
		t.Errorf("429: %v", err)
	}
	for range 2 {
		_, err = a.ListTransactions(t.Context(), txFrom, txTo, 1)
		if !errors.Is(err, payments.ErrProviderUnreachable) || errors.As(err, &limited) {
			t.Errorf("an unreadable answer: %v", err)
		}
		noPrivateData(t, "the error", fmt.Sprint(err))
	}
	_, err = a.ListTransactions(t.Context(), txFrom, txTo, 1)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != 2 {
		t.Errorf("API error: %v", err)
	}
}

func TestListTransactions_WrongPeriodSendsNothing(t *testing.T) {
	stub, a := tokenStub(t)
	for name, c := range map[string][2]time.Time{
		"32 days":   {txFrom, txFrom.AddDate(0, 0, 31)},
		"backwards": {txTo, txFrom},
	} {
		if _, err := a.ListTransactions(t.Context(), c[0], c[1], 1); !errors.Is(err, ErrTransactionPeriod) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := a.ListTransactions(t.Context(), txFrom, txTo, 0); err == nil {
		t.Error("page 0 must be refused")
	}
	if _, err := New(Config{BaseURL: stub.URL}).ListTransactions(t.Context(), txFrom, txTo, 1); err == nil {
		t.Error("no credentials must be refused")
	}
	if n := stub.Count(""); n != 0 {
		t.Errorf("%d requests were sent", n)
	}
	// 31 days, both included, is allowed, over the end of summer time too.
	resp := txPage(1, 0, 0)
	delete(resp.Body, "date_from")
	delete(resp.Body, "date_to")
	stub.Enqueue("gettransactions", resp)
	if _, err := a.ListTransactions(t.Context(), txFrom, txFrom.AddDate(0, 0, 30), 1); err != nil {
		t.Errorf("31 days: %v", err)
	}
}

func TestIsraelDay(t *testing.T) {
	for in, want := range map[string]string{
		"2026-12-20T21:59:59Z": "2026-12-20", // winter, UTC+2
		"2026-12-20T22:00:00Z": "2026-12-21",
		"2026-07-01T20:59:59Z": "2026-07-01", // summer, UTC+3
		"2026-07-01T21:00:00Z": "2026-07-02",
	} {
		at, err := time.Parse(time.RFC3339, in)
		if err != nil {
			t.Fatal(err)
		}
		if got := IsraelDay(at); got.Format(time.RFC3339) != want+"T00:00:00Z" {
			t.Errorf("IsraelDay(%s) = %s, want %s", in, got, want)
		}
	}
}
