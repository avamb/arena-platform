// Package ratelimit provides a simple in-memory sliding-window rate limiter
// used by the login endpoint (feature #115).
//
// Design notes:
//   - Keys are arbitrary strings (e.g. "ip:email" composites).
//   - A sliding window of size WindowSize is maintained per key; timestamps
//     of past hits within the window are stored in a slice.
//   - Allow() returns true when the request is permitted, false when the
//     key has exceeded MaxAttempts within the window.
//   - The limiter is safe for concurrent use.
//   - Memory is bounded in both directions. A key keeps at most
//     MaxAttempts+1 timestamps, all a decision ever needs. Keys are held in
//     the order of their last recorded attempt, so every Allow and Take drops
//     the expired ones from the front without a full sweep (each key is
//     dropped once: O(1) amortised), and MaxKeys caps the keys kept at once.
//   - An explicit Purge() is available for testing.
//
// For production deployments this limiter should be replaced (or augmented)
// by a Redis-backed implementation so limits are enforced across multiple
// instances. The interface boundary (Limiter) enables that swap without
// changing call sites.
package ratelimit

import (
	"container/list"
	"sync"
	"time"
)

// Limiter is the minimal interface satisfied by SlidingWindow. Wire this
// interface into handlers so tests can substitute a no-op or strict limiter.
type Limiter interface {
	// Allow returns true when the given key has not exceeded the configured
	// limit within the sliding window, and records the attempt. Returns
	// false (rate limited) otherwise — the attempt is still recorded.
	Allow(key string) bool

	// Count returns the number of attempts recorded for key within the
	// current window, at most MaxAttempts+1 (older ones are not kept). Used
	// by tests to verify the counter increments.
	Count(key string) int

	// Reset clears all recorded attempts for key. Used by tests and after
	// successful authentication to give the caller a clean slate.
	Reset(key string)
}

// SlidingWindow is a thread-safe, in-memory sliding window rate limiter.
type SlidingWindow struct {
	mu      sync.Mutex
	windows map[string]*list.Element // of *entry
	// order holds the entries by last recorded attempt, oldest at the front.
	// Release may leave an entry behind its place; it is then dropped a little
	// later (never earlier) than it expires.
	order       *list.List
	maxAttempts int
	maxKeys     int
	window      time.Duration
	nowFn       func() time.Time // injectable for deterministic tests
}

// entry is the window of one key; hits is never empty, oldest first.
type entry struct {
	key  string
	hits []time.Time
}

// DefaultMaxKeys is the number of keys a limiter keeps when Config.MaxKeys is
// not set.
const DefaultMaxKeys = 200_000

// Config configures a SlidingWindow limiter.
type Config struct {
	// MaxAttempts is the number of allowed requests within Window before
	// subsequent requests are denied.
	MaxAttempts int

	// Window is the duration of the sliding window.
	Window time.Duration

	// MaxKeys caps the number of keys kept at once. When a new key does not
	// fit, the key with the oldest last attempt is forgotten; the new one is
	// never refused for lack of room. Zero or less means DefaultMaxKeys.
	MaxKeys int

	// Now is an optional clock function for deterministic tests. Defaults
	// to time.Now when nil.
	Now func() time.Time
}

// New constructs a SlidingWindow limiter with the supplied configuration.
// Panics when MaxAttempts <= 0 or Window <= 0.
func New(cfg Config) *SlidingWindow {
	if cfg.MaxAttempts <= 0 {
		// allow:panic: constructor-time configuration validation. New is called
		// from boot wiring with a literal Config; a non-positive value is a
		// programmer error, not a user-supplied input.
		panic("ratelimit: MaxAttempts must be > 0")
	}
	if cfg.Window <= 0 {
		// allow:panic: constructor-time configuration validation (see MaxAttempts).
		panic("ratelimit: Window must be > 0")
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	maxKeys := cfg.MaxKeys
	if maxKeys <= 0 {
		maxKeys = DefaultMaxKeys
	}
	return &SlidingWindow{
		windows:     make(map[string]*list.Element),
		order:       list.New(),
		maxAttempts: cfg.MaxAttempts,
		maxKeys:     maxKeys,
		window:      cfg.Window,
		nowFn:       nowFn,
	}
}

// dropLocked forgets one key.
func (sw *SlidingWindow) dropLocked(el *list.Element) {
	delete(sw.windows, el.Value.(*entry).key)
	sw.order.Remove(el)
}

// dropExpiredLocked forgets the keys at the front of the order whose last
// attempt is outside the window.
func (sw *SlidingWindow) dropExpiredLocked(cutoff time.Time) {
	for el := sw.order.Front(); el != nil; el = sw.order.Front() {
		hits := el.Value.(*entry).hits
		if hits[len(hits)-1].After(cutoff) {
			return
		}
		sw.dropLocked(el)
	}
}

// liveHits filters hits in place down to those after cutoff.
func liveHits(hits []time.Time, cutoff time.Time) []time.Time {
	valid := hits[:0]
	for _, t := range hits {
		if t.After(cutoff) {
			valid = append(valid, t)
		}
	}
	return valid
}

// recordLocked adds an attempt to key and returns how many are in its window
// (at most maxAttempts+1). el is the element of key, nil for a new key.
func (sw *SlidingWindow) recordLocked(el *list.Element, key string, now time.Time) int {
	if el == nil {
		for len(sw.windows) >= sw.maxKeys {
			sw.dropLocked(sw.order.Front())
		}
		sw.windows[key] = sw.order.PushBack(&entry{key: key, hits: []time.Time{now}})
		return 1
	}
	e := el.Value.(*entry)
	if extra := len(e.hits) - sw.maxAttempts; extra > 0 {
		// Only the newest maxAttempts+1 can matter, this attempt included.
		e.hits = e.hits[:copy(e.hits, e.hits[extra:])]
	}
	e.hits = append(e.hits, now)
	sw.order.MoveToBack(el)
	return len(e.hits)
}

// beginLocked drops the expired keys and returns the element of key with only
// its live attempts, nil when it has none.
func (sw *SlidingWindow) beginLocked(key string, now time.Time) *list.Element {
	cutoff := now.Add(-sw.window)
	sw.dropExpiredLocked(cutoff)
	el := sw.windows[key]
	if el == nil {
		return nil
	}
	e := el.Value.(*entry)
	live := liveHits(e.hits, cutoff)
	if len(live) == 0 {
		sw.dropLocked(el)
		return nil
	}
	e.hits = live
	return el
}

// Allow reports whether the key is within the allowed rate and records the
// current attempt. It returns false (and still records) when the limit is
// exceeded, so a key that keeps asking stays refused.
func (sw *SlidingWindow) Allow(key string) bool {
	sw.mu.Lock()
	defer sw.mu.Unlock()

	now := sw.nowFn()
	// Allow if count (including this attempt) does not exceed the limit.
	return sw.recordLocked(sw.beginLocked(key, now), key, now) <= sw.maxAttempts
}

// Take records an attempt only when the key is still under the limit and
// reports whether it did. Unlike Allow, a refused attempt is NOT recorded:
// Take counts a quota of things done (a paid model call), not guesses, so a
// caller that keeps asking after the limit does not push its own window
// further out.
func (sw *SlidingWindow) Take(key string) bool {
	sw.mu.Lock()
	defer sw.mu.Unlock()

	now := sw.nowFn()
	el := sw.beginLocked(key, now)
	if el != nil && len(el.Value.(*entry).hits) >= sw.maxAttempts {
		return false
	}
	sw.recordLocked(el, key, now)
	return true
}

// Count returns the number of attempts within the current sliding window for
// the given key, at most MaxAttempts+1. Does not modify state.
func (sw *SlidingWindow) Count(key string) int {
	sw.mu.Lock()
	defer sw.mu.Unlock()

	now := sw.nowFn()
	cutoff := now.Add(-sw.window)
	el := sw.windows[key]
	if el == nil {
		return 0
	}
	count := 0
	for _, t := range el.Value.(*entry).hits {
		if t.After(cutoff) {
			count++
		}
	}
	return count
}

// Release gives back the slot a successful Take (or Allow) recorded last for
// key: the most recent record is removed, expired ones are pruned. It is for
// a caller that took a slot and then could not use it (a second quota
// refused), so the slot is not burnt. A key with no record is left alone.
func (sw *SlidingWindow) Release(key string) {
	sw.mu.Lock()
	defer sw.mu.Unlock()

	el := sw.windows[key]
	if el == nil {
		return
	}
	e := el.Value.(*entry)
	live := liveHits(e.hits, sw.nowFn().Add(-sw.window))
	if len(live) <= 1 {
		sw.dropLocked(el)
		return
	}
	e.hits = live[:len(live)-1]
}

// Reset removes all recorded attempts for the given key. Call this after a
// successful login to give the caller a fresh window.
func (sw *SlidingWindow) Reset(key string) {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	if el := sw.windows[key]; el != nil {
		sw.dropLocked(el)
	}
}

// Purge removes all entries from all keys. Useful in tests that need a clean
// state between sub-tests.
func (sw *SlidingWindow) Purge() {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	sw.windows = make(map[string]*list.Element)
	sw.order.Init()
}

// Prune deletes every key that has no hit left inside the window. Allow and
// Take already drop expired keys as they go, so a caller needs Prune only to
// free the memory of a limiter that is no longer asked.
func (sw *SlidingWindow) Prune() {
	sw.mu.Lock()
	defer sw.mu.Unlock()

	cutoff := sw.nowFn().Add(-sw.window)
	for el := sw.order.Front(); el != nil; {
		next := el.Next()
		hits := el.Value.(*entry).hits
		if !hits[len(hits)-1].After(cutoff) {
			sw.dropLocked(el)
		}
		el = next
	}
}
