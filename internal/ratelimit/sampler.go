package ratelimit

import (
	"sync"
	"time"
)

// Sampler lets one event per key through every interval and counts the
// rest, so a flood of refusals logs a line now and then rather than one
// per request. Keys are a small fixed set, such as refusal reasons.
type Sampler struct {
	every time.Duration

	mu         sync.Mutex
	last       map[string]time.Time
	suppressed map[string]int64
}

// NewSampler returns a Sampler letting one event per key through each
// interval.
func NewSampler(every time.Duration) *Sampler {
	return &Sampler{every: every, last: map[string]time.Time{}, suppressed: map[string]int64{}}
}

// Allow reports whether key's event may be logged now and, when it may,
// how many of key's events were held back since the last one.
func (s *Sampler) Allow(key string) (ok bool, suppressed int64) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if last, seen := s.last[key]; seen && now.Sub(last) < s.every {
		s.suppressed[key]++
		return false, 0
	}
	s.last[key] = now
	n := s.suppressed[key]
	s.suppressed[key] = 0
	return true, n
}
