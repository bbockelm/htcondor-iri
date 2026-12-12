package metrics

import (
	"sync"
	"time"
)

// minuteSlots is how many minutes of request counts are kept.
const minuteSlots = 60

// minutes counts this process's requests per minute, for the dashboards'
// "now" rates.
type minutes struct {
	mu    sync.Mutex
	slots [minuteSlots]minuteCount
}

type minuteCount struct {
	minute                               int64 // Unix minute the counts are for
	requests, clientErrors, serverErrors int64
}

func newMinutes() *minutes { return &minutes{} }

func (m *minutes) add(t time.Time, code int) {
	min := t.Unix() / 60
	m.mu.Lock()
	defer m.mu.Unlock()
	s := &m.slots[min%minuteSlots]
	if s.minute != min {
		*s = minuteCount{minute: min}
	}
	s.requests++
	switch {
	case code >= 500:
		s.serverErrors++
	case code >= 400:
		s.clientErrors++
	}
}

// Rates are request counts over a recent span of minutes.
type Rates struct {
	// Minutes is the span, ending with the current minute.
	Minutes      int   `json:"minutes"`
	Requests     int64 `json:"requests"`
	ClientErrors int64 `json:"client_errors"`
	ServerErrors int64 `json:"server_errors"`
}

// sum is the counts of the last n minutes, the current one included.
func (m *minutes) sum(now time.Time, n int) Rates {
	n = min(max(n, 1), minuteSlots)
	cur := now.Unix() / 60
	r := Rates{Minutes: n}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.slots {
		if s.minute > cur-int64(n) && s.minute <= cur {
			r.Requests += s.requests
			r.ClientErrors += s.clientErrors
			r.ServerErrors += s.serverErrors
		}
	}
	return r
}

// Recent is this process's request counts over the last n minutes (at
// most 60).
func (m *Metrics) Recent(n int) Rates {
	if m == nil {
		return Rates{Minutes: n}
	}
	return m.recent.sum(m.now(), n)
}
