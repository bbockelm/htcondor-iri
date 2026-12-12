package main

import (
	"context"
	"io"
	"log/slog"
	"sync"
)

// earlyLog is the log of a starting server, before the daemon's own log
// exists (that is opened once the server has given up root, so the files
// belong to the account it runs as). It writes each record to w at once
// and keeps it, so replay can put the startup in the daemon log too.
type earlyLog struct {
	text slog.Handler
	st   *earlyState
	// attrs are this handler's With attributes, added to each kept record.
	attrs []slog.Attr
}

type earlyState struct {
	mu   sync.Mutex
	recs []slog.Record
}

// maxEarlyRecords bounds the records kept for replay.
const maxEarlyRecords = 512

func newEarlyLog(w io.Writer, level slog.Level) (*slog.Logger, *earlyLog) {
	h := &earlyLog{text: slog.NewTextHandler(w, &slog.HandlerOptions{Level: level}), st: &earlyState{}}
	return slog.New(h), h
}

func (h *earlyLog) Enabled(ctx context.Context, l slog.Level) bool { return h.text.Enabled(ctx, l) }

func (h *earlyLog) Handle(ctx context.Context, r slog.Record) error {
	kept := r.Clone()
	kept.AddAttrs(h.attrs...)
	h.st.mu.Lock()
	if len(h.st.recs) < maxEarlyRecords {
		h.st.recs = append(h.st.recs, kept)
	}
	h.st.mu.Unlock()
	return h.text.Handle(ctx, r)
}

func (h *earlyLog) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &earlyLog{text: h.text.WithAttrs(attrs), st: h.st, attrs: append(append([]slog.Attr{}, h.attrs...), attrs...)}
}

// WithGroup is not used by the startup code; the group is applied to the
// text output only.
func (h *earlyLog) WithGroup(name string) slog.Handler {
	return &earlyLog{text: h.text.WithGroup(name), st: h.st, attrs: h.attrs}
}

// replay sends the kept records to dst, once.
func (h *earlyLog) replay(dst slog.Handler) {
	h.st.mu.Lock()
	recs := h.st.recs
	h.st.recs = nil
	h.st.mu.Unlock()
	for _, r := range recs {
		if dst.Enabled(context.Background(), r.Level) {
			_ = dst.Handle(context.Background(), r)
		}
	}
}
