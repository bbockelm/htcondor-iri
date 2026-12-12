package ratelimit

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// GateConfig configures a Gate. Zero values are no limit.
type GateConfig struct {
	// Name is the destination, as errors and logs name it ("schedd").
	Name string
	// Concurrency caps the calls in progress at once.
	Concurrency int
	// Rate bounds how often calls start.
	Rate Rate
	// MaxWait is the longest a call waits for room before it is refused
	// with a *BusyError. The caller's context bounds the wait too.
	MaxWait time.Duration
	// Logger receives one warning per refusal reason every few seconds;
	// nil means slog.Default().
	Logger *slog.Logger
}

// BackgroundShare is the background lane's part of each of a Gate's
// limits: a quarter, and at least one call.
const BackgroundShare = 4

// BusyRetryAfter is the Retry-After of a call refused for want of a free
// slot rather than of rate.
const BusyRetryAfter = 5 * time.Second

// Gate bounds the calls the server makes to one destination. Calls whose
// context is marked by Background go through a lane of their own, a
// quarter of the size of the interactive lane, so background work can
// neither crowd out requests nor be starved by them.
//
// A nil *Gate lets every call through.
type Gate struct {
	name    string
	maxWait time.Duration
	lanes   [2]*lane
	log     *slog.Logger
	sample  *Sampler

	nCalls, nWaited, nBusy, nCanceled atomic.Int64
	waitNanos                         atomic.Int64
	inFlight                          atomic.Int64
}

type lane struct {
	sem  chan struct{} // nil: no cap
	rate single
}

const (
	interactive = 0
	background  = 1
)

// NewGate returns a Gate for c.
func NewGate(c GateConfig) *Gate {
	g := &Gate{name: c.Name, maxWait: c.MaxWait, log: c.Logger, sample: NewSampler(10 * time.Second)}
	if g.log == nil {
		g.log = slog.Default()
	}
	share := func(n int) int { return max(1, n/BackgroundShare) }
	g.lanes[interactive] = newLane(c.Concurrency, c.Rate)
	bg := Rate{}
	if !c.Rate.Unlimited() {
		bg = Rate{PerSecond: c.Rate.PerSecond / BackgroundShare, Burst: share(c.Rate.Burst)}
	}
	bgConc := 0
	if c.Concurrency > 0 {
		bgConc = share(c.Concurrency)
	}
	g.lanes[background] = newLane(bgConc, bg)
	return g
}

func newLane(concurrency int, r Rate) *lane {
	l := &lane{rate: single{rate: r}}
	if concurrency > 0 {
		l.sem = make(chan struct{}, concurrency)
	}
	return l
}

type backgroundKey struct{}

// Background marks ctx as background work: calls made with it go through
// each Gate's background lane.
func Background(ctx context.Context) context.Context {
	return context.WithValue(ctx, backgroundKey{}, true)
}

// IsBackground reports whether ctx is marked by Background.
func IsBackground(ctx context.Context) bool {
	b, _ := ctx.Value(backgroundKey{}).(bool)
	return b
}

type cleanupKey struct{}

// Cleanup marks ctx as cleaning up after work already done, such as
// removing a job whose submission failed halfway: calls made with it are
// counted but never wait or are refused, so a busy Gate cannot leave the
// work half done.
func Cleanup(ctx context.Context) context.Context {
	return context.WithValue(ctx, cleanupKey{}, true)
}

func isCleanup(ctx context.Context) bool {
	b, _ := ctx.Value(cleanupKey{}).(bool)
	return b
}

// BusyError refuses a call the destination had no room for within the
// Gate's wait.
type BusyError struct {
	// Target is the Gate's name.
	Target string
	// RetryAfter is when a retry may find room.
	RetryAfter time.Duration
}

func (e *BusyError) Error() string {
	return fmt.Sprintf("the server's calls to the %s are queued past their wait; retry in %s", e.Target, e.RetryAfter.Round(time.Second))
}

func noop() {}

// Enter waits for room for one call and returns the function that ends
// it; call it exactly once when the call is done. When the wait passes
// the Gate's MaxWait, Enter returns a *BusyError; when ctx ends first,
// ctx's error.
func (g *Gate) Enter(ctx context.Context) (done func(), err error) {
	if g == nil {
		return noop, nil
	}
	if isCleanup(ctx) {
		g.nCalls.Add(1)
		g.inFlight.Add(1)
		var once sync.Once
		return func() { once.Do(func() { g.inFlight.Add(-1) }) }, nil
	}
	l := g.lanes[interactive]
	if IsBackground(ctx) {
		l = g.lanes[background]
	}
	start := time.Now()
	wctx := ctx
	if g.maxWait > 0 {
		var cancel context.CancelFunc
		wctx, cancel = context.WithTimeout(ctx, g.maxWait)
		defer cancel()
	}
	waited := false
	if l.sem != nil {
		select {
		case l.sem <- struct{}{}:
		default:
			waited = true
			select {
			case l.sem <- struct{}{}:
			case <-wctx.Done():
				return nil, g.refuse(ctx, "concurrency", BusyRetryAfter, start)
			}
		}
	}
	release := func() {
		if l.sem != nil {
			<-l.sem
		}
	}
	if d := l.rate.reserve(time.Now()); d > 0 {
		waited = true
		if dl, ok := wctx.Deadline(); ok && time.Now().Add(d).After(dl) {
			// The token comes due after the wait would end: refuse now.
			l.rate.unreserve()
			release()
			return nil, g.refuse(ctx, "rate", d, start)
		}
		t := time.NewTimer(d)
		select {
		case <-t.C:
		case <-wctx.Done():
			t.Stop()
			l.rate.unreserve()
			release()
			return nil, g.refuse(ctx, "rate", d, start)
		}
	}
	g.nCalls.Add(1)
	if waited {
		g.nWaited.Add(1)
		g.waitNanos.Add(int64(time.Since(start)))
	}
	g.inFlight.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			g.inFlight.Add(-1)
			release()
		})
	}, nil
}

// refuse ends a wait cut short: by the caller's own context (its error),
// or by the Gate's MaxWait or a token due after it (a *BusyError).
func (g *Gate) refuse(ctx context.Context, why string, retry time.Duration, start time.Time) error {
	if err := ctx.Err(); err != nil {
		g.nCanceled.Add(1)
		g.waitNanos.Add(int64(time.Since(start)))
		return fmt.Errorf("waiting to call the %s: %w", g.name, context.Cause(ctx))
	}
	g.nBusy.Add(1)
	g.waitNanos.Add(int64(time.Since(start)))
	retry = max(retry, time.Second)
	if ok, suppressed := g.sample.Allow(why); ok {
		g.log.Warn("outgoing calls queued past their wait; refusing", "target", g.name, "limit", why,
			"max_wait", g.maxWait, "retry_after", retry.Round(time.Second), "suppressed", suppressed)
	}
	return &BusyError{Target: g.name, RetryAfter: retry}
}

// GateStats counts a Gate's calls.
type GateStats struct {
	// Calls is the calls let through; Waited, those of them that waited.
	Calls, Waited int64
	// Busy is the calls refused with a *BusyError; Canceled, those whose
	// caller gave up while waiting.
	Busy, Canceled int64
	// WaitTime is the total time calls spent waiting.
	WaitTime time.Duration
	// InFlight is the calls in progress now.
	InFlight int64
}

// Stats returns g's counters. A nil Gate has none.
func (g *Gate) Stats() GateStats {
	if g == nil {
		return GateStats{}
	}
	return GateStats{
		Calls: g.nCalls.Load(), Waited: g.nWaited.Load(),
		Busy: g.nBusy.Load(), Canceled: g.nCanceled.Load(),
		WaitTime: time.Duration(g.waitNanos.Load()),
		InFlight: g.inFlight.Load(),
	}
}

// Name is the Gate's destination.
func (g *Gate) Name() string {
	if g == nil {
		return ""
	}
	return g.name
}
