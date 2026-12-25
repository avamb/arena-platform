package eventbot

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// Parallel categories can be marked as add-ons ("extra child" next to
// "child + adult", migration 0197): the mark shows in the list, a date made
// only of add-ons is refused, a new main category sends no flag, and an
// existing category sends an explicit one so a cleared mark reaches the
// server.
func TestWizard_AddonCategories(t *testing.T) {
	r := newWizardRun(t, newFakeRefs())
	r.eventHead()
	r.firstDate()
	r.press("next", stTMode)
	r.press("mode:multi", stTKind)
	r.press("kind:parallel", stTCatName)
	r.text("Ребёнок + взрослый", stTCatPrice)
	r.text("50", stTCatPlaces)
	r.text("11", stTCatMore)
	screen, err := r.w.Render(context.Background(), r.ws, r.d)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fmt.Sprint(screen.Buttons), "addon") {
		t.Errorf("one category offers the add-on screen: %v", screen.Buttons)
	}
	r.press("addon", stTCatMore) // nothing to mark yet
	r.press("more", stTCatName)
	r.text("Дополнительный детский", stTCatPrice)
	r.text("35", stTCatPlaces)
	r.text("3", stTCatMore)

	r.press("addon", stTCatAddon)
	r.press("ad:1", stTCatAddon)
	screen, err = r.w.Render(context.Background(), r.ws, r.d)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fmt.Sprint(screen.Buttons), "☑ Дополнительный детский") || !strings.Contains(fmt.Sprint(screen.Buttons), "☐ Ребёнок + взрослый") {
		t.Errorf("toggles = %v", screen.Buttons)
	}
	r.press("ad:0", stTCatAddon)
	r.press("done", stTCatAddon) // every category an add-on: refused
	r.press("ad:0", stTCatAddon)
	r.press("done", stTCatMore)
	screen, err = r.w.Render(context.Background(), r.ws, r.d)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(screen.Text, "Дополнительный детский 35") || !strings.Contains(screen.Text, "(доп.)") {
		t.Errorf("the list does not mark the add-on:\n%s", screen.Text)
	}
	r.press("done", stXDescription)

	req := BuildBundle(r.d, 0, 777, "", "ref1")
	if len(req.CategoryList) != 2 {
		t.Fatalf("categories = %+v", req.CategoryList)
	}
	if req.CategoryList[0].IsAddon != nil {
		t.Errorf("a new main category sends a flag: %v", *req.CategoryList[0].IsAddon)
	}
	if f := req.CategoryList[1].IsAddon; f == nil || !*f {
		t.Errorf("the add-on is not sent as one: %v", f)
	}

	// An existing category (read back on "Edit") whose mark was cleared.
	r.d.Mode, r.d.Sessions[0].SessionID, r.d.Sessions[0].Dirty = ModeEdit, "sess-1", true
	tk := r.d.ticketsOf(0)
	tk.Categories[1].TierID = "tier-extra"
	tk.Categories[1].Addon = false
	req = BuildBundle(r.d, 0, 777, "", "ref1")
	if f := req.CategoryList[1].IsAddon; f == nil || *f {
		t.Errorf("a cleared mark of an existing category must be an explicit false: %v", f)
	}
}

// An add-on can be marked as goods whose tickets do not admit (migration
// 0238, a bottle of wine next to the ticket): only an add-on offers the
// mark, clearing the add-on clears it, the bundle sends admits=false for it
// and an explicit true for an existing category, and an existing category
// with sold tickets is warned about before the save.
func TestWizard_GoodsCategories(t *testing.T) {
	r := newWizardRun(t, newFakeRefs())
	r.eventHead()
	r.firstDate()
	r.press("next", stTMode)
	r.press("mode:multi", stTKind)
	r.press("kind:parallel", stTCatName)
	r.text("Вход", stTCatPrice)
	r.text("50", stTCatPlaces)
	r.text("100", stTCatMore)
	r.press("more", stTCatName)
	r.text("Вино", stTCatPrice)
	r.text("20", stTCatPlaces)
	r.text("30", stTCatMore)

	r.press("addon", stTCatAddon)
	r.press("gd:1", stTCatAddon) // not an add-on yet: nothing to mark
	if r.d.ticketsOf(0).Categories[1].Goods {
		t.Fatal("a main category was marked as goods")
	}
	r.press("ad:1", stTCatAddon)
	screen, err := r.w.Render(context.Background(), r.ws, r.d)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fmt.Sprint(screen.Buttons), "gd:1") || strings.Contains(fmt.Sprint(screen.Buttons), "gd:0") {
		t.Errorf("only the add-on offers the goods mark: %v", screen.Buttons)
	}
	r.press("gd:1", stTCatAddon)
	r.press("ad:1", stTCatAddon) // no longer an add-on: no longer goods
	if c := r.d.ticketsOf(0).Categories[1]; c.Addon || c.Goods {
		t.Fatalf("clearing the add-on must clear goods: %+v", c)
	}
	r.press("ad:1", stTCatAddon)
	r.press("gd:1", stTCatAddon)
	r.press("done", stTCatMore)
	screen, err = r.w.Render(context.Background(), r.ws, r.d)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(screen.Text, "(товар, без входа)") {
		t.Errorf("the list does not mark the goods:\n%s", screen.Text)
	}

	req := BuildBundle(r.d, 0, 777, "", "ref1")
	if req.CategoryList[0].Admits != nil {
		t.Errorf("a new entry category sends a flag: %v", *req.CategoryList[0].Admits)
	}
	if f := req.CategoryList[1].Admits; f == nil || *f {
		t.Errorf("the goods are not sent as not admitting: %v", f)
	}

	// Read back on "Edit": an existing category sends an explicit flag, and
	// one with sold tickets is warned about on the add-on screen.
	r.d.Mode, r.d.Sessions[0].SessionID, r.d.Sessions[0].Dirty = ModeEdit, "sess-1", true
	tk := r.d.ticketsOf(0)
	tk.Categories[0].TierID = "tier-main"
	tk.Categories[1].TierID, tk.Categories[1].Sold = "tier-wine", 12
	req = BuildBundle(r.d, 0, 777, "", "ref1")
	if f := req.CategoryList[0].Admits; f == nil || !*f {
		t.Errorf("an existing entry category must send an explicit true: %v", f)
	}
	r.d.Step = stTCatAddon
	screen, err = r.w.Render(context.Background(), r.ws, r.d)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(screen.Text, "12") || !strings.Contains(screen.Text, "MACS") {
		t.Errorf("no warning about the sold tickets:\n%s", screen.Text)
	}
}
