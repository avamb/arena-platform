//go:build integration

// scan_against_refund_integration_test.go: a ticket is either let in or
// refunded, never both. Every money decision locks the ticket row before it
// reads the scan state.
//
//	DATABASE_URL=... go test -tags integration -count=1 -p 1 \
//	    ./apps/backend/internal/platform/httpserver/ -run TestScanAgainstRefund_
package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/htickets"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// The door's scan and an operator's cancellation with money returned by hand,
// at the same moment.
func TestScanAgainstRefund_ManualCancelRace(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "RACE")
	_, _, phone := e.passDeviceFor(t, a.org, "Gate", a.session)
	const rounds = 200
	e.exec(t, `INSERT INTO inventory_ledger (session_id, tier_id, capacity_total, capacity_sold) VALUES ($1, $2, $3, $3)`, a.session, a.tier, rounds)
	t.Cleanup(func() {
		_, _ = e.srv.pgxPool.Exec(context.Background(), `DELETE FROM inventory_ledger WHERE session_id = $1`, a.session)
	})
	th := e.srv.ticketsHandler()
	var in, back int
	for i := range rounds {
		ticket, code := e.ticket(t, a.org, a.session, a.tier, "Guest")
		var (
			wg     sync.WaitGroup
			status int
			body   string
			serr   error
			cerr   *htickets.CancelTicketError
		)
		gate := make(chan struct{})
		// The two take different times to reach the ticket: move the
		// cancellation over the scan's whole length.
		early, late := time.Duration(rand.IntN(4000))*time.Microsecond, time.Duration(rand.IntN(50_000))*time.Microsecond
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-gate
			time.Sleep(early)
			status, _, body, serr = e.post(phone, ma13Entry(a.session, code))
		}()
		go func() {
			defer wg.Done()
			<-gate
			time.Sleep(late)
			_, cerr = th.CancelTicketTx(context.Background(), htickets.CancelTicketParams{TicketID: ticket, Reason: "race",
				RefundMode: htickets.RefundModeManual, ActorType: "system", ScanGuard: true})
		}()
		close(gate)
		wg.Wait()
		var resp struct {
			Results []ma13Result `json:"results"`
		}
		if serr != nil || status != http.StatusOK || json.Unmarshal([]byte(body), &resp) != nil || len(resp.Results) != 1 {
			t.Fatalf("round %d: scan = %d %s %v", i, status, body, serr)
		}
		admitted, refunded := resp.Results[0].Verdict == "admitted", cerr == nil
		if cerr != nil && cerr.Code != refunds.CodeTicketScanned {
			t.Fatalf("round %d: cancellation failed: %v", i, cerr)
		}
		if admitted == refunded {
			t.Fatalf("round %d: let in = %v and refunded = %v", i, admitted, refunded)
		}
		if admitted {
			in++
		} else {
			back++
		}
	}
	t.Logf("%d let in, %d refunded", in, back)
	if in == 0 || back == 0 {
		t.Errorf("only one outcome in %d rounds: the two never met", rounds)
	}
}

// openScan marks the ticket as let in on a transaction that is still open.
func openScan(t *testing.T, e *scanEnv, ticket uuid.UUID) pgx.Tx {
	t.Helper()
	tx, err := e.srv.pgxPool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := tx.Exec(context.Background(), `UPDATE tickets SET used_at = now() WHERE id = $1`, ticket); err != nil {
		t.Fatal(err)
	}
	return tx
}

// decidesAfterScan runs decide while a scan of the ticket is being written and
// checks that it waits for the scan.
func decidesAfterScan(t *testing.T, e *scanEnv, ticket uuid.UUID, decide func() error) error {
	t.Helper()
	tx := openScan(t, e, ticket)
	done := make(chan error, 1)
	go func() { done <- decide() }()
	select {
	case err := <-done:
		t.Fatalf("decided (%v) while a scan of the ticket was being written", err)
	case <-time.After(400 * time.Millisecond):
	}
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		return err
	case <-time.After(20 * time.Second):
		t.Fatal("the decision never finished")
		return nil
	}
}

func (e *scanEnv) batch(ticket uuid.UUID) (refunds.BatchResult, error) {
	return e.srv.refundEngine().CreateBatch(context.Background(), refunds.BatchInput{
		OrgID: e.org, OrderID: e.f.order, Items: []refunds.Item{{TicketID: ticket}}, Reason: "race",
		CancelTickets: true, IdempotencyKey: uuid.NewString(),
	})
}

func TestScanAgainstRefund_CancelWaitsForTheScan(t *testing.T) {
	for _, mode := range []string{htickets.RefundModeManual, htickets.RefundModeAutomatic} {
		t.Run(mode, func(t *testing.T) {
			e := newScanEnv(t)
			err := decidesAfterScan(t, e, e.f.tickets[0], func() error {
				if _, cerr := e.srv.ticketsHandler().CancelTicketTx(context.Background(), htickets.CancelTicketParams{TicketID: e.f.tickets[0],
					Reason: "race", RefundMode: mode, ActorType: "system", ScanGuard: true}); cerr != nil {
					return cerr
				}
				return nil
			})
			var cerr *htickets.CancelTicketError
			if !errors.As(err, &cerr) || cerr.Code != refunds.CodeTicketScanned {
				t.Fatalf("cancel after the scan = %v, want %s", err, refunds.CodeTicketScanned)
			}
			if st, _ := e.f.ticket(t, 0); st != "active" {
				t.Errorf("ticket is %s", st)
			}
		})
	}
}

func TestScanAgainstRefund_CreateWaitsForTheScan(t *testing.T) {
	e := newScanEnv(t)
	err := decidesAfterScan(t, e, e.f.tickets[0], func() error { _, err := e.batch(e.f.tickets[0]); return err })
	var rerr *refunds.Error
	if !errors.As(err, &rerr) || rerr.Code != refunds.CodeTicketScanned {
		t.Fatalf("refund after the scan = %v, want %s", err, refunds.CodeTicketScanned)
	}
	if n := e.count(t, `SELECT count(*) FROM refunds WHERE payment_intent_id = $1`, e.f.pay); n != 0 {
		t.Errorf("%d refunds written", n)
	}
}

// The refund was approved before the scan; the claim that sends it to the
// provider waits for the scan and stops. The same for a refund of the whole
// payment, whose tickets are all checked.
func TestScanAgainstRefund_ClaimWaitsForTheScan(t *testing.T) {
	for _, whole := range []bool{false, true} {
		t.Run(map[bool]string{false: "one_ticket", true: "whole_payment"}[whole], func(t *testing.T) {
			e := newScanEnv(t)
			var id uuid.UUID
			if whole {
				if err := e.srv.pgxPool.QueryRow(context.Background(), `INSERT INTO refunds (payment_intent_id, org_id, order_id, amount, currency, reason, state, settlement, provider, approved_at)
					VALUES ($1, $2, $3, 5000, 'EUR', 'race', 'provider_pending', 'provider', 'stripe', now()) RETURNING id`,
					e.f.pay, e.org, e.f.order).Scan(&id); err != nil {
					t.Fatal(err)
				}
			} else {
				res, err := e.batch(e.f.tickets[1])
				if err != nil {
					t.Fatal(err)
				}
				id = res.Refunds[0].ID
				e.exec(t, `UPDATE refunds SET state = 'provider_pending', approved_at = now() WHERE id = $1`, id)
			}
			if err := decidesAfterScan(t, e, e.f.tickets[1], func() error {
				_, err := e.srv.refundEngine().Drive(context.Background(), id)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if n := e.calls.Load(); n != 0 {
				t.Errorf("%d calls to the provider for a scanned ticket", n)
			}
			if n := e.count(t, `SELECT count(*) FROM refunds WHERE id = $1 AND state = 'failed' AND failure_code = 'ticket_scanned'`, id); n != 1 {
				t.Error("the refund was not stopped")
			}
		})
	}
}

// The Bil24 gate reads the ticket's status and marks its barcode under the
// ticket's lock: a scan sent while the ticket is being cancelled waits and is
// refused; the answers of the protocol stay as they were.
func TestScanAgainstRefund_Bil24ScanWaitsForTheCancellation(t *testing.T) {
	ctx := context.Background()
	e := newScanEnv(t)
	gate := New(Options{Config: e.srv.cfg, Pool: e.srv.pool, PgxPool: e.srv.pgxPool, WorkerPool: e.srv.pgxPool,
		Auth: e.srv.stub, Verifier: e.srv.verifier, Bil24CompatEnabled: true})
	var codes [2]string
	for i, ticket := range e.f.tickets {
		codes[i] = "SAR-" + uuid.NewString()
		e.exec(t, `INSERT INTO barcodes (authority_id, external_ref, ticket_id, status)
			SELECT id, $1, $2, 'active' FROM barcode_authorities WHERE type = 'platform' ORDER BY created_at LIMIT 1`, codes[i], ticket)
	}
	t.Cleanup(func() {
		_, _ = e.srv.pgxPool.Exec(ctx, `DELETE FROM barcodes WHERE ticket_id = ANY($1)`, e.f.tickets[:])
	})
	scan := func(i int) (int, map[string]any) {
		m := decodeBil24Response(t, postBil24(gate, `{"command":"SCAN_TICKET","ticketId":"`+codes[i]+`"}`))
		rc, _ := m["resultCode"].(float64)
		return int(rc), m
	}

	tx, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := refunds.LockTicketTx(ctx, tx, e.f.tickets[0]); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		rc   int
		body map[string]any
	}
	done := make(chan answer, 1)
	go func() { rc, m := scan(0); done <- answer{rc, m} }()
	select {
	case a := <-done:
		t.Fatalf("answered %v while the ticket was being cancelled", a.body)
	case <-time.After(400 * time.Millisecond):
	}
	if _, err := tx.Exec(ctx, `UPDATE tickets SET status = 'cancelled', cancelled_at = now() WHERE id = $1`, e.f.tickets[0]); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if a := <-done; a.rc != ResultCodeInvalidRequest {
		t.Fatalf("scan of the cancelled ticket = %v, want %d", a.body, ResultCodeInvalidRequest)
	}
	if n := e.count(t, `SELECT count(*) FROM barcodes WHERE external_ref = $1 AND status = 'active' AND scanned_at IS NULL`, codes[0]); n != 1 {
		t.Error("a refused scan marked the barcode")
	}

	if rc, m := scan(1); rc != 0 || m["scanStatus"] != "OK" || m["scannedAt"] == nil {
		t.Fatalf("first scan = %v", m)
	}
	if rc, m := scan(1); rc != ResultCodeInvalidRequest {
		t.Fatalf("second scan = %v", m)
	}
	if n := e.count(t, `SELECT count(*) FROM barcodes WHERE external_ref = $1 AND status = 'scanned'`, codes[1]); n != 1 {
		t.Error("the scan was not recorded")
	}
}

// The extra payment of an order bought none of its tickets: they may be
// scanned, and its money still goes back.
func TestRefundOfExtraPayment_ScannedTicketsDoNotBlockIt(t *testing.T) {
	ctx := context.Background()
	e := newScanEnv(t)
	e.exec(t, `UPDATE checkout_sessions SET payment_intent_id = $2 WHERE id = $1`, e.f.cs, e.f.pay.String())
	e.exec(t, `UPDATE tickets SET used_at = now() WHERE order_id = $1`, e.f.order)
	var extra, id uuid.UUID
	if err := e.srv.pgxPool.QueryRow(ctx, `INSERT INTO payment_intents (checkout_session_id, org_id, provider, provider_payment_id, provider_charge_ref, amount, currency, state, succeeded_at)
		VALUES ($1, $2, 'stripe', $3, $4, 5000, 'EUR', 'succeeded', now()) RETURNING id`,
		e.f.cs, e.org, "cs_sar_"+uuid.NewString(), "pi_sar_"+uuid.NewString()[:8]).Scan(&extra); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = e.srv.pgxPool.Exec(ctx, `DELETE FROM refunds WHERE payment_intent_id = $1`, extra) })
	engine := e.srv.refundEngine()
	if _, scanned, err := engine.ScannedTicketOfPayment(ctx, e.f.pay); err != nil || !scanned {
		t.Fatalf("the paying payment: scanned %v, %v", scanned, err)
	}
	if _, scanned, err := engine.ScannedTicketOfPayment(ctx, extra); err != nil || scanned {
		t.Fatalf("the extra payment: scanned %v, %v", scanned, err)
	}
	if err := e.srv.pgxPool.QueryRow(ctx, `INSERT INTO refunds (payment_intent_id, org_id, amount, currency, reason, state, settlement, provider, approved_at)
		VALUES ($1, $2, 5000, 'EUR', 'extra', 'provider_pending', 'provider', 'stripe', now()) RETURNING id`, extra, e.org).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, scanned, err := engine.ScannedTicketForRefund(ctx, id); err != nil || scanned {
		t.Fatalf("the refund of the extra payment: scanned %v, %v", scanned, err)
	}
	r, err := engine.Drive(ctx, id)
	if err != nil || r.State != refunds.StateSucceeded || e.calls.Load() != 1 {
		t.Fatalf("refund = %s after %d calls, %v", r.State, e.calls.Load(), err)
	}
	if n := e.count(t, `SELECT count(*) FROM tickets t JOIN orders o ON o.id = t.order_id WHERE o.id = $1 AND o.status = 'paid' AND t.status = 'active' AND NOT t.review_hold`, e.f.order); n != 2 {
		t.Errorf("%d good tickets of a paid order, want 2", n)
	}
}
