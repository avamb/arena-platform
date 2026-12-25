package ratelimit

import (
	"fmt"
	"math/rand"
	"sync"
	"testing"
	"time"
)

// naive is the reference limiter: it keeps every attempt of every key.
type naive struct {
	hits   map[string][]time.Time
	max    int
	window time.Duration
}

func (n *naive) live(key string, now time.Time) []time.Time {
	var out []time.Time
	for _, t := range n.hits[key] {
		if t.After(now.Add(-n.window)) {
			out = append(out, t)
		}
	}
	return out
}

func (n *naive) allow(key string, now time.Time) bool {
	n.hits[key] = append(n.live(key, now), now)
	return len(n.hits[key]) <= n.max
}

func (n *naive) take(key string, now time.Time) bool {
	n.hits[key] = n.live(key, now)
	if len(n.hits[key]) >= n.max {
		return false
	}
	n.hits[key] = append(n.hits[key], now)
	return true
}

func (n *naive) release(key string, now time.Time) {
	if h := n.live(key, now); len(h) > 0 {
		n.hits[key] = h[:len(h)-1]
	}
}

// checkInvariants verifies the map and the order hold the same keys and no
// key holds more than maxAttempts+1 attempts.
func checkInvariants(t *testing.T, sw *SlidingWindow) {
	t.Helper()
	if len(sw.windows) != sw.order.Len() {
		t.Fatalf("map holds %d keys, order %d", len(sw.windows), sw.order.Len())
	}
	for key, el := range sw.windows {
		e := el.Value.(*entry)
		if e.key != key || len(e.hits) == 0 || len(e.hits) > sw.maxAttempts+1 {
			t.Fatalf("key %q: entry %q holds %d attempts", key, e.key, len(e.hits))
		}
	}
}

func TestDecisionsMatchReference(t *testing.T) {
	for seed := int64(1); seed <= 20; seed++ {
		rng := rand.New(rand.NewSource(seed))
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		limit := 1 + rng.Intn(6)
		sw := New(Config{MaxAttempts: limit, Window: time.Minute, Now: func() time.Time { return now }})
		ref := &naive{hits: map[string][]time.Time{}, max: limit, window: time.Minute}
		for i := 0; i < 10000; i++ {
			if rng.Intn(3) == 0 {
				now = now.Add(time.Duration(rng.Intn(15000)) * time.Millisecond)
			}
			key := fmt.Sprintf("k%d", rng.Intn(8))
			switch op := rng.Intn(20); {
			case op < 9:
				if got, want := sw.Allow(key), ref.allow(key, now); got != want {
					t.Fatalf("seed %d step %d: Allow = %v, reference %v", seed, i, got, want)
				}
			case op < 17:
				got, want := sw.Take(key), ref.take(key, now)
				if got != want {
					t.Fatalf("seed %d step %d: Take = %v, reference %v", seed, i, got, want)
				}
				if got && rng.Intn(3) == 0 {
					sw.Release(key)
					ref.release(key, now)
				}
			case op == 17:
				sw.Prune()
			case op == 18:
				sw.Reset(key)
				delete(ref.hits, key)
			default:
				if got, want := sw.Count(key), min(len(ref.live(key, now)), limit+1); got != want {
					t.Fatalf("seed %d step %d: Count = %d, reference %d", seed, i, got, want)
				}
			}
		}
		checkInvariants(t, sw)
	}
}

func TestOneOffKeysAreDroppedWithoutPrune(t *testing.T) {
	for name, ask := range map[string]func(*SlidingWindow, string) bool{
		"Allow": (*SlidingWindow).Allow,
		"Take":  (*SlidingWindow).Take,
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			sw := New(Config{MaxAttempts: 5, Window: time.Minute, Now: func() time.Time { return now }})
			peak := 0
			for i := 0; i < 100_000; i++ {
				now = now.Add(10 * time.Millisecond) // 6000 keys a window
				if !ask(sw, fmt.Sprintf("one-off-%d", i)) {
					t.Fatalf("key %d refused", i)
				}
				peak = max(peak, len(sw.windows))
			}
			if peak > 6001 {
				t.Fatalf("the map reached %d keys, one window holds 6000", peak)
			}
			now = now.Add(2 * time.Minute)
			ask(sw, "later")
			if len(sw.windows) != 1 {
				t.Fatalf("%d keys left after the window, want 1", len(sw.windows))
			}
			checkInvariants(t, sw)
		})
	}
}

func TestAllow_KeepsOnlyTheNewestAttempts(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sw := New(Config{MaxAttempts: 3, Window: time.Minute, Now: func() time.Time { return now }})
	for i := 0; i < 10_000; i++ {
		now = now.Add(time.Millisecond)
		if got, want := sw.Allow("k"), i < 3; got != want {
			t.Fatalf("attempt %d: %v, want %v", i, got, want)
		}
	}
	hits := sw.windows["k"].Value.(*entry).hits
	if len(hits) != 4 || cap(hits) > 16 {
		t.Fatalf("stored attempts: len %d cap %d, want 4", len(hits), cap(hits))
	}
}

func TestMaxKeys_ForgetsTheOldestAndServesTheNew(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sw := New(Config{MaxAttempts: 1, Window: time.Hour, MaxKeys: 100, Now: func() time.Time { return now }})
	for i := 0; i < 100; i++ {
		now = now.Add(time.Millisecond)
		sw.Allow(fmt.Sprintf("k%d", i))
	}
	now = now.Add(time.Millisecond)
	if sw.Allow("k0") { // refused, and now the most recent
		t.Fatal("k0 must be over its limit")
	}
	for i := 0; i < 50; i++ {
		now = now.Add(time.Millisecond)
		if !sw.Allow(fmt.Sprintf("new%d", i)) {
			t.Fatalf("new client %d refused", i)
		}
	}
	if len(sw.windows) != 100 {
		t.Fatalf("keys = %d, want the cap of 100", len(sw.windows))
	}
	if sw.Count("k0") == 0 || sw.Count("k99") == 0 || sw.Count("k1") != 0 || sw.Count("k50") != 0 {
		t.Fatal("the keys with the oldest activity must go first")
	}
	checkInvariants(t, sw)
	if New(Config{MaxAttempts: 1, Window: time.Hour}).maxKeys != DefaultMaxKeys {
		t.Fatal("no default cap")
	}
}

func TestConcurrentUseKeepsInvariants(t *testing.T) {
	sw := New(Config{MaxAttempts: 3, Window: time.Millisecond, MaxKeys: 50})
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 3000; i++ {
				key := fmt.Sprintf("k%d", (i*7+g)%120)
				switch i % 6 {
				case 0, 1:
					sw.Allow(key)
				case 2, 3:
					if sw.Take(key) {
						sw.Release(key)
					}
				case 4:
					sw.Count(key)
				default:
					sw.Prune()
				}
			}
		}()
	}
	wg.Wait()
	if len(sw.windows) > 50 {
		t.Fatalf("keys = %d over the cap", len(sw.windows))
	}
	checkInvariants(t, sw)
}

func BenchmarkAllow_OneOffKeysAtTheCap(b *testing.B) {
	sw := New(Config{MaxAttempts: 5, Window: time.Hour})
	for i := 0; i < b.N; i++ {
		sw.Allow(fmt.Sprintf("k%d", i))
	}
}
