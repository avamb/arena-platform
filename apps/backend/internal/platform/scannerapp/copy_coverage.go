package scannerapp

// coverageProof is deliberately private and is not exposed over HTTP. The
// inputs must come from a verified, device/session-bound cursor and a receipt
// loaded from trusted server storage, never from client-provided numbers.
// A separate non-reused lineage is required to invalidate proofs after a
// database restore; matching xids alone cannot establish that property.
type coverageProof struct {
	cursorXID, cursorID           int64
	receiptXID, receiptID         int64
	cursorScope, receiptScope     string
	cursorLineage, receiptLineage string
	complete                      bool
	// The epoch/state model must establish this separately from ordering.
	factRepresented bool
}

// coversReceipt checks journal ordering after the caller has verified the
// signature, scope, pairing, session, database lineage and completed every
// page. The caller must also prove that the copied ticket and overlay are
// committed atomically before acting on the result.
func coversReceipt(p coverageProof) bool {
	if !p.complete || !p.factRepresented || p.cursorXID <= 0 || p.cursorID < 0 ||
		p.receiptXID <= 0 || p.receiptID <= 0 ||
		p.cursorScope == "" || p.cursorScope != p.receiptScope ||
		p.cursorLineage == "" || p.cursorLineage != p.receiptLineage {
		return false
	}
	return p.receiptXID < p.cursorXID ||
		p.receiptXID == p.cursorXID && p.receiptID <= p.cursorID
}
