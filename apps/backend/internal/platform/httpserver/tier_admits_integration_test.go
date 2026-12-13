//go:build integration

// tier_admits_integration_test.go — a category whose tickets do not admit
// (migration 0238, spec 08_architecture/71 §4.3) through the real tier
// handlers: only an add-on may be one (422 tier.admits_requires_addon, on
// create and on PATCH, also when the add-on mark is taken off), the flag
// reads back on the list and the single tier, a PATCH that does not name it
// keeps it, and a change is audited with the sold tickets it affects.
//
// Requires DATABASE_URL against a migrated database (see AGENTS.md).
package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
)

func TestTierAdmits_OnlyAnAddonDoesNotAdmitAndTheFlagIsKept(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	f := newGA46Fixture(t, ctx, pool)
	defer f.cleanup()
	defer func() {
		_, _ = pool.Exec(ctx, `DELETE FROM audit_events WHERE action = 'v1.tier.admits.update'
		    AND metadata->>'session_id' IN (SELECT id::text FROM sessions WHERE event_id = $1)`, f.eventID)
	}()
	srv := buildIntegrationResetServer(t, pool)

	sessionID, w := f.createSession(srv, ga46SessionBody(f.venueID, 30))
	if sessionID == uuid.Nil {
		t.Fatalf("create session: %d %s", w.Code, w.Body.String())
	}
	main, w := f.createTier(srv, sessionID, map[string]any{
		"name": "Entry", "pricing_mode": "fixed", "price_amount": 5000, "capacity": 10,
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("main tier: %d %s", w.Code, w.Body.String())
	}
	mainID := uuid.MustParse(main.Tier.ID)

	// A main category that does not admit: refused on create and on PATCH.
	_, w = f.createTier(srv, sessionID, map[string]any{
		"name": "Wine alone", "pricing_mode": "fixed", "price_amount": 1000, "capacity": 5, "admits": false,
	})
	if w.Code != http.StatusUnprocessableEntity || ga46ErrorCode(t, w) != "tier.admits_requires_addon" {
		t.Fatalf("create a main category that does not admit: %d %s", w.Code, w.Body.String())
	}
	_, w = f.patchTier(srv, sessionID, mainID, map[string]any{"admits": false})
	if w.Code != http.StatusUnprocessableEntity || ga46ErrorCode(t, w) != "tier.admits_requires_addon" {
		t.Fatalf("PATCH a main category to not admit: %d %s", w.Code, w.Body.String())
	}

	wine, w := f.createTier(srv, sessionID, map[string]any{
		"name": "Wine", "pricing_mode": "fixed", "price_amount": 1000, "capacity": 5,
		"is_addon": true, "admits": false,
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("goods add-on: %d %s", w.Code, w.Body.String())
	}
	wineID := uuid.MustParse(wine.Tier.ID)
	readAdmits := func(id uuid.UUID) (bool, bool) {
		t.Helper()
		var admits bool
		var changed *string
		if err := pool.QueryRow(ctx, `SELECT admits, admits_changed_at::text FROM ticket_tiers WHERE id = $1`, id).
			Scan(&admits, &changed); err != nil {
			t.Fatal(err)
		}
		return admits, changed != nil
	}
	if admits, stamped := readAdmits(wineID); admits || !stamped {
		t.Fatalf("created goods: admits=%v stamped=%v, want false and stamped", admits, stamped)
	}

	// Taking the add-on mark off a category that does not admit is refused.
	_, w = f.patchTier(srv, sessionID, wineID, map[string]any{"is_addon": false})
	if w.Code != http.StatusUnprocessableEntity || ga46ErrorCode(t, w) != "tier.admits_requires_addon" {
		t.Fatalf("PATCH goods to a main category: %d %s", w.Code, w.Body.String())
	}
	// A PATCH that does not name the flag keeps it.
	_, w = f.patchTier(srv, sessionID, wineID, map[string]any{"name": "Red wine"})
	if w.Code != http.StatusOK {
		t.Fatalf("rename: %d %s", w.Code, w.Body.String())
	}
	if admits, _ := readAdmits(wineID); admits {
		t.Fatal("a PATCH without admits made the goods admit again")
	}

	// The list and the single tier read the flag back.
	req := ga46AdminRequest(http.MethodGet, nil, map[string]string{
		"org_id": f.orgID.String(), "event_id": f.eventID.String(), "session_id": sessionID.String(),
	})
	rec := httptest.NewRecorder()
	srv.catalogHandler().HandleListTiers(rec, req)
	var list struct {
		Tiers []struct {
			ID     string `json:"id"`
			Admits bool   `json:"admits"`
		} `json:"tiers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("list tiers: %d %s", rec.Code, rec.Body.String())
	}
	for _, tr := range list.Tiers {
		if want := tr.ID != wineID.String(); tr.Admits != want {
			t.Errorf("list: tier %s admits = %v, want %v", tr.ID, tr.Admits, want)
		}
	}
	var one struct {
		Tier struct {
			Admits bool `json:"admits"`
		} `json:"tier"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &one); err != nil || one.Tier.Admits {
		t.Errorf("PATCH answer admits = %v, want false (%s)", one.Tier.Admits, w.Body.String())
	}

	// Back to an entry ticket in the same request that takes the mark off.
	_, w = f.patchTier(srv, sessionID, wineID, map[string]any{"is_addon": false, "admits": true})
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH goods back to a main entry category: %d %s", w.Code, w.Body.String())
	}
	if admits, _ := readAdmits(wineID); !admits {
		t.Fatal("admits=true did not stick")
	}
	var audited int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE action = 'v1.tier.admits.update' AND resource_id = $1`,
		wineID.String()).Scan(&audited); err != nil {
		t.Fatal(err)
	}
	if audited != 1 {
		t.Errorf("admits audit rows = %d, want 1", audited)
	}
}
