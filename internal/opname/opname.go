// Package opname carries the name of the operation a request turned out
// to be, from the handler that routes it back out to the code that counts
// it. The handlers set it; the server's outermost handler reads it.
package opname

import (
	"context"
	"sync"
)

// Slot holds one request's operation name.
type Slot struct {
	mu        sync.Mutex
	name      string
	streaming bool
}

type key struct{}

// With returns ctx carrying a new, empty Slot, and the Slot.
func With(ctx context.Context) (context.Context, *Slot) {
	s := &Slot{}
	return context.WithValue(ctx, key{}, s), s
}

// Set names the request ctx belongs to. A later Set replaces an earlier
// one: the innermost handler knows best. Without a Slot it does nothing.
func Set(ctx context.Context, name string) {
	if s, ok := ctx.Value(key{}).(*Slot); ok {
		s.mu.Lock()
		s.name = name
		s.mu.Unlock()
	}
}

// SetStreaming marks the request as a long-lived stream, whose duration
// says nothing about the server's latency.
func SetStreaming(ctx context.Context) {
	if s, ok := ctx.Value(key{}).(*Slot); ok {
		s.mu.Lock()
		s.streaming = true
		s.mu.Unlock()
	}
}

// Name is the name set, "" when none was.
func (s *Slot) Name() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.name
}

// Streaming reports whether SetStreaming was called.
func (s *Slot) Streaming() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.streaming
}
