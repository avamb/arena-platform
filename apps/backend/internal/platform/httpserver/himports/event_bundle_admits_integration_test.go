//go:build integration

package himports

// A category whose tickets do not admit (migration 0238, spec
// 08_architecture/71 §4.3) through the event bundle: categoryList[].admits
// false is written next to isAddon, read back, kept by a re-import of the
// read bundle and by one that leaves the key out, and refused (422
// tier.admits_requires_addon) on a category that is not an add-on.

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat"
)

func TestEventBundleAdmits_ImportReadAndReimportKeepTheFlag(t *testing.T) {
	pool := import517Pool(t)
	ctx := context.Background()
	f := newBundle525Fixture(t, ctx, pool)
	defer f.cleanup()
	h := newBundle525Handler(t, pool)

	yes, no := true, false
	body := f.payload()
	body.CategoryList[1].CategoryPriceName = "Wine"
	body.CategoryList[1].IsAddon = &yes
	body.CategoryList[1].Admits = &no
	rec, created := f.call(h, body)
	if rec.Code != http.StatusOK || !created.Created {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	admits := func() map[string]bool {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT name, admits FROM ticket_tiers WHERE session_id = $1 AND deleted_at IS NULL`, created.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]bool{}
		for rows.Next() {
			var name string
			var a bool
			if err := rows.Scan(&name, &a); err != nil {
				t.Fatal(err)
			}
			out[name] = a
		}
		return out
	}
	if got := admits(); !got["Parter"] || got["Wine"] {
		t.Fatalf("after create: %v, want Parter admitting and Wine not", got)
	}

	read, raw := f.readBundles(h, created.EventID)
	if len(read.Bundles) != 1 {
		t.Fatalf("read: %s", raw)
	}
	var wine, parter *bil24compat.ImportSessionCategory
	for i := range read.Bundles[0].CategoryList {
		c := &read.Bundles[0].CategoryList[i]
		switch c.CategoryPriceName {
		case "Wine":
			wine = c
		case "Parter":
			parter = c
		}
	}
	if wine == nil || wine.Admits == nil || *wine.Admits || parter == nil || parter.Admits != nil {
		t.Fatalf("read does not carry admits=false on Wine only: %s", raw)
	}

	f.reimport(h, read)
	if got := admits(); got["Wine"] {
		t.Fatal("re-importing the read bundle made the goods admit")
	}
	keep := read.Bundles[0]
	for i := range keep.CategoryList {
		keep.CategoryList[i].Admits = nil
	}
	if rec, _ := f.call(h, keep); rec.Code != http.StatusOK {
		t.Fatalf("re-import without admits: %d %s", rec.Code, rec.Body.String())
	}
	if got := admits(); got["Wine"] {
		t.Fatal("a re-import without the admits key made the goods admit")
	}

	// Not an add-on any more, the flag left as it is: refused, nothing written.
	bad := read.Bundles[0]
	for i := range bad.CategoryList {
		if bad.CategoryList[i].CategoryPriceName == "Wine" {
			bad.CategoryList[i].IsAddon = &no
			bad.CategoryList[i].Admits = nil
		}
	}
	rec, _ = f.call(h, bad)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "tier.admits_requires_addon") {
		t.Fatalf("a main category that does not admit: %d %s", rec.Code, rec.Body.String())
	}
	var stillAddon bool
	if err := pool.QueryRow(ctx, `SELECT is_addon FROM ticket_tiers WHERE session_id = $1 AND name = 'Wine'`, created.SessionID).
		Scan(&stillAddon); err != nil || !stillAddon {
		t.Fatalf("a refused import changed the add-on mark (%v)", err)
	}
}
