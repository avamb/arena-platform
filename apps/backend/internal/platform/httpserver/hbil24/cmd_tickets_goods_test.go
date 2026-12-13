package hbil24

// cmd_tickets_goods_test.go — SCAN_TICKET meets a ticket of a category whose
// tickets do not admit (migration 0238): -2, barcode left unscanned. When the
// flag cannot be read the gate cannot know, so it answers -99 (retry) and
// still leaves the barcode unscanned.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

type fakeScanWithGoods struct {
	*fakeScanQ
	goods map[uuid.UUID]bool
	err   error
}

func (f *fakeScanWithGoods) ListNonAdmittingTierIDs(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	if f.err != nil {
		return nil, f.err
	}
	out := map[uuid.UUID]bool{}
	for _, id := range ids {
		if f.goods[id] {
			out[id] = true
		}
	}
	return out, nil
}

func buildGoodsScanHandler(t *testing.T, code string, goods bool, readErr error) (*Handler, *fakeScanWithGoods) {
	t.Helper()
	settings, err := json.Marshal(map[string]any{
		"gateway": map[string]any{"enabled": true, "token_hash": mustBcryptHash(t, "wp-secret")},
	})
	if err != nil {
		t.Fatal(err)
	}
	channel := gen.SalesChannelRow{ID: uuid.New(), OrgID: uuid.New(), DisplayNumber: 1271, Name: "wp", Settings: settings}
	ticketID, sessionID, tierID := uuid.New(), uuid.New(), uuid.New()
	scanQ := &fakeScanWithGoods{
		fakeScanQ: &fakeScanQ{
			barcodesByRef: map[string]gen.BarcodeRow{code: {ID: uuid.New(), TicketID: &ticketID, ExternalRef: code, Status: "active"}},
			ticketsByID:   map[uuid.UUID]gen.TicketRow{ticketID: {ID: ticketID, SessionID: sessionID, TierID: &tierID, Status: "active"}},
		},
		goods: map[uuid.UUID]bool{tierID: goods},
		err:   readErr,
	}
	h := New(nil, nil, nil, nil, nil, nil, nil, nil,
		ReservationDeps{CtxQ: &fakeSessOrg{byID: map[uuid.UUID]uuid.UUID{sessionID: channel.OrgID}}},
		slog.New(slog.NewJSONHandler(io.Discard, nil)),
	).WithRequireToken(true).
		WithChannelLookup(&fakeChannelLookup{byDisplayNumber: map[int64]gen.SalesChannelRow{1271: channel}}).
		WithScanQuerier(scanQ)
	return h, scanQ
}

func TestBil24_ScanTicket_Goods(t *testing.T) {
	const code = "2100000000999"
	body := `{"command":"SCAN_TICKET","fid":"1271","token":"wp-secret","ticketId":"` + code + `"}`
	for _, tc := range []struct {
		name    string
		goods   bool
		readErr error
		want    int
		status  string
	}{
		{"an entry ticket admits", false, nil, ResultCodeOK, "scanned"},
		{"goods do not admit", true, nil, ResultCodeInvalidRequest, "active"},
		{"an unreadable flag admits nobody", true, errors.New("db down"), ResultCodeInternalError, "active"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, scanQ := buildGoodsScanHandler(t, code, tc.goods, tc.readErr)
			resp := postJSON(t, h, body)
			if rc := mustResultCode(t, resp); rc != tc.want {
				t.Fatalf("resultCode = %d, want %d; resp=%v", rc, tc.want, resp)
			}
			if st := scanQ.barcodesByRef[code].Status; st != tc.status {
				t.Fatalf("barcode status = %q, want %q", st, tc.status)
			}
		})
	}
}
