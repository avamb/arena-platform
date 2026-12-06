//go:build integration

package httpserver

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// Even an authenticated scanner device cannot use the unfinished versioned
// route. A future implementation must explicitly replace this gate only when
// the associated mode-change and copy-coverage protocol is ready.
func TestScannerAppOfflineExitV1Disabled(t *testing.T) {
	e := newMA13Env(t)
	f := e.fixture(t, "disabled-exit")
	_, device, token := e.passDeviceFor(t, f.org, "Gate", f.session)
	before := e.count(t, `SELECT count(*) FROM scanner_scans WHERE device_id = $1`, device.ID)
	status, _, _, err := e.raw(http.MethodPost, "/v1/scanner-app/scans-exit-v1", token, "", "", `{"scans":[]}`)
	if err != nil || status != http.StatusNotFound {
		t.Fatalf("disabled offline exit: status=%d err=%v", status, err)
	}
	if after := e.count(t, `SELECT count(*) FROM scanner_scans WHERE device_id = $1`, device.ID); after != before {
		t.Fatalf("disabled route changed scan count: before=%d after=%d", before, after)
	}
}

func TestScannerAppOfflineExitCapabilityNotAdvertised(t *testing.T) {
	e := newMA13Env(t)
	f := e.fixture(t, "disabled-capability")
	_, _, token := e.passDeviceFor(t, f.org, "Gate", f.session)
	status, headers, body, err := e.raw(http.MethodGet, "/v1/scanner-app/sessions/"+f.session.String(), token, "", "", "")
	if err != nil || status != http.StatusOK {
		t.Fatalf("session metadata: status=%d err=%v", status, err)
	}
	var response map[string]any
	if err := json.Unmarshal([]byte(body), &response); err != nil {
		t.Fatal(err)
	}
	value, ok := response["offline_exit_v1"].(bool)
	if !ok || value {
		t.Fatalf("offline exit capability: got %#v, want explicit false", response["offline_exit_v1"])
	}
	if headers.Get("ETag") == "" {
		t.Fatal("session metadata lacks an ETag")
	}
	status, listHeaders, listBody, err := e.raw(http.MethodGet, "/v1/scanner-app/sessions", token, "", "", "")
	if err != nil || status != http.StatusOK {
		t.Fatalf("session list: status=%d err=%v", status, err)
	}
	var list struct {
		Sessions []map[string]any `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(listBody), &list); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, session := range list.Sessions {
		if session["session_id"] != f.session.String() {
			continue
		}
		found = true
		value, ok := session["offline_exit_v1"].(bool)
		if !ok || value {
			t.Fatalf("list capability: got %#v, want explicit false", session["offline_exit_v1"])
		}
	}
	if !found || listHeaders.Get("ETag") == "" {
		t.Fatal("session list lacks the expected session or ETag")
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, e.ts.URL+"/v1/scanner-app/sessions", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("If-None-Match", listHeaders.Get("ETag"))
	res, err := e.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNotModified {
		t.Fatalf("conditional list: status=%d, want 304", res.StatusCode)
	}
}

// Existing clients may already have queued exit facts, even though the
// published Flutter revision does not create them. Disabling the new route
// must not silently reject these records on the pre-existing API.
func TestScannerAppLegacyOfflineExitStillRecorded(t *testing.T) {
	e := newMA13Env(t)
	f := e.fixture(t, "legacy-exit")
	_, _, token := e.passDeviceFor(t, f.org, "Gate", f.session)
	ticket, code := e.ticket(t, f.org, f.session, f.tier, "Legacy exit")
	record := ma13Entry(f.session, code).offline(time.Now().UTC(), "admitted")
	record["kind"] = "exit"
	answer := e.one(t, token, record)
	if answer.Verdict != "refused" || answer.reason() != "exit_disabled" {
		t.Fatalf("legacy offline exit: verdict=%s reason=%s", answer.Verdict, answer.reason())
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_scans WHERE ticket_id = $1 AND kind = 'exit'`, ticket); n != 1 {
		t.Fatalf("legacy offline exit count: %d", n)
	}
}
