//go:build integration

// addon_shrink_integration_test.go — an add-on category (migration 0197) is
// sold only together with a main ticket of the same session, and no path
// through the gateway may end in a PAID order whose tickets are add-ons only
// (spec 08_architecture/71 §12 note and §14 "Вход").
//
// The site builds its cart one RESERVE / UN_RESERVE at a time, so a cart that
// holds only add-ons for a moment is legitimate while no order exists:
// CREATE_ORDER_EXT judges the whole cart. Once CREATE_ORDER_EXT has written
// an order, the site may charge the buyer at any moment and PAY_ORDER must
// accept a payment the site already took. From then on a removal that would
// leave the hold with add-ons only is refused (101 bil24.addon_requires_main),
// so the order that is paid always carries its main ticket.
//
// Each case walks RESERVE → CREATE_ORDER_EXT → UN_RESERVE of the main ticket
// → PAY_ORDER against the real server and a live database.
package compat_bil24_test

import (
	"context"
	"strconv"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hbil24"
)

// addonAssertNoPaidAddonOnlyOrder fails when the order is paid and none of
// its tickets belongs to a main (non-add-on) category.
func addonAssertNoPaidAddonOnlyOrder(t *testing.T, st *harnessState, orderID uuid.UUID) {
	t.Helper()
	var status string
	var main, all int
	if err := st.Pool.QueryRow(context.Background(),
		`SELECT o.status,
		        count(tk.id) FILTER (WHERE NOT tt.is_addon),
		        count(tk.id)
		 FROM orders o
		 LEFT JOIN tickets tk ON tk.order_id = o.id
		 LEFT JOIN ticket_tiers tt ON tt.id = tk.tier_id
		 WHERE o.id = $1
		 GROUP BY o.status`, orderID,
	).Scan(&status, &main, &all); err != nil {
		t.Fatalf("read order %s: %v", orderID, err)
	}
	if status == "paid" && main == 0 {
		t.Fatalf("order %s is paid with %d add-on ticket(s) and no main ticket", orderID, all)
	}
}

func addonMark(t *testing.T, st *harnessState, tierID uuid.UUID) {
	t.Helper()
	if _, err := st.Pool.Exec(context.Background(),
		`UPDATE ticket_tiers SET is_addon = true WHERE id = $1`, tierID); err != nil {
		t.Fatalf("mark add-on %s: %v", tierID, err)
	}
}

func addonCartCommand(st *harnessState, typ, sess string, user float64, actionEventID int64) map[string]any {
	return map[string]any{
		"command": "RESERVATION", "fid": st.ChannelFID, "token": st.ChannelToken,
		"locale": "ru-RU", "type": typ, "userId": user, "sessionId": sess,
		"actionEventId": actionEventID,
	}
}

func addonCreateOrder(t *testing.T, base string, st *harnessState, sess string, user float64,
	actionEventID int64, currency, email, ref string, lines []any,
) uuid.UUID {
	t.Helper()
	req, _ := loadWPFixture(t, "CREATE_ORDER_EXT", "basic")
	req = resolveGolden(req, st, map[string]string{
		"actionEventId": strconv.FormatInt(actionEventID, 10),
		"sessionId":     sess,
	})
	req["fid"] = st.ChannelFID
	req["token"] = st.ChannelToken
	req["userId"] = user
	req["orderId"] = ref
	req["currency"] = currency
	req["lines"] = lines
	req["email"] = email
	req["phone"] = "+420711" + strconv.FormatInt(int64(user), 10)
	created := postBil24(t, base, req)
	sc2RequireOK(t, "CREATE_ORDER_EXT main + add-on", created)
	return sc6OrderID(t, st, ref, created)
}

// A seated main ticket next to an add-on place picked on the plan
// (seatList): removing the main seat after the order exists must not leave a
// payable order of the add-on alone.
func TestCompatBil24_AddonAfterOrder_SeatListUnReserveMainNeverPaysAddonAlone(t *testing.T) {
	st := setupHarness(t)
	base := startHarnessServer(t, st)
	ctx := context.Background()

	addonTier := uuid.New()
	if _, err := st.Pool.Exec(ctx,
		`INSERT INTO ticket_tiers (id, session_id, name, pricing_mode,
		     price_amount, currency, sort_order, capacity, unit_seq, is_open)
		 SELECT $1, $2, 'Wine', 'fixed', 20000, currency, 9, 1, 9, true
		 FROM ticket_tiers WHERE id = $3`,
		addonTier, st.AssignedSessID, st.AssignedTierID,
	); err != nil {
		t.Fatalf("seed add-on tier: %v", err)
	}
	addonMark(t, st, addonTier)
	var addonSeatWireID int64
	if err := st.Pool.QueryRow(ctx,
		`INSERT INTO session_seats
		     (session_id, seat_key, sector_name, row_name, seat_number, tier_id, status, kind)
		 VALUES ($1, 'ga|t9|000001', '', '', '', $2, 'available', 'ga_unit')
		 RETURNING system_seat_id`,
		st.AssignedSessID, addonTier,
	).Scan(&addonSeatWireID); err != nil {
		t.Fatalf("seed add-on place: %v", err)
	}
	if _, err := st.Pool.Exec(ctx,
		`UPDATE inventory_ledger SET capacity_total = capacity_total + 1
		 WHERE session_id = $1 AND tier_id IS NULL`, st.AssignedSessID,
	); err != nil {
		t.Fatalf("grow capacity: %v", err)
	}

	actionEventID := mustActionEventID(t, st, st.AssignedSessID)
	mainWireID := sc6TierWireID(t, st, st.AssignedTierID)
	addonWireID := sc6TierWireID(t, st, addonTier.String())
	mainSeat := st.SeatIDs[sortedSeatLabels(st)[0]]
	sess, user := createGatewayUser(t, base, st, "harness-addon-seat@example.test")

	reserve := addonCartCommand(st, "RESERVE", sess, user, actionEventID)
	reserve["seatList"] = []any{
		map[string]any{"seatId": mainSeat},
		map[string]any{"seatId": strconv.FormatInt(addonSeatWireID, 10)},
	}
	sc2RequireOK(t, "RESERVE main seat + add-on place", postBil24(t, base, reserve))

	orderID := addonCreateOrder(t, base, st, sess, user, actionEventID, "CZK",
		"harness-addon-seat@example.test", "addon-seat-1", []any{
			map[string]any{"categoryPriceId": strconv.FormatInt(mainWireID, 10), "quantity": 1, "tariffPlanId": nil},
			map[string]any{"categoryPriceId": strconv.FormatInt(addonWireID, 10), "quantity": 1, "tariffPlanId": nil},
		})

	unreserve := addonCartCommand(st, "UN_RESERVE", sess, user, actionEventID)
	unreserve["seatList"] = []any{map[string]any{"seatId": mainSeat}}
	unreserved := postBil24(t, base, unreserve)

	paid := pwPay(t, base, st, sess, user, strconv.FormatInt(sc5SystemID(t, st, orderID), 10))
	addonAssertNoPaidAddonOnlyOrder(t, st, orderID)

	if code := numberField(t, unreserved, "resultCode"); code != 101 {
		t.Errorf("UN_RESERVE of the main seat after the order resultCode = %v, want 101 (description %v)",
			code, unreserved["description"])
	}
	if code := numberField(t, paid, "resultCode"); code != 0 {
		t.Errorf("PAY_ORDER of the whole order resultCode = %v, want 0 (description %v)", code, paid["description"])
	}
}

// A GA main category next to a GA add-on (categoryList): the same rule.
func TestCompatBil24_AddonAfterOrder_CategoryListUnReserveMainNeverPaysAddonAlone(t *testing.T) {
	st := setupHarness(t)
	base := startHarnessServer(t, st)
	ctx := context.Background()

	mainTier := uuid.MustParse(sc2EarlyBirdTierID(t, st))
	var addonTier uuid.UUID
	if err := st.Pool.QueryRow(ctx,
		`SELECT id FROM ticket_tiers WHERE session_id = $1 AND name = 'Standard'`, st.GAsessID,
	).Scan(&addonTier); err != nil {
		t.Fatalf("look up the Standard tier: %v", err)
	}
	addonMark(t, st, addonTier)

	actionEventID := mustActionEventID(t, st, st.GAsessID)
	mainWireID := sc6TierWireID(t, st, mainTier.String())
	addonWireID := sc6TierWireID(t, st, addonTier.String())
	sess, user := createGatewayUser(t, base, st, "harness-addon-ga@example.test")

	line := func(wire int64) map[string]any {
		return map[string]any{"categoryPriceId": strconv.FormatInt(wire, 10), "quantity": 1, "tariffPlanId": nil}
	}
	reserve := addonCartCommand(st, "RESERVE", sess, user, actionEventID)
	reserve["categoryList"] = []any{line(mainWireID), line(addonWireID)}
	sc2RequireOK(t, "RESERVE main + add-on", postBil24(t, base, reserve))

	// Before any order the cart may hold add-ons only for a moment: the site
	// removes the main line and adds it back.
	transient := addonCartCommand(st, "UN_RESERVE", sess, user, actionEventID)
	transient["categoryList"] = []any{line(mainWireID)}
	sc2RequireOK(t, "UN_RESERVE main before the order", postBil24(t, base, transient))
	again := addonCartCommand(st, "RESERVE", sess, user, actionEventID)
	again["categoryList"] = []any{line(mainWireID)}
	sc2RequireOK(t, "RESERVE main again", postBil24(t, base, again))

	orderID := addonCreateOrder(t, base, st, sess, user, actionEventID, "EUR",
		"harness-addon-ga@example.test", "addon-ga-1", []any{line(mainWireID), line(addonWireID)})

	unreserve := addonCartCommand(st, "UN_RESERVE", sess, user, actionEventID)
	unreserve["categoryList"] = []any{line(mainWireID)}
	unreserved := postBil24(t, base, unreserve)

	paid := pwPay(t, base, st, sess, user, strconv.FormatInt(sc5SystemID(t, st, orderID), 10))
	addonAssertNoPaidAddonOnlyOrder(t, st, orderID)

	if code := numberField(t, unreserved, "resultCode"); code != 101 {
		t.Errorf("UN_RESERVE of the main line after the order resultCode = %v, want 101 (description %v)",
			code, unreserved["description"])
	}
	if code := numberField(t, paid, "resultCode"); code != 0 {
		t.Errorf("PAY_ORDER of the whole order resultCode = %v, want 0 (description %v)", code, paid["description"])
	}
}

// A repeat CREATE_ORDER_EXT whose lines name the add-on alone reconciles the
// GA hold to those lines. With an order already open it must not shrink the
// hold under that order: the repeat is refused and the order is paid whole.
func TestCompatBil24_AddonAfterOrder_RepeatCreateOrderWithAddonAloneNeverPaysAddonAlone(t *testing.T) {
	st := setupHarness(t)
	base := startHarnessServer(t, st)
	ctx := context.Background()

	mainTier := uuid.MustParse(sc2EarlyBirdTierID(t, st))
	var addonTier uuid.UUID
	if err := st.Pool.QueryRow(ctx,
		`SELECT id FROM ticket_tiers WHERE session_id = $1 AND name = 'Standard'`, st.GAsessID,
	).Scan(&addonTier); err != nil {
		t.Fatalf("look up the Standard tier: %v", err)
	}
	addonMark(t, st, addonTier)

	actionEventID := mustActionEventID(t, st, st.GAsessID)
	mainWireID := sc6TierWireID(t, st, mainTier.String())
	addonWireID := sc6TierWireID(t, st, addonTier.String())
	sess, user := createGatewayUser(t, base, st, "harness-addon-repeat@example.test")
	line := func(wire int64) map[string]any {
		return map[string]any{"categoryPriceId": strconv.FormatInt(wire, 10), "quantity": 1, "tariffPlanId": nil}
	}
	reserve := addonCartCommand(st, "RESERVE", sess, user, actionEventID)
	reserve["categoryList"] = []any{line(mainWireID), line(addonWireID)}
	sc2RequireOK(t, "RESERVE main + add-on", postBil24(t, base, reserve))

	orderID := addonCreateOrder(t, base, st, sess, user, actionEventID, "EUR",
		"harness-addon-repeat@example.test", "addon-repeat-1", []any{line(mainWireID), line(addonWireID)})

	req, _ := loadWPFixture(t, "CREATE_ORDER_EXT", "basic")
	req = resolveGolden(req, st, map[string]string{
		"actionEventId": strconv.FormatInt(actionEventID, 10),
		"sessionId":     sess,
	})
	req["fid"] = st.ChannelFID
	req["token"] = st.ChannelToken
	req["userId"] = user
	req["orderId"] = "addon-repeat-1"
	req["currency"] = "EUR"
	req["lines"] = []any{line(addonWireID)}
	req["email"] = "harness-addon-repeat@example.test"
	req["phone"] = "+420711" + strconv.FormatInt(int64(user), 10)
	repeat := postBil24(t, base, req)

	paid := pwPay(t, base, st, sess, user, strconv.FormatInt(sc5SystemID(t, st, orderID), 10))
	addonAssertNoPaidAddonOnlyOrder(t, st, orderID)

	if code := numberField(t, repeat, "resultCode"); code != 101 {
		t.Errorf("repeat CREATE_ORDER_EXT with the add-on alone resultCode = %v, want 101 (description %v)",
			code, repeat["description"])
	}
	if code := numberField(t, paid, "resultCode"); code != 0 {
		t.Errorf("PAY_ORDER of the whole order resultCode = %v, want 0 (description %v)", code, paid["description"])
	}
}

// A ticket of a category whose tickets do not admit (migration 0238: goods
// handed over by the barcode) is bought like any add-on, but SCAN_TICKET at
// the gate refuses it and leaves its barcode unscanned; the main ticket of
// the same order is admitted.
func TestCompatBil24_ScanTicket_NonAdmittingTicketDoesNotAdmit(t *testing.T) {
	st := setupHarness(t)
	base := startHarnessServer(t, st)
	ctx := context.Background()

	mainTier := uuid.MustParse(sc2EarlyBirdTierID(t, st))
	var wineTier uuid.UUID
	if err := st.Pool.QueryRow(ctx,
		`SELECT id FROM ticket_tiers WHERE session_id = $1 AND name = 'Standard'`, st.GAsessID,
	).Scan(&wineTier); err != nil {
		t.Fatalf("look up the Standard tier: %v", err)
	}
	if _, err := st.Pool.Exec(ctx,
		`UPDATE ticket_tiers SET is_addon = true, admits = false, admits_changed_at = now() WHERE id = $1`, wineTier); err != nil {
		t.Fatalf("mark goods: %v", err)
	}

	actionEventID := mustActionEventID(t, st, st.GAsessID)
	mainWireID := sc6TierWireID(t, st, mainTier.String())
	wineWireID := sc6TierWireID(t, st, wineTier.String())
	sess, user := createGatewayUser(t, base, st, "harness-goods-scan@example.test")
	line := func(wire int64) map[string]any {
		return map[string]any{"categoryPriceId": strconv.FormatInt(wire, 10), "quantity": 1, "tariffPlanId": nil}
	}
	reserve := addonCartCommand(st, "RESERVE", sess, user, actionEventID)
	reserve["categoryList"] = []any{line(mainWireID), line(wineWireID)}
	sc2RequireOK(t, "RESERVE main + wine", postBil24(t, base, reserve))
	orderID := addonCreateOrder(t, base, st, sess, user, actionEventID, "EUR",
		"harness-goods-scan@example.test", "goods-scan-1", []any{line(mainWireID), line(wineWireID)})
	sc2RequireOK(t, "PAY_ORDER", pwPay(t, base, st, sess, user, strconv.FormatInt(sc5SystemID(t, st, orderID), 10)))

	codeOf := func(tier uuid.UUID) string {
		t.Helper()
		var code string
		if err := st.Pool.QueryRow(ctx, `
			SELECT b.external_ref FROM barcodes b JOIN tickets t ON t.id = b.ticket_id
			 WHERE t.order_id = $1 AND t.tier_id = $2`, orderID, tier).Scan(&code); err != nil {
			t.Fatalf("barcode of the %s ticket: %v", tier, err)
		}
		return code
	}
	scan := func(code string) map[string]interface{} {
		req, _ := loadWPFixture(t, "SCAN_TICKET", "basic")
		req["fid"] = st.ChannelFID
		req["token"] = st.ChannelToken
		req["ticketId"] = code
		return postBil24(t, base, req)
	}

	wineCode := codeOf(wineTier)
	refused := scan(wineCode)
	if rc := numberField(t, refused, "resultCode"); rc != -2 {
		t.Errorf("SCAN_TICKET of a ticket that does not admit resultCode = %v, want -2 (description %v)",
			rc, refused["description"])
	}
	var status string
	if err := st.Pool.QueryRow(ctx, `SELECT status FROM barcodes WHERE external_ref = $1`, wineCode).Scan(&status); err != nil {
		t.Fatalf("barcode status: %v", err)
	}
	if status == "scanned" {
		t.Error("the barcode of a ticket that does not admit was marked scanned")
	}
	sc2RequireOK(t, "SCAN_TICKET of the main ticket", scan(codeOf(mainTier)))
}

// addonWineTier adds an add-on GA category "Wine" with places of its own to
// the harness GA session (next to its main categories Early Bird and
// Standard) and returns its id.
func addonWineTier(t *testing.T, st *harnessState, places int) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	wine := uuid.New()
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO ticket_tiers (id, session_id, name, pricing_mode, price_amount, currency, sort_order,
		      capacity, unit_seq, is_open, is_addon)
		  VALUES ($1, $2, 'Wine', 'fixed', 20000, 'EUR', 2, $3, 3, true, true)`, []any{wine, st.GAsessID, places}},
		{`INSERT INTO session_seats (session_id, seat_key, sector_name, row_name, seat_number, tier_id, status, kind)
		  SELECT $1, 'ga|t3|' || lpad(gs::text, 6, '0'), '', '', '', $2, 'available', 'ga_unit'
		  FROM generate_series(1, $3::int) gs`, []any{st.GAsessID, wine, places}},
		{`UPDATE inventory_ledger SET capacity_total = capacity_total + $2
		  WHERE session_id = $1 AND tier_id IS NULL`, []any{st.GAsessID, places}},
	} {
		if _, err := st.Pool.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed the Wine add-on: %v", err)
		}
	}
	return wine
}

// addonHeldLines reads what the gateway cart of an order holds, per tier.
func addonHeldLines(t *testing.T, st *harnessState, orderID uuid.UUID) map[uuid.UUID]int32 {
	t.Helper()
	rows, err := st.Pool.Query(context.Background(),
		`SELECT gi.tier_id, gi.quantity FROM reservation_ga_items gi
		   JOIN orders o ON o.reservation_id = gi.reservation_id WHERE o.id = $1`, orderID)
	if err != nil {
		t.Fatalf("read held lines: %v", err)
	}
	defer rows.Close()
	out := map[uuid.UUID]int32{}
	for rows.Next() {
		var id uuid.UUID
		var q int32
		if err := rows.Scan(&id, &q); err != nil {
			t.Fatal(err)
		}
		out[id] += q
	}
	return out
}

func addonRepeatOrder(t *testing.T, base string, st *harnessState, sess string, user float64,
	actionEventID int64, email, ref string, complimentary bool, lines []any,
) map[string]interface{} {
	t.Helper()
	req, _ := loadWPFixture(t, "CREATE_ORDER_EXT", "basic")
	req = resolveGolden(req, st, map[string]string{
		"actionEventId": strconv.FormatInt(actionEventID, 10),
		"sessionId":     sess,
	})
	req["fid"] = st.ChannelFID
	req["token"] = st.ChannelToken
	req["userId"] = user
	req["orderId"] = ref
	req["currency"] = "EUR"
	req["lines"] = lines
	req["email"] = email
	req["phone"] = "+420711" + strconv.FormatInt(int64(user), 10)
	if complimentary {
		req["complimentary"] = "1"
	}
	return postBil24(t, base, req)
}

// A repeat CREATE_ORDER_EXT that swaps one main category for another next to
// an add-on (Early Bird + Wine → Standard + Wine) is a valid final cart and
// passes; one that cannot get its new places leaves the hold exactly as it
// was, because the whole reconciliation is one transaction.
func TestCompatBil24_AddonAfterOrder_RepeatSwapsMainCategoryAndStaysWholeOnFailure(t *testing.T) {
	st := setupHarness(t)
	base := startHarnessServer(t, st)
	ctx := context.Background()

	eb := uuid.MustParse(sc2EarlyBirdTierID(t, st))
	var std uuid.UUID
	if err := st.Pool.QueryRow(ctx,
		`SELECT id FROM ticket_tiers WHERE session_id = $1 AND name = 'Standard'`, st.GAsessID).Scan(&std); err != nil {
		t.Fatal(err)
	}
	wine := addonWineTier(t, st, 10)
	actionEventID := mustActionEventID(t, st, st.GAsessID)
	wire := map[uuid.UUID]int64{
		eb: sc6TierWireID(t, st, eb.String()), std: sc6TierWireID(t, st, std.String()), wine: sc6TierWireID(t, st, wine.String()),
	}
	line := func(tier uuid.UUID, n int) map[string]any {
		return map[string]any{"categoryPriceId": strconv.FormatInt(wire[tier], 10), "quantity": n, "tariffPlanId": nil}
	}
	const email = "harness-addon-swap@example.test"
	sess, user := createGatewayUser(t, base, st, email)
	reserve := addonCartCommand(st, "RESERVE", sess, user, actionEventID)
	reserve["categoryList"] = []any{line(eb, 1), line(std, 1), line(wine, 1)}
	sc2RequireOK(t, "RESERVE Early Bird + Standard + Wine", postBil24(t, base, reserve))
	orderID := addonCreateOrder(t, base, st, sess, user, actionEventID, "EUR", email, "addon-swap-1",
		[]any{line(eb, 1), line(std, 1), line(wine, 1)})

	// Standard grows far beyond its places while Early Bird is dropped: the
	// growth fails, and the drop must not have happened either.
	failed := addonRepeatOrder(t, base, st, sess, user, actionEventID, email, "addon-swap-1", false,
		[]any{line(std, 1000), line(wine, 1)})
	if code := numberField(t, failed, "resultCode"); code != 101 {
		t.Fatalf("a cart that cannot get its places: resultCode %v, want 101 (%v)", code, failed)
	}
	if held := addonHeldLines(t, st, orderID); held[eb] != 1 || held[std] != 1 || held[wine] != 1 {
		t.Fatalf("a refused repeat changed the hold: %v, want Early Bird, Standard and Wine one each", held)
	}

	// Early Bird + Standard + Wine → Standard + Wine: valid, accepted.
	swapped := addonRepeatOrder(t, base, st, sess, user, actionEventID, email, "addon-swap-1", false,
		[]any{line(std, 1), line(wine, 1)})
	sc2RequireOK(t, "repeat CREATE_ORDER_EXT Standard + Wine", swapped)

	// Standard + Wine → Early Bird + Wine: the main category swapped outright.
	swapped = addonRepeatOrder(t, base, st, sess, user, actionEventID, email, "addon-swap-1", false,
		[]any{line(eb, 1), line(wine, 1)})
	sc2RequireOK(t, "repeat CREATE_ORDER_EXT Early Bird + Wine", swapped)
	if held := addonHeldLines(t, st, orderID); held[eb] != 1 || held[std] != 0 || held[wine] != 1 {
		t.Fatalf("after the swap the hold is %v, want Early Bird and Wine", held)
	}

	sc2RequireOK(t, "PAY_ORDER", pwPay(t, base, st, sess, user, strconv.FormatInt(sc5SystemID(t, st, orderID), 10)))
	addonAssertNoPaidAddonOnlyOrder(t, st, orderID)
}

// An invitation of add-ons only is the organizer's own decision
// (CREATE_ORDER_EXT does not judge it), so its hold may shrink as well: a
// repeat with fewer tickets and an UN_RESERVE both pass.
func TestCompatBil24_AddonAfterOrder_ComplimentaryAddonOnlyOrderMayShrink(t *testing.T) {
	st := setupHarness(t)
	base := startHarnessServer(t, st)

	wine := addonWineTier(t, st, 10)
	actionEventID := mustActionEventID(t, st, st.GAsessID)
	wineWire := sc6TierWireID(t, st, wine.String())
	line := func(n int) map[string]any {
		return map[string]any{"categoryPriceId": strconv.FormatInt(wineWire, 10), "quantity": n, "tariffPlanId": nil}
	}
	const email = "harness-addon-invite@example.test"
	sess, user := createGatewayUser(t, base, st, email)
	reserve := addonCartCommand(st, "RESERVE", sess, user, actionEventID)
	reserve["categoryList"] = []any{line(3)}
	sc2RequireOK(t, "RESERVE three Wine", postBil24(t, base, reserve))
	created := addonRepeatOrder(t, base, st, sess, user, actionEventID, email, "addon-invite-1", true, []any{line(3)})
	sc2RequireOK(t, "complimentary CREATE_ORDER_EXT of add-ons", created)
	orderID := sc6OrderID(t, st, "addon-invite-1", created)

	sc2RequireOK(t, "complimentary repeat with fewer",
		addonRepeatOrder(t, base, st, sess, user, actionEventID, email, "addon-invite-1", true, []any{line(2)}))
	unreserve := addonCartCommand(st, "UN_RESERVE", sess, user, actionEventID)
	unreserve["categoryList"] = []any{line(1)}
	sc2RequireOK(t, "UN_RESERVE one Wine of the invitation", postBil24(t, base, unreserve))
	if held := addonHeldLines(t, st, orderID); held[wine] != 1 {
		t.Fatalf("the invitation's hold is %v, want one Wine", held)
	}
}

// CREATE_ORDER_EXT prices the cart before its order transaction. A main
// ticket removed in between (no order exists yet, so the removal is allowed)
// must not end in an order written for main + add-on over a hold of the
// add-on alone: the order transaction reads the hold again under its lock.
func TestCompatBil24_AddonAfterOrder_MainRemovedWhileTheOrderIsWritten(t *testing.T) {
	st := setupHarness(t)
	base := startHarnessServer(t, st)

	eb := uuid.MustParse(sc2EarlyBirdTierID(t, st))
	wine := addonWineTier(t, st, 10)
	actionEventID := mustActionEventID(t, st, st.GAsessID)
	ebWire, wineWire := sc6TierWireID(t, st, eb.String()), sc6TierWireID(t, st, wine.String())
	line := func(wire int64) map[string]any {
		return map[string]any{"categoryPriceId": strconv.FormatInt(wire, 10), "quantity": 1, "tariffPlanId": nil}
	}
	const email = "harness-addon-race@example.test"
	sess, user := createGatewayUser(t, base, st, email)
	reserve := addonCartCommand(st, "RESERVE", sess, user, actionEventID)
	reserve["categoryList"] = []any{line(ebWire), line(wineWire)}
	sc2RequireOK(t, "RESERVE Early Bird + Wine", postBil24(t, base, reserve))

	var removed map[string]interface{}
	restore := hbil24.SetOrderPricedHook(func(uuid.UUID) {
		unreserve := addonCartCommand(st, "UN_RESERVE", sess, user, actionEventID)
		unreserve["categoryList"] = []any{line(ebWire)}
		removed = postBil24(t, base, unreserve)
	})
	created := addonRepeatOrder(t, base, st, sess, user, actionEventID, email, "addon-race-1", false,
		[]any{line(ebWire), line(wineWire)})
	restore()

	if removed == nil || numberField(t, removed, "resultCode") != 0 {
		t.Fatalf("the removal in between did not run: %v", removed)
	}
	if code := numberField(t, created, "resultCode"); code == 0 {
		t.Fatalf("an order was written for a cart that changed under it: %v", created)
	}
	var orders int
	if err := st.Pool.QueryRow(context.Background(),
		`SELECT count(*) FROM orders WHERE external_ref = 'addon-race-1'`).Scan(&orders); err != nil {
		t.Fatal(err)
	}
	if orders != 0 {
		t.Fatalf("orders written = %d, want 0", orders)
	}
}
