package httpserver

import (
	"context"
	"reflect"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/honboarding"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hsite"
)

// hostRecorder records what the gate asked of the Turnstile answer.
type hostRecorder struct {
	want  honboarding.Expect
	calls int
}

func (h *hostRecorder) Verify(context.Context, string, string) (bool, error) { return true, nil }

func (h *hostRecorder) VerifyScoped(_ context.Context, _, _ string, want honboarding.Expect) (bool, error) {
	h.calls++
	h.want = want
	return true, nil
}

// TestGeneralCaptchaGate: the general "my tickets" entry checks the token
// against the tickets site's host, and in production without a tickets base
// URL it answers captcha_not_configured instead of accepting any host.
func TestGeneralCaptchaGate(t *testing.T) {
	rec := &hostRecorder{}
	gate := generalCaptchaGate(hsite.Guard{Verifier: rec}, "https://tickets.example/", true)
	if got := gate(context.Background(), "tok", "198.51.100.1"); got != hsite.CaptchaOK {
		t.Fatalf("outcome %v", got)
	}
	if want := (honboarding.Expect{Action: hsite.ActionMyTickets, Hostnames: []string{"tickets.example"}}); !reflect.DeepEqual(rec.want, want) {
		t.Fatalf("expect %+v, want %+v", rec.want, want)
	}

	rec = &hostRecorder{}
	gate = generalCaptchaGate(hsite.Guard{Verifier: rec}, "", true)
	if got := gate(context.Background(), "tok", ""); got != hsite.CaptchaNotConfigured || rec.calls != 0 {
		t.Fatalf("production without base: outcome %v, calls %d", got, rec.calls)
	}

	// Outside production an empty base still checks the token, without a host.
	rec = &hostRecorder{}
	gate = generalCaptchaGate(hsite.Guard{Verifier: rec}, "", false)
	if got := gate(context.Background(), "tok", ""); got != hsite.CaptchaOK || rec.calls != 1 || len(rec.want.Hostnames) != 0 {
		t.Fatalf("development without base: outcome %v, calls %d, hosts %v", got, rec.calls, rec.want.Hostnames)
	}
}
