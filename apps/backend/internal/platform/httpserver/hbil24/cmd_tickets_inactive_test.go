package hbil24

import (
	"testing"

	"github.com/google/uuid"
)

// buildScanTicketStatusHandler wires a SCAN_TICKET handler whose barcode is
// 'active' but whose ticket carries the given status.
func buildScanTicketStatusHandler(t *testing.T, ticketStatus string, withCtxQ bool) *Handler {
	t.Helper()
	org := uuid.New()
	tokenHash := mustBcryptHash(t, "wp-secret")
	h, ticketID := buildScanCrossOrgHandler(t, org, org, tokenHash, "INACTIVE-1")
	scanQ := h.scanQ.(*fakeScanQ)
	tk := scanQ.ticketsByID[ticketID]
	tk.Status = ticketStatus
	scanQ.ticketsByID[ticketID] = tk
	if !withCtxQ {
		h.resDeps = ReservationDeps{}
	}
	return h
}

const scanInactiveBody = `{"command":"SCAN_TICKET","fid":"1271","token":"wp-secret","ticketId":"INACTIVE-1"}`

// A cancelled ticket whose barcode is still 'active' must not be admitted.
func TestBil24_ScanTicket_CancelledTicketActiveBarcode_Refused(t *testing.T) {
	for _, withCtxQ := range []bool{true, false} {
		for _, st := range []string{"cancelled", "transferred"} {
			h := buildScanTicketStatusHandler(t, st, withCtxQ)
			resp := postJSON(t, h, scanInactiveBody)
			if rc := mustResultCode(t, resp); rc != ResultCodeInvalidRequest {
				t.Fatalf("status=%s ctxq=%v: want %d, got %d; resp=%v", st, withCtxQ, ResultCodeInvalidRequest, rc, resp)
			}
			if _, has := resp["scanStatus"]; has {
				t.Errorf("status=%s: must not carry scanStatus OK: %v", st, resp)
			}
		}
	}
}

// An active ticket still passes.
func TestBil24_ScanTicket_ActiveTicket_StillAdmitted(t *testing.T) {
	h := buildScanTicketStatusHandler(t, "active", true)
	if rc := mustResultCode(t, postJSON(t, h, scanInactiveBody)); rc != ResultCodeOK {
		t.Fatalf("active ticket must be admitted, got %d", rc)
	}
}
