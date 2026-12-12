// Package ratelimit bounds what clients may ask of the server and what the
// server asks of the schedd and htcondordb.
//
// Incoming requests pass through an Incoming: a global ceiling, a cap on
// requests in flight, and token buckets kept per client (the
// authenticated account, or the client's address when there is none).
// Outgoing calls pass through a Gate: a concurrency cap plus a rate, with
// a separate, smaller lane for background work.
package ratelimit

import (
	"container/list"
	"math"
	"sync"
	"time"
)

// Rate is a token bucket: PerSecond tokens are added each second, up to
// Burst. A PerSecond of 0 is no limit.
type Rate struct {
	PerSecond float64
	Burst     int
}

// Unlimited reports whether r limits nothing.
func (r Rate) Unlimited() bool { return r.PerSecond <= 0 }

// burst is the bucket's size, at least one token.
func (r Rate) burst() float64 { return float64(max(r.Burst, 1)) }

// bucket is one token bucket's state.
type bucket struct {
	tokens float64
	last   time.Time
}

func fullBucket(r Rate, now time.Time) bucket { return bucket{tokens: r.burst(), last: now} }

func (b *bucket) refill(r Rate, now time.Time) {
	if now.After(b.last) {
		b.tokens = math.Min(r.burst(), b.tokens+now.Sub(b.last).Seconds()*r.PerSecond)
		b.last = now
	}
}

// take takes a token when there is one. Otherwise it takes nothing and
// returns how long until there is one.
func (b *bucket) take(r Rate, now time.Time) (bool, time.Duration) {
	b.refill(r, now)
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	return false, b.until(r)
}

// peek is take without taking.
func (b *bucket) peek(r Rate, now time.Time) (bool, time.Duration) {
	b.refill(r, now)
	if b.tokens >= 1 {
		return true, 0
	}
	return false, b.until(r)
}

// reserve takes a token even when that leaves the bucket in debt, and
// returns how long until the token is due. unreserve gives it back.
func (b *bucket) reserve(r Rate, now time.Time) time.Duration {
	b.refill(r, now)
	b.tokens--
	if b.tokens >= 0 {
		return 0
	}
	return seconds(-b.tokens / r.PerSecond)
}

func (b *bucket) unreserve(r Rate) { b.tokens = math.Min(r.burst(), b.tokens+1) }

// until is how long until the bucket holds a whole token.
func (b *bucket) until(r Rate) time.Duration { return seconds((1 - b.tokens) / r.PerSecond) }

func seconds(s float64) time.Duration { return time.Duration(math.Ceil(s * float64(time.Second))) }

// Keyed is a token bucket per key. It tracks at most a fixed number of
// keys: past that, the key used least recently is forgotten, and starts
// again with a full bucket if it comes back.
type Keyed struct {
	rate Rate
	max  int

	mu      sync.Mutex
	entries map[string]*list.Element
	lru     list.List // of *keyedEntry, most recently used first
	evicted int64
}

type keyedEntry struct {
	key string
	b   bucket
}

// DefaultMaxKeys is NewKeyed's bound when it is given none.
const DefaultMaxKeys = 10000

// NewKeyed returns per-key buckets of rate r, tracking at most maxKeys
// keys (DefaultMaxKeys when maxKeys is not positive).
func NewKeyed(r Rate, maxKeys int) *Keyed {
	if maxKeys <= 0 {
		maxKeys = DefaultMaxKeys
	}
	return &Keyed{rate: r, max: maxKeys, entries: map[string]*list.Element{}}
}

// Take takes a token from key's bucket. When it is empty it takes nothing
// and returns how long until it holds one. A nil Keyed, or one without a
// limit, always allows.
func (k *Keyed) Take(key string, now time.Time) (bool, time.Duration) {
	if k == nil || k.rate.Unlimited() {
		return true, 0
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.entry(key, now).b.take(k.rate, now)
}

// Return gives back a token Take took from key's bucket (the work it
// paid for was refused), up to the bucket's size.
func (k *Keyed) Return(key string) {
	if k == nil || k.rate.Unlimited() {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if el, ok := k.entries[key]; ok {
		el.Value.(*keyedEntry).b.unreserve(k.rate)
	}
}

// Peek reports whether key's bucket holds a token, without taking it or
// starting to track the key.
func (k *Keyed) Peek(key string, now time.Time) (bool, time.Duration) {
	if k == nil || k.rate.Unlimited() {
		return true, 0
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	el, ok := k.entries[key]
	if !ok {
		return true, 0
	}
	return el.Value.(*keyedEntry).b.peek(k.rate, now)
}

// entry returns key's entry, made most recently used, creating it (and
// forgetting the least recently used key when full) if needed.
func (k *Keyed) entry(key string, now time.Time) *keyedEntry {
	if el, ok := k.entries[key]; ok {
		k.lru.MoveToFront(el)
		return el.Value.(*keyedEntry)
	}
	for len(k.entries) >= k.max {
		old := k.lru.Back()
		k.lru.Remove(old)
		delete(k.entries, old.Value.(*keyedEntry).key)
		k.evicted++
	}
	e := &keyedEntry{key: key, b: fullBucket(k.rate, now)}
	k.entries[key] = k.lru.PushFront(e)
	return e
}

// Len is the number of keys tracked.
func (k *Keyed) Len() int {
	if k == nil {
		return 0
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.entries)
}

// Evicted is the number of keys forgotten to stay within the bound.
func (k *Keyed) Evicted() int64 {
	if k == nil {
		return 0
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.evicted
}

// single is one token bucket shared by every caller.
type single struct {
	rate Rate
	mu   sync.Mutex
	b    bucket
	init bool
}

func (s *single) take(now time.Time) (bool, time.Duration) {
	if s.rate.Unlimited() {
		return true, 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.init {
		s.b, s.init = fullBucket(s.rate, now), true
	}
	return s.b.take(s.rate, now)
}

func (s *single) reserve(now time.Time) time.Duration {
	if s.rate.Unlimited() {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.init {
		s.b, s.init = fullBucket(s.rate, now), true
	}
	return s.b.reserve(s.rate, now)
}

func (s *single) unreserve() {
	if s.rate.Unlimited() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b.unreserve(s.rate)
}
