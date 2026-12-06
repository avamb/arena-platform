package scannerapp

import "testing"

func TestCoverageRequiresCompletedBoundCursor(t *testing.T) {
	base := coverageProof{cursorXID: 10, cursorID: 5, receiptXID: 10,
		receiptID: 5, cursorScope: "scope", receiptScope: "scope",
		cursorLineage: "lineage", receiptLineage: "lineage", complete: true}
	base.factRepresented = true
	if !coversReceipt(base) {
		t.Fatal("matching completed cursor must cover the receipt")
	}
	cases := []struct {
		name string
		edit func(*coverageProof)
	}{
		{"more pages", func(p *coverageProof) { p.complete = false }},
		{"recorded but not projected", func(p *coverageProof) { p.factRepresented = false }},
		{"scope", func(p *coverageProof) { p.receiptScope = "other" }},
		{"missing lineage", func(p *coverageProof) { p.cursorLineage = ""; p.receiptLineage = "" }},
		{"restore", func(p *coverageProof) { p.receiptLineage = "older" }},
		{"earlier id", func(p *coverageProof) { p.cursorID = 4 }},
		{"earlier xid", func(p *coverageProof) { p.cursorXID = 9; p.cursorID = 99 }},
		{"invalid receipt", func(p *coverageProof) { p.receiptID = 0 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := base
			tc.edit(&p)
			if coversReceipt(p) {
				t.Fatal("ambiguous proof must not cover the receipt")
			}
		})
	}
	horizon := base
	horizon.cursorXID = 11
	horizon.cursorID = 0
	if !coversReceipt(horizon) {
		t.Fatal("later initial horizon covers earlier receipt")
	}
}
