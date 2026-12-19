package hshop

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// Wrong promo codes a client address may type in one shop per window before
// every checkout carrying a code is refused 429 promo.too_many_attempts until
// the window ends. Codes are 60 random bits, so guessing is hopeless anyway;
// the limit keeps a script from probing the shop at the checkout's pace.
const (
	PromoFailLimit  = 10
	PromoFailWindow = 15 * time.Minute
)

// failLimiter counts failures per key in a fixed window. It lives on the
// Handler, which the server builds once (AGENTS.md: per-request handlers lose
// such state).
type failLimiter struct {
	mu        sync.Mutex
	limit     int
	window    time.Duration
	windows   map[string]*minuteWindow
	lastSweep time.Time
}

func newFailLimiter(limit int, window time.Duration) *failLimiter {
	return &failLimiter{limit: limit, window: window, windows: map[string]*minuteWindow{}}
}

// blocked reports whether key used its failures; retry is the whole seconds
// until its window ends.
func (l *failLimiter) blocked(key string, now time.Time) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	w := l.windows[key]
	if w == nil || now.Sub(w.start) >= l.window || w.n < l.limit {
		return false, 0
	}
	left := l.window - now.Sub(w.start)
	return true, max(1, int((left+time.Second-1)/time.Second))
}

// fail counts one failure of key.
func (l *failLimiter) fail(key string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.lastSweep) > l.window {
		for k, w := range l.windows {
			if now.Sub(w.start) >= l.window {
				delete(l.windows, k)
			}
		}
		l.lastSweep = now
	}
	w := l.windows[key]
	if w == nil || now.Sub(w.start) >= l.window {
		w = &minuteWindow{start: now}
		l.windows[key] = w
	}
	w.n++
}

// promoAttemptsLimited answers 429 itself when the address typed too many
// wrong codes in this shop.
func (h *Handler) promoAttemptsLimited(w http.ResponseWriter, r *http.Request, key string) bool {
	if h.promoFails == nil {
		return false
	}
	blocked, retry := h.promoFails.blocked(key, time.Now())
	if !blocked {
		return false
	}
	w.Header().Set("Retry-After", strconv.Itoa(retry))
	writeErr(w, r, http.StatusTooManyRequests, "promo.too_many_attempts",
		"Too many promo codes were tried from this address. Wait a few minutes or place the order without a code.")
	return true
}

// promoFailed counts one refused code of key.
func (h *Handler) promoFailed(key string) {
	if h.promoFails != nil {
		h.promoFails.fail(key, time.Now())
	}
}

// countsAsWrongPromo says whether a refusal code is a wrong attempt at a code.
// A valid code that merely does not fit this cart (below the batch's minimum,
// not better than the running sale) is not a guess and must not lock the
// buyer out for the window.
func countsAsWrongPromo(code string) bool {
	switch code {
	case shop.PromoCodeBelowMinimum, shop.PromoCodeNotBetterThanSale:
		return false
	}
	return strings.HasPrefix(code, "promo.")
}
