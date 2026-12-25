package bil24compat

import (
	"encoding/json"
	"strings"
	"testing"
)

// A body without publish is told from one with false, on the way in and out.
func TestImportSessionRequest_PublishAbsentIsNotFalse(t *testing.T) {
	for body, want := range map[string]struct {
		publish, unset bool
		out            string
	}{
		`{"source":"arena","publish":true}`:  {true, false, `"publish":true`},
		`{"source":"arena","publish":false}`: {false, false, `"publish":false`},
		`{"source":"arena"}`:                 {false, true, ""},
		`{"source":"arena","publish":null}`:  {false, true, ""},
	} {
		var r ImportSessionRequest
		if err := json.Unmarshal([]byte(body), &r); err != nil {
			t.Fatal(err)
		}
		if r.Source != "arena" || r.Publish != want.publish || r.PublishUnset != want.unset {
			t.Errorf("%s: %+v", body, r)
		}
		out, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if s := string(out); !strings.Contains(s, `"source":"arena"`) || !strings.Contains(s, want.out) || strings.Contains(s, `"publish"`) != (want.out != "") || strings.Contains(s, "Unset") {
			t.Errorf("%s: written as %s", body, s)
		}
	}
	// A request built in Go says what it holds.
	if out, _ := json.Marshal(ImportSessionRequest{}); !strings.Contains(string(out), `"publish":false`) {
		t.Errorf("a request built in Go: %s", out)
	}
	if out, _ := json.Marshal(ImportSessionRequest{Publish: true, PublishUnset: true}); !strings.Contains(string(out), `"publish":true`) {
		t.Errorf("publish set on a request read without it: %s", out)
	}
	if err := json.Unmarshal([]byte(`{"publish":"yes"}`), &ImportSessionRequest{}); err == nil {
		t.Error("a string is no answer")
	}
}
