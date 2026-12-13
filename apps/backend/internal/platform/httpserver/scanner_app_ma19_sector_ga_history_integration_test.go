//go:build integration

package httpserver

import (
	"testing"

	"github.com/google/uuid"
)

// A historical GA ticket must not lose admission scope when the fungible
// inventory unit it originally referenced is reclaimed.
func TestScannerAppMA19_SectorHistoricalGAAfterInventoryDeletion(t *testing.T) {
	t.Setenv("SCANNER_SECTORS_ENABLED", "true")
	e := newMA15Env(t)
	f := e.fix(t, "historical GA")
	e.exec(t, `UPDATE sessions SET doors_open_at=now()-interval '1 hour' WHERE id=$1`, f.session)
	version := ma19SectorFixture(t, e, f)
	owner := e.user(t, "GA scope owner")
	e.member(t, owner, f.org, "org_admin")
	admin := e.token(t, owner)
	pass, _ := e.createPass(t, f.org, admin, ma11PassBody("West", 2, ma19SectorSession(f.session, version, `["west|opaque"]`)))
	e.exec(t, `UPDATE scanner_passes SET show_guest_names=true WHERE id=$1`, uuid.MustParse(pass.ID))
	_, token := e.moreDevice(t, f.org, uuid.MustParse(pass.ID), "GA phone")
	ga, code := e.sell(t, f.org, f.session, &f.tier, "historical GA")
	unknown, _ := e.sell(t, f.org, f.session, &f.tier, "unknown seat")
	e.exec(t, `UPDATE tickets SET seat_key='ga|t1|000001' WHERE id=$1`, ga)
	e.exec(t, `UPDATE tickets SET seat_key='unknown-key' WHERE id=$1`, unknown)
	feed := e.newFeed(t, token, f.session)
	if _, ok := feed.tickets[ga.String()]; !ok {
		t.Fatal("GA ticket missing before inventory deletion")
	}
	if _, ok := feed.tickets[unknown.String()]; ok {
		t.Fatal("unknown key entered scope")
	}
	e.exec(t, `DELETE FROM session_seats WHERE session_id=$1 AND seat_key='ga|t1|000001'`, f.session)
	_, all, _ := e.copyAll(t, token, f.session, 0)
	if _, ok := all[ga.String()]; !ok {
		t.Error("historical GA ticket disappeared from full copy")
	}
	if _, ok := all[unknown.String()]; ok {
		t.Error("unknown key leaked after inventory deletion")
	}
	// Trigger a journal change for the same ticket so the cursor must resolve it.
	e.exec(t, `UPDATE tickets SET holder_name='updated historical GA' WHERE id=$1`, ga)
	feed.until("historical GA ticket update", func() bool {
		ticket, ok := feed.tickets[ga.String()]
		return ok && ticket.HolderName != nil && *ticket.HolderName == "updated historical GA"
	})
	if feed.removed[ga.String()] {
		t.Error("cursor removed historical GA ticket")
	}
	result := e.one(t, token, ma13Entry(f.session, code))
	if result.Verdict != "admitted" || !result.Marked {
		t.Errorf("historical GA scan refused: %+v", result)
	}
}
