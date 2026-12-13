package refunds

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// normalizePredicate drops the table alias and the whitespace, so the
// aliased hand copies of the budget rule compare with the unqualified one.
func normalizePredicate(sql, alias string) string {
	if alias != "" {
		sql = strings.ReplaceAll(sql, alias+".", "")
	}
	return regexp.MustCompile(`\s+`).ReplaceAllString(sql, "")
}

// The budget rule is written out by hand where the refunds row has an alias
// (the queue's "retry is blocked" flag, the review-hold clear). Each copy must
// say exactly what countsAgainstBudgetSQL says: the rule has changed several
// times, and a copy that drifts makes the screen disagree with the engine.
func TestBudgetPredicate_HandCopiesMatchTheEngine(t *testing.T) {
	want := normalizePredicate(countsAgainstBudgetSQL, "")
	live := normalizePredicate(`state NOT IN ('failed', 'rejected') AND `, "")
	for name, copy := range map[string]string{
		"list.go liveAgainstBudget":           normalizePredicate(liveAgainstBudget, "o"),
		"unattributed.go unattributedLiveSQL": normalizePredicate(unattributedLiveSQL, "r"),
	} {
		if copy != live+want {
			t.Errorf("%s drifted from countsAgainstBudgetSQL:\n got %s\nwant %s", name, copy, live+want)
		}
	}
	for _, part := range []string{"providerISNOTNULL", failureReversedAfterSuccess, failureFailedAfterAcceptance} {
		if !strings.Contains(want, part) {
			t.Errorf("countsAgainstBudgetSQL lacks %q", part)
		}
	}
}

// The flat routes' payment sum (gen.SumNonFailedRefundsByIntent, written by
// hand) must add the external refunds of the payment's order with the same
// text the engine adds (task 19), and so must the queue's retry verdict.
func TestBudgetPredicate_ExternalRefundsCountAgainstThePayment(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "adapters", "postgres", "gen", "refunds.sql.go"))
	if err != nil {
		t.Fatal(err)
	}
	src := strings.ReplaceAll(string(raw), "\r\n", "\n")
	start := strings.Index(src, "const sumNonFailedRefundsByIntent")
	if start < 0 {
		t.Fatal("gen.SumNonFailedRefundsByIntent not found")
	}
	end := strings.Index(src[start:], "`\n")
	query := normalizePredicate(src[start:start+end], "")
	if want := normalizePredicate(externalOnPaymentSQL("$1"), ""); !strings.Contains(query, want) {
		t.Errorf("gen.SumNonFailedRefundsByIntent does not add the external refunds:\n got %s\nwant it to contain %s", query, want)
	}
	if want := normalizePredicate(countsAgainstBudgetSQL, ""); !strings.Contains(query, want) {
		t.Errorf("gen.SumNonFailedRefundsByIntent drifted from countsAgainstBudgetSQL:\n got %s", query)
	}
	if !strings.Contains(normalizePredicate(retryBlockedColumn, ""), normalizePredicate(externalOnPaymentListSQL, "")) {
		t.Error("list.go retryBlockedColumn does not add the external refunds of the payment")
	}
}
