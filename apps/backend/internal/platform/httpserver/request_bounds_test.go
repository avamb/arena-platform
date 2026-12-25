package httpserver

import (
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
)

// The API server reads headers of ordinary size and answers 431 above 64 KB.
func TestServer_RequestHeadersAreBounded(t *testing.T) {
	s := New(Options{Config: &config.Config{
		HTTPListenAddr: "127.0.0.1:0",
		RequestTimeout: 5 * time.Second,
		BodyLimitBytes: 1 << 20,
		AppEnv:         config.EnvDevelopment,
	}})
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.srv.Serve(l) }()
	defer func() { _ = s.srv.Close() }()

	status := func(size int) int {
		req, err := http.NewRequest(http.MethodGet, "http://"+l.Addr().String()+"/healthz", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Filler", strings.Repeat("a", size))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if got := status(48 << 10); got != http.StatusOK {
		t.Errorf("48 KB of headers: status = %d, want 200", got)
	}
	if got := status(80 << 10); got != http.StatusRequestHeaderFieldsTooLarge {
		t.Errorf("80 KB of headers: status = %d, want 431", got)
	}
}

// A long key is stored short; different ones keep different buckets.
func TestPublicFeedRateLimiter_LongKeysAreStoredShort(t *testing.T) {
	rl := newPublicFeedRateLimiter(1, 1, 100)
	rl.promoFailTokenLimit, rl.promoFailIPLimit = 1, 100
	long := strings.Repeat("t", 50_000)
	if ok, _ := rl.CheckFeedToken(long + "a"); !ok {
		t.Fatal("first request refused")
	}
	if ok, _ := rl.CheckFeedToken(long + "a"); ok {
		t.Fatal("the limit of a long token does not hold")
	}
	if ok, _ := rl.CheckFeedToken(long + "b"); !ok {
		t.Fatal("two long tokens share a bucket")
	}
	if _, full, _ := rl.ReservePromoAttempt(long, "198.51.100.1"); full {
		t.Fatal("first promo attempt refused")
	}
	if _, full, _ := rl.ReservePromoAttempt(long, "198.51.100.1"); !full {
		t.Fatal("the promo limit of a long token does not hold")
	}
	for _, m := range []map[string]*rateLimiterWindow{rl.feedTokens, rl.promoFailTokens} {
		for key := range m {
			if len(key) > maxLimitKeyBytes {
				t.Errorf("a key of %d bytes is stored", len(key))
			}
		}
	}
}
