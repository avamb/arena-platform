//go:build integration

// cancel_silent_cart_integration_test.go — a cart of tickets and goods whose
// provider never answers does not stay held for ever: places and goods wait
// until the payment page has ended plus 15 minutes, then both close, and a
// payment that comes after that is settled once
// (gen.LinkedPaymentHoldsStockSQL).
//
// Run with:
//
//	go test -tags integration ./apps/backend/internal/platform/httpserver/ \
//	    -run 'TestCancelAsks_(Silent|Goods|Replaced)'
package httpserver

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ordering"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// pageEnded moves the clocks of the cart: its page ended that many minutes ago.
// Without a recorded end the page is taken to live 31 minutes after the hold.
func (c *lcCart) pageEnded(t *testing.T, recorded bool, minutes int) {
	t.Helper()
	page, hold := "now() - make_interval(mins => $2)", minutes
	if !recorded {
		page, hold = "NULLIF(now(), now() + $2 * interval '0')", minutes+31
	}
	lsExec(t, c.allpayFixture, `UPDATE payment_intents SET page_expires_at = `+page+` WHERE checkout_session_id = $1`, c.cs, minutes)
	lsExec(t, c.allpayFixture, `UPDATE reservations SET expires_at = now() - make_interval(mins => $2)
		WHERE id = (SELECT reservation_id FROM checkout_sessions WHERE id = $1)`, c.cs, hold)
	lsExec(t, c.allpayFixture, `UPDATE orders SET expires_at = now() - make_interval(mins => $2) WHERE checkout_session_id = $1`, c.cs, hold)
}

// shelf is the state of the goods without the history of their holds.
func (g lcGoods) shelf() lcGoods {
	g.Reserved, g.Released = 0, 0
	return g
}

func (c *lcCart) wantHeld(t *testing.T, what string) {
	t.Helper()
	s, g := lsRead(t, c.allpayFixture, c.cs), c.goods(t)
	if s.Checkout != "pricing_confirmed" || s.Order != "pending_payment" || s.PlacesHeld != 2 || g.Order != "pending_payment" || g.Held != 1 {
		t.Fatalf("%s: %+v, goods %+v; want places and goods held", what, s, g)
	}
}

func TestCancelAsks_SilentCartEndsWithItsPage(t *testing.T) {
	for _, recorded := range []bool{true, false} {
		for _, late := range []string{"paid", "goods_gone", "places_gone"} {
			t.Run(map[bool]string{true: "page_end_recorded/", false: "page_end_unknown/"}[recorded]+late, func(t *testing.T) {
				c := newLiveCart(t)
				c.stub.set(func(s *stubAllPayServer) { s.down = true })
				code, body := postCancel(t, c.srv, c.token)
				wantCancelRefused(t, code, body, true)
				c.pageEnded(t, recorded, 14)
				sweepHolds(t, t.Context(), c.pool)
				c.wantHeld(t, "14 minutes after the page")

				c.pageEnded(t, recorded, 16)
				sweepHolds(t, t.Context(), c.pool)
				s, g := lsRead(t, c.allpayFixture, c.cs), c.goods(t)
				if s.Checkout != "expired" || s.Order != "expired" || s.PlacesHeld != 0 || s.LiveHolds != 0 || g.shelf() != (lcGoods{Order: "expired", Stock: 4}) {
					t.Fatalf("16 minutes after the page: %+v, goods %+v; want everything closed", s, g)
				}

				c.stub.set(func(s *stubAllPayServer) { s.down = false })
				switch late {
				case "goods_gone":
					lsExec(t, c.allpayFixture, `UPDATE shop_variants SET stock = 0 WHERE id = $1`, c.variant)
				case "places_gone":
					lsExec(t, c.allpayFixture, `UPDATE session_seats SET status = 'sold' WHERE session_id = $1 AND kind = 'ga_unit'`, c.sessionID)
					lsExec(t, c.allpayFixture, `UPDATE inventory_ledger SET capacity_sold = (SELECT count(*) FROM session_seats WHERE session_id = $1 AND status = 'sold') WHERE session_id = $1 AND tier_id IS NULL`, c.sessionID)
				}
				c.paid(t)
				s, g = lsRead(t, c.allpayFixture, c.cs), c.goods(t)
				if late == "places_gone" {
					if s.Tickets != 0 || s.PlacesHeld != 0 || s.Refunded != s.Paid || s.Paid == 0 || s.Late != 1 || g.Stock != 4 || g.Held != 0 || g.Sold != 0 {
						t.Errorf("%+v, goods %+v; want the whole amount returned once", s, g)
					}
					return
				}
				lsWantPaid(t, s, 2)
				want := lcGoods{Order: "paid", Stock: 3, Sold: 1}
				if late == "goods_gone" {
					// The organizer decides about goods that are not there.
					want = lcGoods{Order: "manual_review"}
				}
				if g.shelf() != want || s.Outcome != "reacquired" || s.PlacesSold != 2 {
					t.Errorf("%+v, goods %+v; want %+v", s, g, want)
				}
			})
		}
	}
}

// A payment under way has no such limit.
func TestCancelAsks_SilentCartKeepsAPaymentUnderWay(t *testing.T) {
	for _, state := range []string{"processing", "authorized", "manual_review"} {
		t.Run(state, func(t *testing.T) {
			c := newLiveCart(t)
			c.pageEnded(t, true, 600)
			lsExec(t, c.allpayFixture, `UPDATE payment_intents SET state = $2 WHERE checkout_session_id = $1`, c.cs, state)
			sweepHolds(t, t.Context(), c.pool)
			c.wantHeld(t, state)
		})
	}
}

// The page of a silent provider has ended, one piece is on the shelf. The
// sweeps close the cart, its paid notice arrives and another buyer orders the
// same piece, all at once: the piece is sold once at most and every payment is
// either an order or a refund.
func TestCancelAsks_SilentCartSweepAgainstWebhook(t *testing.T) {
	first := 0
	for round := range 20 {
		c := newLiveCart(t)
		ctx := t.Context()
		lsExec(t, c.allpayFixture, `UPDATE shop_variants SET stock = 1 WHERE id = $1`, c.variant)
		c.pageEnded(t, round%2 == 0, 16)
		hook := lsNotice(t, c.allpayFixture, c.stub, c.cs.String())
		q := gen.New(c.pool)
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		linked := shop.New(c.pool, logger).LinkedShopSweepHandler(&scopedLinkedShopSweepDB{DBTX: c.pool, checkoutID: c.cs})
		var other string
		var wg sync.WaitGroup
		wg.Go(func() {
			time.Sleep(time.Duration(round) * 2 * time.Millisecond)
			postAllPayWebhook(t, c.srv, c.configWebhookPath(), hook)
		})
		wg.Go(func() {
			if _, err := hcheckout.NewReservationProcessor(c.pool, q, logger).WithCheckoutQueries(q).ProcessExpiredReservations(ctx, 100); err != nil {
				t.Errorf("hold sweep: %v", err)
			}
		})
		wg.Go(func() {
			time.Sleep(time.Duration(round%5) * 3 * time.Millisecond)
			if _, err := ordering.RunExpireSweep(ctx, q, time.Now().UTC(), 100, logger); err != nil {
				t.Errorf("order sweep: %v", err)
			}
			if err := linked(ctx, nil); err != nil {
				t.Errorf("goods sweep: %v", err)
			}
		})
		wg.Go(func() {
			for range 15 {
				code, out, _ := postJSON(t, c.srv, "/v1/public/feeds/"+c.feedToken+"/checkout/start", map[string]any{
					"session_id": c.sessionID.String(), "tier_id": c.tierID.String(), "qty": 1, "return_url": hostedTicketsBaseURL + "/shows/race",
					"buyer":      map[string]any{"email": "race-" + c.buyerMail, "name": "Race Buyer", "phone": c.buyerPhone},
					"consent":    map[string]any{"accepted": true},
					"shop_items": []any{checkoutShopItem(c.sessionID, c.variant, 1)}, "age_confirmed": true,
				})
				if code == http.StatusCreated {
					other = out["checkout_session"].(map[string]any)["id"].(string)
					return
				}
				time.Sleep(4 * time.Millisecond)
			}
		})
		wg.Wait()
		// AllPay repeats what was not answered 200.
		for try := 1; ; try++ {
			code, body := postAllPayWebhook(t, c.srv, c.configWebhookPath(), hook)
			if code == http.StatusOK {
				break
			}
			if try == 3 {
				t.Fatalf("round %d: repeated webhook = %d %s", round, code, body)
			}
			sweepHolds(t, ctx, c.pool)
		}
		if other != "" {
			lsPay(t, c.srv, c.allpayFixture, c.stub, other)
			runIssueJobs(t, ctx, c.srv, uuid.MustParse(other))
		}
		runIssueJobs(t, ctx, c.srv, c.cs)

		var sold, stock int
		if err := c.pool.QueryRow(ctx, `SELECT (SELECT COALESCE(sum(-delta), 0) FROM shop_stock_moves WHERE variant_id = v.id AND reason = 'sale'), stock
			FROM shop_variants v WHERE id = $1`, c.variant).Scan(&sold, &stock); err != nil {
			t.Fatal(err)
		}
		if sold > 1 || stock != 1-sold {
			t.Errorf("round %d: %d pieces sold of 1, stock %d", round, sold, stock)
		}
		s, g := lsRead(t, c.allpayFixture, c.cs), c.goods(t)
		switch {
		case s.Order == "paid" && s.Checkout == "completed":
			// The goods are sold, or an operator has them because the other
			// buyer took the piece.
			if s.Tickets != 2 || s.Refunds != 0 || (g.Order == "paid") != (g.Sold == 1) || (g.Order != "paid" && (g.Order != "manual_review" || other == "")) {
				t.Errorf("round %d: %+v, goods %+v", round, s, g)
			}
			if g.Sold == 1 {
				first++
			}
		default:
			if s.Tickets != 0 || s.Refunded != s.Paid || s.Paid == 0 || g.Sold != 0 {
				t.Errorf("round %d: %+v, goods %+v; want a full refund", round, s, g)
			}
		}
	}
	t.Logf("the first buyer got the piece in %d of 20 rounds", first)
}

// A cancelled order whose attempt nobody closes (Flitt and PayPlus have no job
// that does, AllPay's gets no answer) keeps its goods for a late payment, but
// only until the page has certainly ended. Flitt and PayPlus do not sell goods
// with tickets today, so their names are written into the attempt here.
func TestCancelAsks_GoodsComeBackAfterACancel(t *testing.T) {
	for _, provider := range []string{"allpay", "flitt", "payplus"} {
		for _, recorded := range []bool{true, false} {
			t.Run(provider+map[bool]string{true: "/page_end_recorded", false: "/page_end_unknown"}[recorded], func(t *testing.T) {
				c := newLiveCart(t)
				if code, body := postCancel(t, c.srv, c.token); code != http.StatusOK || body["cancelled"] != true {
					t.Fatalf("cancel = %d %v; want 200 cancelled", code, body)
				}
				lsExec(t, c.allpayFixture, `UPDATE payment_intents SET provider = $2 WHERE checkout_session_id = $1`, c.cs, provider)
				run := shop.New(c.pool, slog.New(slog.NewTextHandler(io.Discard, nil))).LinkedShopSweepHandler(&scopedLinkedShopSweepDB{DBTX: c.pool, checkoutID: c.cs})
				after := func(minutes int) (lsState, lcGoods) {
					t.Helper()
					c.pageEnded(t, recorded, minutes)
					if err := run(t.Context(), nil); err != nil {
						t.Fatal(err)
					}
					return lsRead(t, c.allpayFixture, c.cs), c.goods(t)
				}
				if s, g := after(14); s.PlacesHeld != 0 || g.shelf() != (lcGoods{Order: "pending_payment", Stock: 4, Held: 1}) {
					t.Fatalf("14 minutes after the page: %+v, goods %+v", s, g)
				}
				for range 2 {
					if s, g := after(16); s.Order != "cancelled" || g.shelf() != (lcGoods{Order: "cancelled", Stock: 4}) {
						t.Fatalf("16 minutes after the page: %+v, goods %+v; want the goods back", s, g)
					}
					assertLinkedShopHold(t, c.pool, c.cs, shop.StatusCancelled, 1)
				}
			})
		}
	}
}

// PayPlus says "not found" about the link of another merchant too, so with
// keys that may have been replaced since it proves nothing.
func TestCancelAsks_ReplacedKeysProveNothing(t *testing.T) {
	pool := integrationPool(t)
	p := caPayPlus(t, pool)
	defer p.close()
	defer moneyChecksCleanup(pool, p.f.orgID)()
	code, raw := p.f.startCheckout(t, p.srv, hostedTicketsBaseURL+"/shows/keys")
	if code != http.StatusCreated {
		t.Fatalf("checkout/start = %d %s", code, raw)
	}
	var token string
	if err := pool.QueryRow(t.Context(), `SELECT checkout_token FROM checkout_sessions WHERE org_id = $1`, p.f.orgID).Scan(&token); err != nil {
		t.Fatal(err)
	}
	changed := func(when string) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), fmt.Sprintf(`UPDATE payment_provider_configs SET updated_at = %s WHERE org_id = $1`, when), p.f.orgID); err != nil {
			t.Fatal(err)
		}
	}
	p.say("unpaid")
	changed("now()")
	code, body := postCancel(t, p.srv, token)
	wantCancelRefused(t, code, body, true)
	if held := heldOf(t, t.Context(), pool, p.f.sessionID); held != 2 {
		t.Fatalf("places held = %d; want 2", held)
	}
	changed("created_at")
	if code, body = postCancel(t, p.srv, token); code != http.StatusOK || body["cancelled"] != true {
		t.Fatalf("cancel with the keys of the start = %d %v; want 200 cancelled", code, body)
	}
}
