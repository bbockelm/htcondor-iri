package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"
)

var t0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func TestKeyedIsolatesKeys(t *testing.T) {
	k := NewKeyed(Rate{PerSecond: 2, Burst: 3}, 0)
	for i := range 3 {
		if ok, _ := k.Take("alice", t0); !ok {
			t.Fatalf("alice's request %d refused within the burst", i+1)
		}
	}
	ok, wait := k.Take("alice", t0)
	if ok {
		t.Fatal("alice's fourth request allowed past a burst of 3")
	}
	if wait != 500*time.Millisecond {
		t.Errorf("wait %v, want 500ms at 2/s", wait)
	}
	if ok, _ := k.Take("bob", t0); !ok {
		t.Fatal("bob refused because alice spent her burst")
	}
	// Half a second later alice has one token again, and only one.
	if ok, _ := k.Take("alice", t0.Add(500*time.Millisecond)); !ok {
		t.Fatal("alice refused after her bucket refilled one token")
	}
	if ok, _ := k.Take("alice", t0.Add(500*time.Millisecond)); ok {
		t.Fatal("alice allowed two requests on one refilled token")
	}
}

func TestKeyedEvictsLeastRecentlyUsed(t *testing.T) {
	k := NewKeyed(Rate{PerSecond: 1, Burst: 1}, 3)
	for i := range 3 {
		k.Take(fmt.Sprint("k", i), t0)
	}
	// k0 is used again, so k1 is now the least recently used.
	k.Take("k0", t0)
	k.Take("k3", t0)
	k.Take("k4", t0)
	if n := k.Len(); n != 3 {
		t.Fatalf("tracking %d keys, want the bound 3", n)
	}
	if n := k.Evicted(); n != 2 {
		t.Fatalf("evicted %d, want 2", n)
	}
	// k0 survived and is still spent; k1 was forgotten and starts full.
	if ok, _ := k.Peek("k0", t0); ok {
		t.Error("k0 was evicted although used recently")
	}
	if ok, _ := k.Take("k1", t0); !ok {
		t.Error("k1 was not forgotten")
	}
	for i := range 10000 {
		k.Take(fmt.Sprint("flood", i), t0)
	}
	if n := k.Len(); n != 3 {
		t.Fatalf("after a flood of keys, tracking %d, want 3", n)
	}
}

func TestKeyedPeekTracksNothing(t *testing.T) {
	k := NewKeyed(Rate{PerSecond: 1, Burst: 1}, 0)
	if ok, _ := k.Peek("x", t0); !ok {
		t.Fatal("an unknown key has a full bucket")
	}
	if k.Len() != 0 {
		t.Fatal("Peek started tracking a key")
	}
	if ok, _ := (*Keyed)(nil).Take("x", t0); !ok {
		t.Fatal("a nil Keyed refused")
	}
	if ok, _ := NewKeyed(Rate{}, 0).Take("x", t0); !ok {
		t.Fatal("an unlimited Keyed refused")
	}
}

func clock(at *time.Time) func() time.Time { return func() time.Time { return *at } }

func TestIncomingAttribution(t *testing.T) {
	now := t0
	in := NewIncoming(IncomingConfig{
		Client:      Rate{PerSecond: 1, Burst: 2},
		AuthFailure: Rate{PerSecond: 1, Burst: 2},
		Now:         clock(&now),
	})
	ctx := context.Background()

	// Without credentials: charged to the address when it begins.
	for i := range 2 {
		r, ref := in.Begin("192.0.2.1", false, NoCredential)
		if ref != nil {
			t.Fatalf("anonymous request %d refused: %+v", i+1, ref)
		}
		r.End(200)
	}
	if _, ref := in.Begin("192.0.2.1", false, NoCredential); ref == nil || ref.Reason != ReasonClient || ref.Key != "address:192.0.2.1" {
		t.Fatalf("third anonymous request: %+v, want a client refusal for the address", ref)
	}

	// With credentials from the same address: charged to the account,
	// whose bucket is its own.
	for i := range 2 {
		r, ref := in.Begin("192.0.2.1", false, Bearer)
		if ref != nil {
			t.Fatalf("alice's request %d refused at Begin: %+v", i+1, ref)
		}
		if ref := Admit(WithRequest(ctx, r), "alice"); ref != nil {
			t.Fatalf("alice's request %d refused: %+v", i+1, ref)
		}
		r.End(200)
	}
	r, _ := in.Begin("192.0.2.1", false, Bearer)
	if ref := Admit(WithRequest(ctx, r), "alice"); ref == nil || ref.Key != "account:alice" || ref.RetryAfter != time.Second {
		t.Fatalf("alice's third request: %+v, want a refusal for account:alice, retry in 1s", ref)
	}
	r.End(429)

	// Refused credentials spend the address's auth-failure bucket; once
	// it is empty, requests with credentials are refused unread.
	for range 2 {
		r, ref := in.Begin("198.51.100.9", false, Bearer)
		if ref != nil {
			t.Fatalf("refused before the auth-failure bucket was spent: %+v", ref)
		}
		r.End(401)
	}
	if _, ref := in.Begin("198.51.100.9", false, Bearer); ref == nil || ref.Reason != ReasonAuthFailure {
		t.Fatalf("got %+v, want an auth-failure refusal", ref)
	}
	if _, ref := in.Begin("198.51.100.10", false, Bearer); ref != nil {
		t.Fatalf("another address refused for the first one's failures: %+v", ref)
	}

	s := in.Stats()
	if s.Refused[ReasonClient] != 2 || s.Refused[ReasonAuthFailure] != 1 || s.TotalRefused() != 3 {
		t.Errorf("stats %+v", s.Refused)
	}
}

func TestIncomingInFlightAndGlobal(t *testing.T) {
	now := t0
	in := NewIncoming(IncomingConfig{InFlight: 2, Global: Rate{PerSecond: 1, Burst: 3}, Now: clock(&now)})
	a, _ := in.Begin("a", false, NoCredential)
	b, _ := in.Begin("b", false, NoCredential)
	if _, ref := in.Begin("c", false, NoCredential); ref == nil || ref.Reason != ReasonInFlight {
		t.Fatalf("third request in flight: %+v, want refused", ref)
	}
	a.End(200)
	a.End(200) // a second End is harmless
	c, ref := in.Begin("c", false, NoCredential)
	if ref != nil {
		t.Fatalf("refused with a slot free: %+v", ref)
	}
	b.End(200)
	c.End(200)
	if got := in.Stats().InFlight; got != 0 {
		t.Fatalf("in flight %d after every request ended", got)
	}
	// Three global tokens are spent (a, b, c); the refusal took none.
	if _, ref := in.Begin("d", false, NoCredential); ref == nil || ref.Reason != ReasonGlobal {
		t.Fatalf("got %+v, want the global limit", ref)
	}
	now = now.Add(time.Second)
	d, ref := in.Begin("d", false, NoCredential)
	if ref != nil {
		t.Fatalf("refused after the global bucket refilled: %+v", ref)
	}
	d.End(200)
}

func TestIncomingWriteAndLogin(t *testing.T) {
	now := t0
	in := NewIncoming(IncomingConfig{Write: Rate{PerSecond: 1, Burst: 1}, Login: Rate{PerSecond: 1, Burst: 1}, Now: clock(&now)})
	ctx := context.Background()
	r, _ := in.Begin("192.0.2.1", false, Bearer)
	rctx := WithRequest(ctx, r)
	Admit(rctx, "alice")
	if ref := AdmitWrite(rctx); ref != nil {
		t.Fatalf("first write refused: %+v", ref)
	}
	if ref := AdmitWrite(rctx); ref == nil || ref.Reason != ReasonWrite || ref.Key != "account:alice" {
		t.Fatalf("second write: %+v", ref)
	}
	r.End(200)
	l, ref := in.Begin("192.0.2.1", true, NoCredential)
	if ref != nil {
		t.Fatalf("first login refused: %+v", ref)
	}
	l.End(200)
	if _, ref := in.Begin("192.0.2.1", true, NoCredential); ref == nil || ref.Reason != ReasonLogin {
		t.Fatalf("second login: %+v", ref)
	}
	// Without limits in front, the admit calls do nothing.
	if Admit(ctx, "alice") != nil || AdmitWrite(ctx) != nil || AdmitAddress(ctx) != nil {
		t.Fatal("admit refused without a request in the context")
	}
}

func TestGateWaitEndsWithTheCallersContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := NewGate(GateConfig{Name: "schedd", Concurrency: 1})
		done, err := g.Enter(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		errc := make(chan error, 1)
		go func() {
			_, err := g.Enter(ctx)
			errc <- err
		}()
		synctest.Wait() // the second call is waiting for the slot
		select {
		case err := <-errc:
			t.Fatalf("second call returned %v with the slot taken", err)
		default:
		}
		cancel()
		err = <-errc
		var busy *BusyError
		if !errors.Is(err, context.Canceled) || errors.As(err, &busy) {
			t.Fatalf("err %v, want the caller's cancellation and not busy", err)
		}
		if s := g.Stats(); s.Canceled != 1 || s.Busy != 0 || s.InFlight != 1 {
			t.Fatalf("stats %+v", s)
		}
		done()
		done() // idempotent
		if s := g.Stats(); s.InFlight != 0 {
			t.Fatalf("in flight %d after done", s.InFlight)
		}
		if _, err := g.Enter(context.Background()); err != nil {
			t.Fatalf("slot not given back: %v", err)
		}
	})
}

func TestGateBusyAfterMaxWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := NewGate(GateConfig{Name: "schedd", Concurrency: 1, MaxWait: 2 * time.Second})
		if _, err := g.Enter(context.Background()); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err := g.Enter(context.Background())
		var busy *BusyError
		if !errors.As(err, &busy) {
			t.Fatalf("err %v, want *BusyError", err)
		}
		if waited := time.Since(start); waited != 2*time.Second {
			t.Errorf("waited %v, want MaxWait 2s", waited)
		}
		if busy.Target != "schedd" || busy.RetryAfter != BusyRetryAfter {
			t.Errorf("busy %+v", busy)
		}
		if s := g.Stats(); s.Busy != 1 || s.WaitTime != 2*time.Second {
			t.Errorf("stats %+v", s)
		}
	})
}

func TestGateRate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := NewGate(GateConfig{Name: "htcondordb", Rate: Rate{PerSecond: 2, Burst: 1}, MaxWait: 10 * time.Second})
		ctx := context.Background()
		done, err := g.Enter(ctx)
		if err != nil {
			t.Fatal(err)
		}
		done()
		start := time.Now()
		if _, err := g.Enter(ctx); err != nil {
			t.Fatal(err)
		}
		if waited := time.Since(start); waited != 500*time.Millisecond {
			t.Errorf("second call waited %v, want 500ms at 2/s", waited)
		}

		// A token due after MaxWait is refused at once, not waited for.
		short := NewGate(GateConfig{Name: "schedd", Rate: Rate{PerSecond: 0.5, Burst: 1}, MaxWait: time.Second})
		if _, err := short.Enter(ctx); err != nil {
			t.Fatal(err)
		}
		start = time.Now()
		_, err = short.Enter(ctx)
		var busy *BusyError
		if !errors.As(err, &busy) || busy.RetryAfter != 2*time.Second {
			t.Fatalf("err %v, want busy with retry in 2s", err)
		}
		if time.Since(start) != 0 {
			t.Errorf("waited %v before refusing a token due past MaxWait", time.Since(start))
		}
		// The refused call gave its token back: one is due in 2s.
		start = time.Now()
		long := NewGate(GateConfig{Name: "x", Rate: Rate{PerSecond: 0.5, Burst: 1}, MaxWait: 5 * time.Second})
		_, _ = long.Enter(ctx)
		if _, err := long.Enter(ctx); err != nil || time.Since(start) != 2*time.Second {
			t.Fatalf("err %v after %v, want a call at 2s", err, time.Since(start))
		}
	})
}

func TestGateBackgroundLaneIsSeparate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := NewGate(GateConfig{Name: "schedd", Concurrency: 4, MaxWait: time.Second})
		ctx := context.Background()
		bg := Background(ctx)
		if !IsBackground(bg) || IsBackground(ctx) {
			t.Fatal("Background does not mark the context")
		}
		// Interactive calls fill their four slots.
		for i := range 4 {
			if _, err := g.Enter(ctx); err != nil {
				t.Fatalf("interactive call %d: %v", i+1, err)
			}
		}
		var busy *BusyError
		if _, err := g.Enter(ctx); !errors.As(err, &busy) {
			t.Fatalf("fifth interactive call: %v, want busy", err)
		}
		// Background work still has its own slot...
		bgDone, err := g.Enter(bg)
		if err != nil {
			t.Fatalf("background call starved by interactive ones: %v", err)
		}
		// ...and only one: a quarter of four.
		if _, err := g.Enter(bg); !errors.As(err, &busy) {
			t.Fatalf("second background call: %v, want busy", err)
		}
		bgDone()

		// Background calls cannot take interactive slots either.
		g2 := NewGate(GateConfig{Name: "schedd", Concurrency: 4, MaxWait: time.Second})
		if _, err := g2.Enter(bg); err != nil {
			t.Fatal(err)
		}
		if _, err := g2.Enter(bg); !errors.As(err, &busy) {
			t.Fatalf("background took a second slot: %v", err)
		}
		for i := range 4 {
			if _, err := g2.Enter(ctx); err != nil {
				t.Fatalf("interactive call %d crowded out by background work: %v", i+1, err)
			}
		}
	})
}

func TestNilGate(t *testing.T) {
	var g *Gate
	done, err := g.Enter(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	done()
	if g.Stats() != (GateStats{}) || g.Name() != "" {
		t.Fatal("a nil gate has stats")
	}
}

func TestSampler(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewSampler(10 * time.Second)
		if ok, n := s.Allow("client"); !ok || n != 0 {
			t.Fatal("first event held back")
		}
		for range 5 {
			if ok, _ := s.Allow("client"); ok {
				t.Fatal("event let through within the interval")
			}
		}
		if ok, _ := s.Allow("write"); !ok {
			t.Fatal("another key held back")
		}
		time.Sleep(10 * time.Second)
		if ok, n := s.Allow("client"); !ok || n != 5 {
			t.Fatalf("after the interval: %v, %d suppressed; want true, 5", ok, n)
		}
	})
}

func TestGateCleanupNeverWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := NewGate(GateConfig{Name: "schedd", Concurrency: 1, Rate: Rate{PerSecond: 0.1, Burst: 1}, MaxWait: time.Second})
		ctx := context.Background()
		if _, err := g.Enter(ctx); err != nil {
			t.Fatal(err)
		}
		var busy *BusyError
		if _, err := g.Enter(ctx); !errors.As(err, &busy) {
			t.Fatalf("second call: %v, want busy", err)
		}
		start := time.Now()
		done, err := g.Enter(Cleanup(ctx))
		if err != nil || time.Since(start) != 0 {
			t.Fatalf("cleanup call: %v after %v, want through at once", err, time.Since(start))
		}
		if s := g.Stats(); s.InFlight != 2 {
			t.Errorf("in flight %d, want the cleanup call counted", s.InFlight)
		}
		done()
		if s := g.Stats(); s.InFlight != 1 {
			t.Errorf("in flight %d after the cleanup call ended", s.InFlight)
		}
	})
}

// TestDetach: what runs on a detached context is not charged.
func TestDetach(t *testing.T) {
	now := t0
	in := NewIncoming(IncomingConfig{Client: Rate{PerSecond: 1, Burst: 1}, Now: clock(&now)})
	r, ref := in.Begin("192.0.2.1", false, Bearer)
	if ref != nil {
		t.Fatal(ref)
	}
	ctx := WithRequest(context.Background(), r)
	if ref := Admit(ctx, "alice"); ref != nil {
		t.Fatalf("first charge: %+v", ref)
	}
	for range 3 {
		if ref := Admit(Detach(ctx), "alice"); ref != nil {
			t.Fatalf("a detached call was charged: %+v", ref)
		}
	}
	if ref := Admit(ctx, "alice"); ref == nil {
		t.Error("the bucket was not empty: Detach charged nothing, Admit should")
	}
}
