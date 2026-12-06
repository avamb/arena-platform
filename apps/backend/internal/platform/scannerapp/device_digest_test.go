package scannerapp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestDeviceDoesNotExposeCredentialDigest(t *testing.T) {
	const secret = "test-credential-digest"
	d := Device{authTokenHash: tokenDigest(secret)}
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{string(b), fmt.Sprintf("%v", d), fmt.Sprintf("%+v", d), fmt.Sprintf("%#v", d)} {
		if strings.Contains(value, secret) {
			t.Fatal("credential digest appeared in device output")
		}
	}
	for _, jsonHandler := range []bool{false, true} {
		var out bytes.Buffer
		var handler slog.Handler = slog.NewTextHandler(&out, nil)
		if jsonHandler {
			handler = slog.NewJSONHandler(&out, nil)
		}
		slog.New(handler).Info("device", "device", d)
		slog.New(handler).Info("nested", slog.Any("payload", struct{ Device Device }{d}))
		if strings.Contains(out.String(), secret) {
			t.Fatal("credential digest appeared in structured log")
		}
	}
}
