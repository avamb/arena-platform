//go:build integration

// hold_page_guard_integration_test.go — review findings of spec 67 stage T5,
// through the real router with only Stripe stubbed:
//
//   - the hosted fallback whose new page is created while hold.close_payment
//     claims the hold answers 409 hold.expired, records nothing and expires
//     the new page at Stripe; no page is created in the last minute;
//   - /paying, extend and hold.close_payment's Release on one hold at the
//     same time, 20 rounds: one lock order, so no deadlock reaches a caller
//     and no 5xx.
package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/holdclose"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/holdpolicy"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/txretry"
)

func TestHoldCheckout_FallbackRacingClaimedCloseIs409(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	f := newSeatHoldFixture(t, ctx, pool, "hfr")
	defer f.cleanup()
	stripe := newStubStripe(t)
	srv := buildEmbeddedServer(t, pool, stripe.baseURL(), true)

	code, out, body := postHoldStart(t, srv, f, map[string]any{
		"capabilities": []string{"stripe_elements"},
		"buyer":        map[string]any{"email": f.buyerMail, "name": "Fallback Hold Buyer", "phone": f.buyerPhone},
	})
	if code != http.StatusCreated || out["payment"] == nil {
		t.Fatalf("embedded start with hold_token = %d %s", code, body)
	}
	token, _ := out["checkout_token"].(string)
	csID, _ := out["checkout_session"].(map[string]any)["id"].(string)
	intents := intentsOf(t, ctx, pool, csID)
	if len(intents) != 1 || intents[0].ProviderPaymentID == nil {
		t.Fatalf("intents after start = %+v", intents)
	}
	embedded := *intents[0].ProviderPaymentID
	if page := pageExpiresOf(t, ctx, pool, csID); page == nil {
		t.Fatal("the embedded attempt has no page_expires_at")
	}

	// Less than a minute left on the hold: no new page at all.
	if _, err := pool.Exec(ctx, `UPDATE reservations SET expires_at = now() + interval '30 seconds' WHERE id = $1`, f.reservationID); err != nil {
		t.Fatal(err)
	}
	created := len(stripe.sessions)
	if code, out := postHostedFallback(t, srv, token); code != http.StatusConflict || prepErrCode(out) != "hold.expired" {
		t.Fatalf("fallback in the last minute = %d %v, want 409 hold.expired", code, out)
	}
	if len(stripe.sessions) != created || len(stripe.expired()) != 0 {
		t.Fatalf("the last-minute fallback reached Stripe: %d sessions, expired %v", len(stripe.sessions)-created, stripe.expired())
	}
	if _, err := pool.Exec(ctx, `UPDATE reservations SET expires_at = now() + interval '10 minutes' WHERE id = $1`, f.reservationID); err != nil {
		t.Fatal(err)
	}

	// hold.close_payment claims the hold while Stripe creates the hosted page.
	var hosted string
	stripe.onHostedCreate = func(id string) {
		hosted = id
		if _, err := pool.Exec(context.Background(), `UPDATE reservations SET closing_started_at = now() WHERE id = $1`, f.reservationID); err != nil {
			t.Errorf("claim the hold: %v", err)
		}
	}
	code, out = postHostedFallback(t, srv, token)
	stripe.onHostedCreate = nil
	if code != http.StatusConflict || prepErrCode(out) != "hold.expired" {
		t.Fatalf("fallback racing the close = %d %v, want 409 hold.expired", code, out)
	}
	if hosted == "" {
		t.Fatal("no hosted page was created")
	}
	expired := map[string]bool{}
	for _, id := range stripe.expired() {
		expired[id] = true
	}
	if !expired[embedded] || !expired[hosted] {
		t.Fatalf("expired at Stripe = %v, want the embedded %s and the new hosted %s", stripe.expired(), embedded, hosted)
	}
	if _, err := gen.New(pool).GetPaymentIntentByProviderID(ctx, hosted); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("the refused hosted page was recorded: %v", err)
	}
	for _, pi := range intentsOf(t, ctx, pool, csID) {
		if pi.FailureCode != nil && *pi.FailureCode == "superseded" {
			t.Fatalf("the embedded attempt was marked superseded by a page that was refused")
		}
	}
}

// holdLockOrderServer is the embedded server with the hold routes on.
func holdLockOrderServer(t *testing.T, pool *pgxpool.Pool, stripeBase string) *Server {
	t.Helper()
	return buildHostedCheckoutServer(t, pool, stripeBase, func(c *config.Config) {
		c.StripeElementsEnabled = true
		c.APIPublicURL = embeddedAPIBase
		c.HoldOnClickEnabled = true
		c.HoldVisitorKey = phVisitorKey
		c.PublicFeedTokenRateLimit = 100000
		c.PublicCheckoutTokenRateLimit = 100000
		c.PublicAPIIPRateLimit = 100000
	})
}

// newRoundHold holds S-A-1 and S-A-2 again as a hold of the click and makes it
// the fixture's hold.
func (f *seatHoldFixture) newRoundHold(t *testing.T, ctx context.Context) {
	t.Helper()
	q := gen.New(f.pool)
	res, err := hcheckout.CreateSeatedHold(ctx, f.pool, q, hcheckout.SeatedHoldInput{
		OrgID: f.orgID, ChannelID: f.channelID, SessionID: f.sessionID,
		SeatKeys: []string{"S-A-1", "S-A-2"}, ExpiresAt: time.Now().UTC().Add(10 * time.Minute),
	})
	if err != nil {
		t.Fatalf("create hold: %v", err)
	}
	token := "ht_" + uuid.NewString()
	policy, _ := json.Marshal(holdpolicy.Default())
	if _, err := f.pool.Exec(ctx, `UPDATE reservations
		SET hold_token_hash = $2, select_deadline = expires_at, hold_policy = $3::jsonb
		WHERE id = $1`, res.Reservation.ID, holdpolicy.HashHoldToken(token), string(policy)); err != nil {
		t.Fatalf("mark hold: %v", err)
	}
	f.holdToken, f.reservationID = token, res.Reservation.ID
}

// claimForClose writes the closing mark as hold.close_payment's claim does,
// without its "past expires_at" condition: the race is with a live hold.
func claimForClose(ctx context.Context, pool *pgxpool.Pool, id uuid.UUID) (time.Time, bool, error) {
	var mark time.Time
	err := pool.QueryRow(ctx, `UPDATE reservations SET closing_started_at = now()
		WHERE id = $1 AND state IN ('draft', 'active') AND closing_started_at IS NULL
		  AND (paying_until IS NULL OR paying_until <= now())
		RETURNING closing_started_at`, id).Scan(&mark)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	return mark, err == nil, err
}

func TestHoldPaymentPathsLockIntentBeforeCheckout(t *testing.T) {
	pool := integrationPool(t)
	for _, path := range []string{"release", "fallback_without_products"} {
		t.Run(path, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			f := newSeatHoldFixture(t, ctx, pool, "hpl")
			defer f.cleanup()
			srv := holdLockOrderServer(t, pool, newStubStripe(t).baseURL())
			code, out, body := postHoldStart(t, srv, f, map[string]any{
				"capabilities": []string{"stripe_elements"},
				"buyer":        map[string]any{"email": f.buyerMail, "name": "Hold Buyer", "phone": f.buyerPhone},
			})
			if code != http.StatusCreated || out["payment"] == nil {
				t.Fatalf("embedded start = %d %s", code, body)
			}
			token := out["checkout_token"].(string)
			csID := out["checkout_session"].(map[string]any)["id"].(string)
			pi := intentsOf(t, ctx, pool, csID)[0]
			var mark time.Time
			if path == "release" {
				var ok bool
				var err error
				mark, ok, err = claimForClose(ctx, pool, f.reservationID)
				if err != nil || !ok {
					t.Fatalf("claim for close: ok=%v, error %v", ok, err)
				}
			}

			// Hold the intent as a webhook would. Observe the first wait
			// before checking that the checkout and hold are still available.
			blocker, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			defer func() {
				_ = blocker.Rollback(context.Background())
				wg.Wait()
			}()
			if _, err := gen.New(blocker).GetPaymentIntentByIDForUpdate(ctx, pi.ID); err != nil {
				t.Fatal(err)
			}
			var released bool
			var releaseErr error
			wg.Go(func() {
				if path == "release" {
					released, releaseErr = holdclose.NewPGStore(pool).Release(ctx, f.reservationID, mark, []uuid.UUID{pi.ID})
					return
				}
				code, out = postHostedFallback(t, srv, token)
			})
			pid := int64(blocker.Conn().PgConn().PID())
			waitCtx, stop := context.WithTimeout(ctx, 5*time.Second)
			defer stop()
			tick := time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
			for {
				var waiting bool
				if err := pool.QueryRow(waitCtx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
					WHERE wait_event_type = 'Lock' AND query ILIKE '%payment_intents%'
					  AND $1::integer = ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting); err != nil {
					t.Fatalf("wait for %s to lock the intent: %v", path, err)
				}
				if waiting {
					break
				}
				select {
				case <-waitCtx.Done():
					t.Fatalf("%s did not wait for the intent", path)
				case <-tick.C:
				}
			}
			if _, err := blocker.Exec(ctx, `SELECT id FROM checkout_sessions WHERE id = $1 FOR UPDATE NOWAIT`, csID); err != nil {
				t.Fatalf("%s locked the checkout before the intent: %v", path, err)
			}
			if _, err := blocker.Exec(ctx, `SELECT id FROM reservations WHERE id = $1 FOR UPDATE NOWAIT`, f.reservationID); err != nil {
				t.Fatalf("%s locked the hold before the intent: %v", path, err)
			}
			if err := blocker.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			wg.Wait()
			if path == "release" {
				if releaseErr != nil || !released {
					t.Fatalf("release: released=%v, error %v", released, releaseErr)
				}
			} else if code != http.StatusOK {
				t.Fatalf("fallback = %d %v; want 200", code, out)
			}
		})
	}
}

func TestHoldLockOrder_PayingExtendReleaseConcurrent(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	f := newSeatHoldFixture(t, ctx, pool, "hlo")
	defer f.cleanup()
	stripe := newStubStripe(t)
	srv := holdLockOrderServer(t, pool, stripe.baseURL())
	store := holdclose.NewPGStore(pool)
	providers := []string{"stripe"}

	releasedRounds, payingOK, extendOK := 0, 0, 0
	for round := 0; round < 20; round++ {
		if round > 0 {
			f.newRoundHold(t, ctx)
		}
		code, _, body := postHoldStart(t, srv, f, preparedHold)
		if code != http.StatusCreated {
			t.Fatalf("round %d: prepared start = %d %s", round, code, body)
		}
		var start prepareAnswer
		if err := json.Unmarshal(body, &start); err != nil {
			t.Fatal(err)
		}
		// Inside the extend window, so extend really writes.
		if _, err := pool.Exec(ctx, `UPDATE reservations SET expires_at = now() + interval '50 seconds' WHERE id = $1`, f.reservationID); err != nil {
			t.Fatal(err)
		}
		listed, err := store.OpenIntents(ctx, f.reservationID, providers)
		if err != nil || len(listed) != 1 {
			t.Fatalf("round %d: open intents = %v, %v", round, listed, err)
		}
		ids := []uuid.UUID{listed[0].PaymentIntentID}

		var (
			wg                     sync.WaitGroup
			gate                   = make(chan struct{})
			payingCode, extendCode int
			released               bool
			releaseErr             error
		)
		wg.Add(3)
		go func() {
			defer wg.Done()
			<-gate
			payingCode, _, _ = postJSON(t, srv, "/v1/public/checkout/"+start.CheckoutToken+"/paying", nil)
		}()
		go func() {
			defer wg.Done()
			<-gate
			extendCode, _, _ = phCall(t, srv, http.MethodPost, "/v1/public/holds/"+f.holdToken+"/extend", nil, "")
		}()
		go func() {
			defer wg.Done()
			<-gate
			// A different head start each round, so the close sometimes
			// lands before and sometimes after the routes.
			time.Sleep(time.Duration(round%5) * 2 * time.Millisecond)
			mark, ok, err := claimForClose(ctx, pool, f.reservationID)
			if err != nil {
				releaseErr = err
				return
			}
			if !ok {
				return
			}
			released, releaseErr = store.Release(ctx, f.reservationID, mark, ids)
			if releaseErr == nil && !released {
				// Not released (a /paying won): take the claim back as the job does.
				releaseErr = gen.New(pool).ClearHoldCloseMark(ctx, f.reservationID, mark)
			}
		}()
		close(gate)
		wg.Wait()

		if payingCode != http.StatusOK && payingCode != http.StatusConflict {
			t.Fatalf("round %d: /paying = %d, want 200 or 409", round, payingCode)
		}
		if extendCode != http.StatusOK && extendCode != http.StatusConflict {
			t.Fatalf("round %d: extend = %d, want 200 or 409", round, extendCode)
		}
		if payingCode == http.StatusOK {
			payingOK++
		}
		if extendCode == http.StatusOK {
			extendOK++
		}
		if releaseErr != nil {
			if txretry.IsSerializationFailure(releaseErr) {
				t.Fatalf("round %d: a deadlock reached Release: %v", round, releaseErr)
			}
			t.Fatalf("round %d: release: %v", round, releaseErr)
		}

		var state, orderStatus string
		var held int
		if err := pool.QueryRow(ctx, `SELECT state FROM reservations WHERE id = $1`, f.reservationID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `SELECT status FROM orders WHERE checkout_session_id = $1`, uuid.MustParse(start.CheckoutSess.ID)).Scan(&orderStatus); err != nil {
			t.Fatal(err)
		}
		held = f.seatsOfHold(t, ctx)
		if released {
			releasedRounds++
			if state != "expired" || orderStatus != "expired" || held != 0 {
				t.Fatalf("round %d: released, but hold %s order %s seats held %d", round, state, orderStatus, held)
			}
		} else if (state != "draft" && state != "active") || orderStatus != "pending_payment" || held != 2 {
			t.Fatalf("round %d: kept, but hold %s order %s seats held %d", round, state, orderStatus, held)
		}

		// End the round: the hold is closed for the next one.
		if !released {
			if _, err := pool.Exec(ctx, `UPDATE reservations SET paying_until = NULL WHERE id = $1`, f.reservationID); err != nil {
				t.Fatal(err)
			}
			mark, ok, err := claimForClose(ctx, pool, f.reservationID)
			if err != nil || !ok {
				t.Fatalf("round %d: closing claim: ok=%v err=%v", round, ok, err)
			}
			done, err := store.Release(ctx, f.reservationID, mark, ids)
			if err != nil || !done {
				t.Fatalf("round %d: closing release: %v %v", round, done, err)
			}
		}
	}
	t.Logf("of 20 rounds: released by the racing close %d, /paying 200 %d, extend 200 %d",
		releasedRounds, payingOK, extendOK)
}

func TestHoldLockOrder_CheckoutBuyerAndPayingRaceCancel(t *testing.T) {
	pool := integrationPool(t)
	for _, action := range []struct {
		path      string
		staleCode string
	}{
		{path: "buyer", staleCode: "checkout.not_payable"},
		{path: "paying", staleCode: "hold.expired"},
	} {
		t.Run(action.path, func(t *testing.T) {
			ctx := t.Context()
			f := newSeatHoldFixture(t, ctx, pool, "hlc")
			defer f.cleanup()
			stripe := newStubStripe(t)
			srv := holdLockOrderServer(t, pool, stripe.baseURL())
			code, out, body := postHoldStart(t, srv, f, preparedHold)
			if code != http.StatusCreated {
				t.Fatalf("prepared start = %d %s", code, body)
			}
			token, ok := out["checkout_token"].(string)
			if !ok || token == "" {
				t.Fatal("prepared start did not return a checkout token")
			}
			base := "/v1/public/checkout/" + token
			version := phSeatVersion(t, ctx, pool, f.sessionID)

			// Hold the reservation so both requests must queue before either
			// can proceed. Check the actual waiting statements: a retry could
			// otherwise hide an incorrect order behind a successful response.
			blocker, err := pool.BeginTx(ctx, pgx.TxOptions{})
			if err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			defer func() {
				_ = blocker.Rollback(ctx)
				wg.Wait()
			}()
			if _, err := gen.New(blocker).LockHoldCheckout(ctx, f.reservationID); err != nil {
				t.Fatal(err)
			}
			pid := int64(blocker.Conn().PgConn().PID())
			var actionHTTP, cancelHTTP int
			var actionOut, cancelOut map[string]any
			wg.Add(2)
			go func() {
				defer wg.Done()
				if action.path == "buyer" {
					actionHTTP, actionOut = attachBuyer(t, srv, token, map[string]any{
						"email": f.buyerMail, "name": "Hold Buyer", "phone": f.buyerPhone,
					}, nil)
					return
				}
				actionHTTP, actionOut, _ = postJSON(t, srv, base+"/paying", nil)
			}()
			go func() {
				defer wg.Done()
				cancelHTTP, cancelOut, _ = postJSON(t, srv, base+"/cancel", nil)
			}()
			waitCtx, stop := context.WithTimeout(ctx, 5*time.Second)
			defer stop()
			tick := time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
			for {
				var waiting, reservationLocks int
				// The second waiter can be queued behind the first, so
				// follow the chain rooted at the fixture's blocking PID.
				err := pool.QueryRow(waitCtx, `
					WITH RECURSIVE blocked(pid) AS (
						SELECT $1::integer
						UNION
						SELECT a.pid FROM pg_stat_activity a
						JOIN blocked b ON b.pid = ANY(pg_blocking_pids(a.pid))
						WHERE a.datname = current_database() AND a.wait_event_type = 'Lock'
					)
					SELECT count(*), count(*) FILTER (WHERE a.query LIKE '-- name: LockHoldCheckout :one%')
					FROM blocked b JOIN pg_stat_activity a USING (pid)
					WHERE b.pid <> $1`, pid).Scan(&waiting, &reservationLocks)
				if err != nil {
					t.Fatalf("wait for checkout requests on the reservation: %v", err)
				}
				if waiting == 2 {
					if reservationLocks != 2 {
						t.Fatalf("only %d of 2 checkout requests locked the reservation first", reservationLocks)
					}
					break
				}
				select {
				case <-waitCtx.Done():
					t.Fatalf("only %d checkout requests waited for the reservation", waiting)
				case <-tick.C:
				}
			}
			if err := blocker.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			wg.Wait()

			if actionHTTP != http.StatusOK && (actionHTTP != http.StatusConflict || prepErrCode(actionOut) != action.staleCode) {
				t.Errorf("/%s = %d %v, want 200 or 409 %s", action.path, actionHTTP, actionOut, action.staleCode)
			}
			if cancelHTTP != http.StatusOK || cancelOut["cancelled"] != true {
				t.Fatalf("/cancel = %d %v", cancelHTTP, cancelOut)
			}
			if code, out, _ := postJSON(t, srv, base+"/cancel", nil); code != http.StatusOK || out["cancelled"] != true {
				t.Fatalf("repeat /cancel = %d %v", code, out)
			}
			if hold := f.hold(t, ctx); hold.state != "cancelled" {
				t.Errorf("hold state = %s, want cancelled", hold.state)
			}
			var available int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM session_seats
				WHERE session_id = $1 AND seat_key IN ('S-A-1', 'S-A-2')
				  AND status = 'available' AND reservation_id IS NULL`, f.sessionID).Scan(&available); err != nil {
				t.Fatal(err)
			}
			if after := phSeatVersion(t, ctx, pool, f.sessionID); available != 2 || after != version+1 {
				t.Errorf("available seats = %d, seat status version %d -> %d, want 2 seats and one increment", available, version, after)
			}
		})
	}
}

func TestBuyerCancel_StaleHoldReturnsCurrentCheckoutStatus(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	f := newSeatHoldFixture(t, ctx, pool, "hcs")
	defer f.cleanup()
	srv := holdLockOrderServer(t, pool, newStubStripe(t).baseURL())
	code, out, body := postHoldStart(t, srv, f, preparedHold)
	if code != http.StatusCreated {
		t.Fatalf("prepared start = %d %s", code, body)
	}
	token, ok := out["checkout_token"].(string)
	if !ok || token == "" {
		t.Fatal("prepared start did not return a checkout token")
	}
	q := gen.New(pool)
	cs, err := q.GetCheckoutSessionByToken(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	var orderVersion string
	if err := pool.QueryRow(ctx, `SELECT xmin::text FROM orders WHERE checkout_session_id = $1`, cs.ID).Scan(&orderVersion); err != nil {
		t.Fatal(err)
	}
	replacement, err := hcheckout.CreateSeatedHold(ctx, pool, q, hcheckout.SeatedHoldInput{
		OrgID: f.orgID, ChannelID: f.channelID, SessionID: f.sessionID,
		SeatKeys: []string{"S-A-3"}, ExpiresAt: time.Now().UTC().Add(10 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	replacementID := replacement.Reservation.ID
	seatVersion := phSeatVersion(t, ctx, pool, f.sessionID)

	blocker, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	defer func() {
		_ = blocker.Rollback(ctx)
		wg.Wait()
	}()
	if _, err := gen.New(blocker).LockHoldCheckout(ctx, f.reservationID); err != nil {
		t.Fatal(err)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		code, out, _ = postJSON(t, srv, "/v1/public/checkout/"+token+"/cancel", nil)
	}()
	// Cancel has read the old checkout link once it queues on the old hold.
	waitCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	pid := int64(blocker.Conn().PgConn().PID())
	for {
		var waiting bool
		err := pool.QueryRow(waitCtx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'
			  AND query LIKE '-- name: LockHoldCheckout :one%'
			  AND $1::integer = ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting)
		if err != nil {
			t.Fatalf("wait for cancel to lock the old hold: %v", err)
		}
		if waiting {
			break
		}
		select {
		case <-waitCtx.Done():
			t.Fatal("cancel did not wait for the old hold")
		case <-tick.C:
		}
	}
	var checkoutVersion string
	if err := blocker.QueryRow(ctx, `UPDATE checkout_sessions
		SET reservation_id = $2, state = 'expired', expired_at = now() WHERE id = $1
		RETURNING xmin::text`, cs.ID, replacementID).Scan(&checkoutVersion); err != nil {
		t.Fatal(err)
	}
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	wg.Wait()

	if code != http.StatusOK || len(out) != 3 || out["checkout_token"] != token || out["status"] != "expired" || out["cancelled"] != false {
		t.Fatalf("/cancel = %d %v, want 200 with the token, expired and cancelled:false", code, out)
	}
	var checkoutAfter, orderAfter string
	if err := pool.QueryRow(ctx, `SELECT cs.xmin::text, o.xmin::text FROM checkout_sessions cs
		JOIN orders o ON o.checkout_session_id = cs.id WHERE cs.id = $1`, cs.ID).Scan(&checkoutAfter, &orderAfter); err != nil {
		t.Fatal(err)
	}
	if checkoutAfter != checkoutVersion || orderAfter != orderVersion {
		t.Error("stale cancel wrote to the checkout or order")
	}
	var held int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM session_seats s JOIN reservations r ON r.id = s.reservation_id
		WHERE s.session_id = $1 AND s.status = 'held' AND r.state IN ('draft', 'active')
		  AND ((s.seat_key IN ('S-A-1', 'S-A-2') AND r.id = $2) OR (s.seat_key = 'S-A-3' AND r.id = $3))`,
		f.sessionID, f.reservationID, replacementID).Scan(&held); err != nil {
		t.Fatal(err)
	}
	if after := phSeatVersion(t, ctx, pool, f.sessionID); held != 3 || after != seatVersion {
		t.Errorf("held seats = %d, seat status version %d -> %d, want all 3 seats held at the same version", held, seatVersion, after)
	}
}

func TestBuyerCancel_StaleHoldLeavesPayableCheckoutUntouched(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	f := newSeatHoldFixture(t, ctx, pool, "hcp")
	defer f.cleanup()
	srv := holdLockOrderServer(t, pool, newStubStripe(t).baseURL())
	code, out, body := postHoldStart(t, srv, f, preparedHold)
	if code != http.StatusCreated {
		t.Fatalf("prepared start = %d %s", code, body)
	}
	token, ok := out["checkout_token"].(string)
	if !ok || token == "" {
		t.Fatal("prepared start did not return a checkout token")
	}
	q := gen.New(pool)
	cs, err := q.GetCheckoutSessionByToken(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	var orderVersion, orderStatus string
	if err := pool.QueryRow(ctx, `SELECT xmin::text, status FROM orders WHERE checkout_session_id = $1`,
		cs.ID).Scan(&orderVersion, &orderStatus); err != nil {
		t.Fatal(err)
	}
	if cs.State != "pricing_confirmed" || orderStatus != "pending_payment" {
		t.Fatalf("checkout state = %s, order status = %s, want pricing_confirmed and pending_payment", cs.State, orderStatus)
	}
	replacement, err := hcheckout.CreateSeatedHold(ctx, pool, q, hcheckout.SeatedHoldInput{
		OrgID: f.orgID, ChannelID: f.channelID, SessionID: f.sessionID,
		SeatKeys: []string{"S-A-3"}, ExpiresAt: time.Now().UTC().Add(10 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	replacementID := replacement.Reservation.ID
	seatVersion := phSeatVersion(t, ctx, pool, f.sessionID)

	blocker, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	defer func() {
		_ = blocker.Rollback(ctx)
		wg.Wait()
	}()
	if _, err := gen.New(blocker).LockHoldCheckout(ctx, f.reservationID); err != nil {
		t.Fatal(err)
	}
	wg.Go(func() {
		code, out, _ = postJSON(t, srv, "/v1/public/checkout/"+token+"/cancel", nil)
	})

	// Once cancel is waiting for the old hold, change only its checkout link.
	waitCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	pid := int64(blocker.Conn().PgConn().PID())
	for {
		var waiting bool
		err := pool.QueryRow(waitCtx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'
			  AND query LIKE '-- name: LockHoldCheckout :one%'
			  AND $1::integer = ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting)
		if err != nil {
			t.Fatalf("wait for cancel to lock the old hold: %v", err)
		}
		if waiting {
			break
		}
		select {
		case <-waitCtx.Done():
			t.Fatal("cancel did not wait for the old hold")
		case <-tick.C:
		}
	}
	var checkoutVersion string
	if err := blocker.QueryRow(waitCtx, `UPDATE checkout_sessions SET reservation_id = $2 WHERE id = $1
		RETURNING xmin::text`, cs.ID, replacementID).Scan(&checkoutVersion); err != nil {
		t.Fatal(err)
	}
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	wg.Wait()

	if code != http.StatusOK || len(out) != 3 || out["checkout_token"] != token || out["status"] != "pending" || out["cancelled"] != false {
		t.Errorf("/cancel = %d %v, want 200 with the token, pending and cancelled:false", code, out)
	}
	var checkoutAfter, orderAfter string
	if err := pool.QueryRow(ctx, `SELECT cs.xmin::text, o.xmin::text FROM checkout_sessions cs
		JOIN orders o ON o.checkout_session_id = cs.id WHERE cs.id = $1`, cs.ID).Scan(&checkoutAfter, &orderAfter); err != nil {
		t.Fatal(err)
	}
	if checkoutAfter != checkoutVersion || orderAfter != orderVersion {
		t.Errorf("checkout xmin %s -> %s, order xmin %s -> %s, want both unchanged",
			checkoutVersion, checkoutAfter, orderVersion, orderAfter)
	}
	var held int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM session_seats s JOIN reservations r ON r.id = s.reservation_id
		WHERE s.session_id = $1 AND s.status = 'held' AND r.state IN ('draft', 'active')
		  AND ((s.seat_key IN ('S-A-1', 'S-A-2') AND r.id = $2) OR (s.seat_key = 'S-A-3' AND r.id = $3))`,
		f.sessionID, f.reservationID, replacementID).Scan(&held); err != nil {
		t.Fatal(err)
	}
	if after := phSeatVersion(t, ctx, pool, f.sessionID); held != 3 || after != seatVersion {
		t.Errorf("held seats = %d, seat status version %d -> %d, want all 3 seats held at the same version", held, seatVersion, after)
	}
}
