package hscannerapp

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
)

func TestSessionDoesNotAdvertiseOfflineExit(t *testing.T) {
	// An existing exit-enabled session is not evidence that the offline
	// transition and copy-coverage protocol is ready.
	item := buildSessionItem(scannerapp.AppSession{ExitEnabled: true})
	encoded, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	if err := json.Unmarshal(encoded, &result); err != nil {
		t.Fatal(err)
	}
	if value, ok := result["offline_exit_v1"].(bool); !ok || value {
		t.Fatalf("offline exit capability: got %#v, want explicit false", result["offline_exit_v1"])
	}
	// An ETag from the older representation (which lacked this optional
	// field) cannot make the server return 304 for the new representation.
	legacy := bytes.Replace(encoded, []byte(`,"offline_exit_v1":false`), nil, 1)
	if bytes.Equal(legacy, encoded) {
		t.Fatal("capability field missing from encoded session")
	}
	sum := sha256.Sum256(legacy)
	oldTag := `"` + hex.EncodeToString(sum[:16]) + `"`
	newTag, err := etagOf(item)
	if err != nil {
		t.Fatal(err)
	}
	if etagMatches(oldTag, newTag) {
		t.Fatal("legacy ETag matched updated session metadata")
	}
}
