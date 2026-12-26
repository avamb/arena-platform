//go:build integration

package himports

// Deleting an event leaves its sessions as they are. For an import they are
// deleted sessions: the dry run and the import itself say so.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat"
)

func wantSessionDeleted(t *testing.T, label string, rec *httptest.ResponseRecorder, dry ImportDryRunResponse) {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != http.StatusConflict || body.Error.Code != "import.session_deleted" {
		t.Errorf("%s: the import answers %d %s", label, rec.Code, rec.Body.String())
	}
	if len(dry.Errors) == 0 || dry.Errors[0].Code != "import.session_deleted" || dry.Valid {
		t.Errorf("%s: the dry run says %+v", label, dry.Errors)
	}
}

func TestEventBundle_TheEventIsDeleted(t *testing.T) {
	pool := import517Pool(t)
	f := newBundle525Fixture(t, context.Background(), pool)
	defer f.cleanup()
	h := newBundle525Handler(t, pool)
	p := f.date("1", "26.04.2036", false, uuid.Nil)
	first := f.send(h, p)
	f.sql(`UPDATE events SET deleted_at = now() WHERE id = $1`, first.EventID)

	byEvent := p
	byEvent.Action.ArenaEventID = first.EventID.String()
	for label, req := range map[string]bil24compat.ImportSessionRequest{
		"by its key":               p,
		"by its key and the event": byEvent,
		"by nothing but its key":   {Source: bil24compat.SourceArena, ExternalRef: p.ExternalRef},
	} {
		if label != "by nothing but its key" {
			rec, _ := f.call(h, req)
			wantSessionDeleted(t, label, rec, dryRun(t, f, h, req))
			continue
		}
		found := false
		for _, e := range dryRun(t, f, h, req).Errors {
			found = found || e.Code == "import.session_deleted"
		}
		if !found {
			t.Errorf("%s: the dry run does not name the deleted session", label)
		}
	}
	// Another key makes an event of its own, as before.
	if again := f.send(h, f.date("2", "27.04.2036", false, uuid.Nil)); !again.Created || again.EventID == first.EventID {
		t.Errorf("a new key = %+v", again)
	}
}

func TestBil24Session_TheEventIsDeleted(t *testing.T) {
	pool := import517Pool(t)
	ctx := context.Background()
	f := newImport517Fixture(t, ctx, pool)
	defer f.cleanup()
	h := newBundle525Handler(t, pool)
	p := f.payload()
	rec, first := f.call(h, p)
	if rec.Code != http.StatusOK {
		t.Fatalf("first: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := pool.Exec(ctx, `UPDATE events SET deleted_at = now() WHERE id = $1`, first.EventID); err != nil {
		t.Fatal(err)
	}
	rec, _ = f.call(h, p)
	p.Source = bil24compat.SourceBil24
	wantSessionDeleted(t, "bil24", rec, dryRun(t, &bundle525Fixture{t: t, orgID: f.orgID, userID: f.userID}, h, p))
}
