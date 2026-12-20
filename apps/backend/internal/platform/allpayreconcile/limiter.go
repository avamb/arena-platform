package allpayreconcile

import "time"

// loginLimiter counts the requests of the last `per` for each API login.
// AllPay's limit belongs to the login, and several configurations may share
// one. A pass is the only user, so there is no lock.
type loginLimiter struct {
	max  int
	per  time.Duration
	sent map[string][]time.Time
}

func newLoginLimiter(limit int, per time.Duration) *loginLimiter {
	return &loginLimiter{max: limit, per: per, sent: map[string][]time.Time{}}
}

// allow reports whether one more request of login may go out at now, and
// counts it when it may.
func (l *loginLimiter) allow(login string, now time.Time) bool {
	kept := make([]time.Time, 0, l.max)
	for _, t := range l.sent[login] {
		if now.Sub(t) < l.per {
			kept = append(kept, t)
		}
	}
	ok := len(kept) < l.max
	if ok {
		kept = append(kept, now)
	}
	l.sent[login] = kept
	return ok
}
