package hscannerapp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
)

// A hint carries the type and the date, nothing else; the other messages
// carry the type only.
func TestSocketMessage_CarriesOnlyTypeAndDate(t *testing.T) {
	id := uuid.New()
	cases := []struct {
		msg  SocketMessage
		keys int
	}{
		{SocketMessage{Type: SocketMsgChanges, SessionID: &id}, 2},
		{SocketMessage{Type: SocketMsgPing}, 1},
		{SocketMessage{Type: SocketMsgRevoked}, 1},
		{SocketMessage{Type: SocketMsgPassClosed}, 1},
	}
	for _, c := range cases {
		b, err := json.Marshal(c.msg)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		if len(m) != c.keys || m["type"] != c.msg.Type {
			t.Fatalf("%s: %s", c.msg.Type, b)
		}
	}
}

func TestHandleWS_WithoutDependenciesIs503(t *testing.T) {
	h := New(nil, nil)
	for _, target := range []string{"/v1/scanner-app/ws?ticket=x", "/v1/scanner-app/ws"} {
		rec := httptest.NewRecorder()
		h.HandleWS(rec, httptest.NewRequest(http.MethodGet, target, nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s: %d", target, rec.Code)
		}
	}
}

func TestHandleWSTicket_WithoutDeviceIs401(t *testing.T) {
	h := New(nil, nil)
	rec := httptest.NewRecorder()
	h.HandleWSTicket(rec, httptest.NewRequest(http.MethodPost, "/v1/scanner-app/ws-ticket", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no device: %d", rec.Code)
	}
}

func TestIsSocketRejection(t *testing.T) {
	for _, err := range []error{scannerapp.ErrWSTicketInvalid, scannerapp.ErrUnknown, scannerapp.ErrRevoked, scannerapp.ErrAccessEnded} {
		if !isSocketRejection(err) {
			t.Fatalf("%v is not a rejection", err)
		}
	}
	if isSocketRejection(http.ErrServerClosed) {
		t.Fatal("an infrastructure error taken for a rejection")
	}
}
