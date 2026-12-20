//go:build integration

package hmetaconnect

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/metaconnect"
)

func TestMetaConnect_HideAsset_LiveDB(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	save := func() {
		t.Helper()
		tx, err := e.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := metaconnect.SaveConnection(ctx, tx, e.h.box, metaconnect.NewConnection{
			OrgID: e.orgA, UserID: e.ownerA, MetaUserID: "hide-user", Token: metaconnect.Token{AccessToken: "tok-a"},
			Assets: []metaconnect.Asset{
				{Kind: metaconnect.KindDataset, MetaID: "D1", Name: "Club pixel"},
				{Kind: metaconnect.KindDataset, MetaID: "D2", Name: "Arena STAGING - Lampyris test"},
				{Kind: metaconnect.KindPage, MetaID: "P1", Name: "Only page"},
			},
		}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	patch := func(body string) (int, string) {
		w := e.call(http.MethodPatch, "/", body, e.ownerA, e.orgA, e.h.HandlePatch)
		return w.Code, w.Body.String()
	}
	save()

	if code, b := patch(`{"dataset_id":"D2"}`); code != 200 || !strings.Contains(b, `"selected_dataset_id":"D2"`) {
		t.Fatalf("select D2: %d %s", code, b)
	}
	// Hiding the selected dataset clears the selection and stops its use.
	code, b := patch(`{"hide_asset":{"kind":"dataset","meta_id":"D2","hidden":true}}`)
	if code != 200 || !strings.Contains(b, `"selected_dataset_id":null`) || !strings.Contains(b, `"hidden":true`) {
		t.Fatalf("hide selected: %d %s", code, b)
	}
	if _, _, ok, err := metaconnect.ActiveDataset(ctx, e.pool, e.h.box, e.orgA); ok || err != nil {
		t.Fatalf("ActiveDataset after hiding the selected pixel: %v %v", ok, err)
	}
	// A hidden asset cannot be selected.
	if code, b := patch(`{"dataset_id":"D2"}`); code != 422 || !strings.Contains(b, "meta.asset_hidden") {
		t.Fatalf("select hidden: %d %s", code, b)
	}
	// A refresh (reconnect) keeps it hidden and never selects it again.
	save()
	var hidden, selected bool
	if err := e.pool.QueryRow(ctx, `SELECT hidden, selected FROM org_meta_assets WHERE org_id = $1 AND kind = 'dataset' AND meta_id = 'D2'`, e.orgA).Scan(&hidden, &selected); err != nil {
		t.Fatal(err)
	}
	if !hidden || selected {
		t.Fatalf("after refresh hidden=%v selected=%v", hidden, selected)
	}
	// With D2 hidden, D1 is the only offered pixel and is auto-selected on refresh.
	if pix, _, ok, _ := metaconnect.ActiveDataset(ctx, e.pool, e.h.box, e.orgA); !ok || pix != "D1" {
		t.Fatalf("auto-select of the only visible pixel: %q %v", pix, ok)
	}
	// Shown again: selectable.
	if code, b := patch(`{"hide_asset":{"kind":"dataset","meta_id":"D2","hidden":false}}`); code != 200 || !strings.Contains(b, `"hidden":false`) {
		t.Fatalf("show again: %d %s", code, b)
	}
	if code, b := patch(`{"dataset_id":"D2"}`); code != 200 || !strings.Contains(b, `"selected_dataset_id":"D2"`) {
		t.Fatalf("select after show: %d %s", code, b)
	}
	// Refusals: mixed body, unknown asset, bad kind, missing flag.
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"hide_asset":{"kind":"dataset","meta_id":"D1","hidden":true},"dataset_id":"D1"}`, 400},
		{`{"hide_asset":{"kind":"dataset","meta_id":"nope","hidden":true}}`, 422},
		{`{"hide_asset":{"kind":"page","meta_id":"D1","hidden":true}}`, 422},
		{`{"hide_asset":{"kind":"bogus","meta_id":"D1","hidden":true}}`, 400},
		{`{"hide_asset":{"kind":"dataset","meta_id":"D1"}}`, 400},
	} {
		if code, b := patch(tc.body); code != tc.want {
			t.Fatalf("%s: %d %s", tc.body, code, b)
		}
	}
	// Another organization cannot hide this organization's asset: no connection there.
	if w := e.call(http.MethodPatch, "/", `{"hide_asset":{"kind":"dataset","meta_id":"D1","hidden":true}}`, e.ownerB, e.orgB, e.h.HandlePatch); w.Code != 404 {
		t.Fatalf("other org: %d", w.Code)
	}
	var n int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE resource_id = $1 AND action = 'v1.org.meta.hide_asset' AND metadata->>'meta_id' = 'D2'`, e.orgA.String()).Scan(&n); err != nil || n != 2 {
		t.Fatalf("hide_asset audit rows = %d %v", n, err)
	}
}
