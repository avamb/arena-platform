//go:build integration

package httpserver

import (
	"testing"

	"github.com/google/uuid"
)

// A change in live inventory kind or removal of a physical place changes the
// eligibility of the historical ticket, so the incremental copy must evict it.
func TestScannerAppMA19_SectorInventoryChangesRemoveTickets(t *testing.T) {
	for _, kind := range []string{"ga_reused_as_seat", "seat_deleted"} {
		t.Run(kind, func(t *testing.T) {
			t.Setenv("SCANNER_SECTORS_ENABLED", "true")
			e := newMA15Env(t)
			f := e.fix(t, "inventory "+kind)
			version := ma19SectorFixture(t, e, f)
			owner := e.user(t, "inventory owner")
			e.member(t, owner, f.org, "org_admin")
			admin := e.token(t, owner)
			pass, _ := e.createPass(t, f.org, admin, ma11PassBody("West", 2, ma19SectorSession(f.session, version, `["west|opaque"]`)))
			_, token := e.moreDevice(t, f.org, uuid.MustParse(pass.ID), "inventory phone")
			ticket, _ := e.sell(t, f.org, f.session, &f.tier, "inventory ticket")
			key := "opaque:one"
			if kind == "ga_reused_as_seat" {
				key = "ga|t1|000001"
			}
			e.exec(t, `UPDATE tickets SET seat_key=$2 WHERE id=$1`, ticket, key)
			feed := e.newFeed(t, token, f.session)
			if _, ok := feed.tickets[ticket.String()]; !ok {
				t.Fatal("eligible ticket missing from initial copy")
			}
			e.exec(t, `DELETE FROM session_seats WHERE session_id=$1 AND seat_key=$2`, f.session, key)
			if kind == "ga_reused_as_seat" {
				_, copy, _ := e.copyAll(t, token, f.session, 0)
				if _, ok := copy[ticket.String()]; !ok {
					t.Fatal("GA ticket disappeared when unit was released")
				}
				e.exec(t, `INSERT INTO session_seats(session_id,seat_key,sector_name,row_name,seat_number,tier_id,kind) VALUES($1,$2,'Reused','1','1',$3,'seat')`, f.session, key, f.tier)
			}
			feed.until("inventory change removes ticket", func() bool { return feed.removed[ticket.String()] })
			_, copy, _ := e.copyAll(t, token, f.session, 0)
			if _, ok := copy[ticket.String()]; ok {
				t.Fatal("ineligible ticket remains in full copy")
			}
		})
	}
}
