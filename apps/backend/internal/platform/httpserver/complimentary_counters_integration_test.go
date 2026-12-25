//go:build integration

// complimentary_counters_integration_test.go — revoking an invitation batch
// gives the session counter back exactly the places it released: once for
// parallel requests, and nothing for a ticket cancelled before.
package httpserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/google/uuid"
)

func complCountersIssue(t *testing.T, e *invE2E, batch string, qty int) (issuance uuid.UUID, tickets []uuid.UUID) {
	t.Helper()
	recipients := make([]string, qty)
	for i := range recipients {
		recipients[i] = e.email(fmt.Sprintf("%s%d", batch, i))
	}
	code, raw := e.call(ecOwnerTG, http.MethodPost, "/v1/organizations/"+e.seed.orgID.String()+"/complimentary", map[string]any{
		"session_id": e.seed.session, "tier_id": e.seed.vip, "qty": qty, "batch_id": batch + e.seed.suffix, "recipients": recipients,
	})
	if code != http.StatusCreated {
		t.Fatalf("issue %s: %d %s", batch, code, raw)
	}
	var out struct {
		Issuance struct{ ID uuid.UUID }   `json:"issuance"`
		Tickets  []struct{ ID uuid.UUID } `json:"tickets"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	for _, x := range out.Tickets {
		tickets = append(tickets, x.ID)
	}
	return out.Issuance.ID, tickets
}

func complCountersWant(t *testing.T, e *invE2E, step string, want int) {
	t.Helper()
	ledger := e.count(`SELECT capacity_sold FROM inventory_ledger WHERE session_id=$1 AND tier_id IS NULL`, e.seed.session)
	places := e.count(`SELECT count(*) FROM session_seats WHERE session_id=$1 AND status='sold'`, e.seed.session)
	if ledger != want || places != want {
		t.Errorf("%s: counter = %d, sold places = %d, want both %d", step, ledger, places, want)
	}
}

func TestComplimentaryRevoke_AfterOneCancelledTicket_KeepsCounter(t *testing.T) {
	e := newInviteE2E(t)
	_, keep := complCountersIssue(t, e, "keep", 2)
	batch, tickets := complCountersIssue(t, e, "batch", 3)
	cancel := func(id uuid.UUID) {
		t.Helper()
		if code, raw := e.call(ecOwnerTG, http.MethodPost, "/v1/tickets/"+id.String()+"/cancel",
			map[string]string{"reason": "test", "refund_mode": "none"}); code != http.StatusOK {
			t.Errorf("cancel: %d %s", code, raw)
		}
	}
	cancel(tickets[0])
	complCountersWant(t, e, "one cancelled", 4)
	code, raw := e.call(ecOwnerTG, http.MethodPost, "/v1/complimentary/"+batch.String()+"/revoke", map[string]string{})
	var out struct {
		TicketsRevoked int `json:"tickets_revoked"`
	}
	_ = json.Unmarshal(raw, &out)
	if code != http.StatusOK || out.TicketsRevoked != 2 {
		t.Fatalf("revoke: %d %s, want 200 with two tickets", code, raw)
	}
	complCountersWant(t, e, "batch revoked", 2)
	if n := e.count(`SELECT count(*) FROM tickets WHERE id=$1 AND status='cancelled'`, tickets[0]); n != 1 {
		t.Error("a cancelled ticket must stay cancelled")
	}
	for i, id := range keep {
		cancel(id)
		complCountersWant(t, e, "a later cancellation", 1-i)
	}
}

func TestComplimentaryRevoke_ParallelRequests_ReleaseOnce(t *testing.T) {
	e := newInviteE2E(t)
	complCountersIssue(t, e, "keep", 3)
	batch, _ := complCountersIssue(t, e, "batch", 2)
	codes := make([]int, 6)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i], _ = e.call(ecOwnerTG, http.MethodPost, "/v1/complimentary/"+batch.String()+"/revoke", map[string]string{})
		}()
	}
	wg.Wait()
	ok := 0
	for _, c := range codes {
		switch c {
		case http.StatusOK:
			ok++
		case http.StatusConflict:
		default:
			t.Errorf("answers = %v, want one 200 and 409 for the rest", codes)
		}
	}
	if ok != 1 {
		t.Errorf("answers = %v, want exactly one 200", codes)
	}
	complCountersWant(t, e, "after parallel requests", 3)
}

func TestComplimentaryRevoke_ScannedTicket_FlagIsKept(t *testing.T) {
	e := newInviteE2E(t)
	batch, tickets := complCountersIssue(t, e, "scan", 2)
	if e.count(`WITH u AS (UPDATE tickets SET used_at=now() WHERE id=$1 RETURNING 1) SELECT count(*) FROM u`, tickets[1]) != 1 {
		t.Fatal("mark used")
	}
	if code, raw := e.call(ecOwnerTG, http.MethodPost, "/v1/complimentary/"+batch.String()+"/revoke", map[string]string{}); code != http.StatusConflict {
		t.Fatalf("revoke of a used batch: %d %s", code, raw)
	}
	if e.count(`SELECT count(*) FROM complimentary_issuances WHERE id=$1 AND status='manual_review'`, batch) != 1 {
		t.Error("the manual_review flag must be saved although the answer is 409")
	}
	complCountersWant(t, e, "a refused revoke", 2)
}
