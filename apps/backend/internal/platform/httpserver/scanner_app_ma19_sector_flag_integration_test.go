//go:build integration

package httpserver

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
)

func TestScannerAppMA19_SectorFeatureFlagPreservesExistingScope(t *testing.T) {
	t.Setenv("SCANNER_SECTORS_ENABLED", "true")
	e := newMA15Env(t)
	f := e.fix(t, "sector flag")
	version := ma19SectorFixture(t, e, f)
	owner := e.user(t, "sector flag owner")
	e.member(t, owner, f.org, "org_admin")
	token := e.token(t, owner)
	sector := ma19SectorSession(f.session, version, `["west|opaque"]`)
	existing, _ := e.createPass(t, f.org, token, ma11PassBody("existing sector", 2, sector))
	unrestricted, _ := e.createPass(t, f.org, token, ma11PassBody("all", 2, ma11Session(f.session)))
	_, deviceToken := e.moreDevice(t, f.org, uuid.MustParse(existing.ID), "flag device")
	own, _ := e.sell(t, f.org, f.session, nil, "west")
	other, _ := e.sell(t, f.org, f.session, &f.tier, "east")
	e.exec(t, `UPDATE tickets SET seat_key='opaque:one' WHERE id=$1`, own)
	e.exec(t, `UPDATE tickets SET seat_key='opaque:two' WHERE id=$1`, other)
	t.Setenv("SCANNER_SECTORS_ENABLED", "false")
	e.want(t, http.StatusUnprocessableEntity, "", http.MethodPost, orgScanner(f.org)+"/passes", token, ma11PassBody("disabled", 2, sector))
	e.want(t, http.StatusUnprocessableEntity, "", http.MethodPatch, orgScanner(f.org)+"/passes/"+unrestricted.ID, token, `{"sessions":[`+sector+`]}`)
	_, all, _ := e.copyAll(t, deviceToken, f.session, 0)
	if _, ok := all[own.String()]; !ok {
		t.Fatal("existing sector scope lost its matching ticket after flag disabled")
	}
	if _, ok := all[other.String()]; ok {
		t.Fatal("existing sector scope exposed another sector after flag disabled")
	}
	var got ma11Pass
	ma11Decode(t, e.want(t, http.StatusOK, "", http.MethodGet, orgScanner(f.org)+"/passes/"+unrestricted.ID, token, ""), &got)
	if len(got.Sessions) != 1 || !got.Sessions[0].AllTiers {
		t.Fatalf("rejected PATCH changed unrestricted scope: %+v", got.Sessions)
	}
}
