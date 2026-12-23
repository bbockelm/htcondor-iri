package webui

import (
	"bytes"
	"context"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// testClock is a clock the test moves.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// logLines is a log written to by several goroutines.
type logLines struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logLines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// take returns the lines logged since the last take, each as its fields.
func (l *logLines) take(t *testing.T) []map[string]string {
	t.Helper()
	l.mu.Lock()
	text := l.buf.String()
	l.buf.Reset()
	l.mu.Unlock()
	var out []map[string]string
	for line := range strings.Lines(text) {
		out = append(out, logFields(t, strings.TrimSpace(line)))
	}
	return out
}

// logFields reads one line of slog's text format.
func logFields(t *testing.T, line string) map[string]string {
	t.Helper()
	f := map[string]string{}
	for line != "" {
		key, rest, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("a log line without key=value: %q", line)
		}
		var val string
		if strings.HasPrefix(rest, `"`) {
			q, err := strconv.QuotedPrefix(rest)
			if err != nil {
				t.Fatalf("a log value: %q: %v", rest, err)
			}
			val, _ = strconv.Unquote(q)
			rest = rest[len(q):]
		} else {
			val, rest, _ = strings.Cut(rest, " ")
		}
		f[key] = val
		line = strings.TrimLeft(rest, " ")
	}
	return f
}

// watchHub is a hub over a fakeWatcher, on a clock the test moves, whose
// waits between watches are handed to the test instead of slept.
type watchHub struct {
	h     *hub
	fw    *fakeWatcher
	clock *testClock
	logs  *logLines
	waits chan time.Duration
}

func newWatchHub(t *testing.T) *watchHub {
	t.Helper()
	w := &watchHub{
		fw:    newFakeWatcher(),
		clock: &testClock{t: time.Unix(1700001000, 0)},
		logs:  &logLines{},
		waits: make(chan time.Duration),
	}
	log := slog.New(slog.NewTextHandler(w.logs, &slog.HandlerOptions{
		Level: slog.LevelDebug,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	}))
	w.h = newHub(&activity{now: w.clock.now}, w.fw, log, w.clock.now)
	w.h.sleep = func(ctx context.Context, d time.Duration) bool {
		select {
		case w.waits <- d:
			return true
		case <-ctx.Done():
			return false
		}
	}
	w.h.start()
	t.Cleanup(w.h.stop)
	for range 2 {
		w.watched(t)
	}
	return w
}

// watched waits for a watch to start.
func (w *watchHub) watched(t *testing.T) string {
	t.Helper()
	select {
	case table := <-w.fw.ready:
		return table
	case <-time.After(5 * time.Second):
		t.Fatal("no watch started")
		return ""
	}
}

// end ends the jobs watch after it was open for openFor, and returns the
// wait before the next one and what was logged of the end. The next
// watch has started when it returns.
func (w *watchHub) end(t *testing.T, openFor time.Duration) (time.Duration, map[string]string) {
	t.Helper()
	w.clock.add(openFor)
	w.fw.end(tableJobs)
	var wait time.Duration
	select {
	case wait = <-w.waits:
	case <-time.After(5 * time.Second):
		t.Fatal("the hub did not wait to watch again")
	}
	if table := w.watched(t); table != tableJobs {
		t.Fatalf("rewatched %s", table)
	}
	lines := w.logs.take(t)
	if len(lines) != 1 {
		t.Fatalf("logged %d lines for one end: %v", len(lines), lines)
	}
	return wait, lines[0]
}

func TestWatchEndSaysWhatTheWatchDelivered(t *testing.T) {
	w := newWatchHub(t)
	w.fw.send(tableJobs, WatchEvent{Kind: watchUpsert, Key: "101.0", AdText: jobAd("alice", 101, 1, 0, "a")})
	w.fw.send(tableJobs, WatchEvent{Kind: watchUpsert, Key: "102.0", AdText: ad("ClusterId = 102", "ProcId = 0", `Owner = "bob"`)})
	w.fw.send(tableJobs, WatchEvent{Kind: watchDelete, Key: "101.0"})
	w.fw.send(tableJobs, WatchEvent{Kind: watchSynced})
	_, f := w.end(t, 5*time.Second)
	want := map[string]string{
		"level":         "WARN",
		"msg":           "web live updates: the htcondordb watch ended; starting it again",
		"table":         tableJobs,
		"open_for":      "5s",
		"events.upsert": "2",
		"events.delete": "1",
		"events.reset":  "0",
		"events.synced": "1",
		"events.resync": "0",
		"last_event":    "synced",
		"fell_behind":   "false",
		"context_ended": "false",
		"retry_in":      "1s",
		"reason":        "the stream closed with no reason given (the connection closed, or htcondordb ended it with an error)",
		"events.other":  "",
		"ended_again":   "",
	}
	for k, v := range want {
		if f[k] != v {
			t.Errorf("%s = %q, want %q (line %v)", k, f[k], v, f)
		}
	}
}

func TestWatchEndAfterResyncSaysItFellBehind(t *testing.T) {
	w := newWatchHub(t)
	w.fw.send(tableJobs, WatchEvent{Kind: watchUpsert, Key: "101.0", AdText: jobAd("alice", 101, 1, 0, "a")})
	w.fw.send(tableJobs, WatchEvent{Kind: watchResync})
	_, f := w.end(t, 2*time.Second)
	if f["level"] != "WARN" || f["fell_behind"] != "true" || f["last_event"] != "resync" ||
		f["events.resync"] != "1" || f["reason"] != "htcondordb said the watch fell behind" {
		t.Errorf("a watch that ended after a resync: %v", f)
	}
}

func TestWatchEndsBackOffAndAreReportedOncePerMinute(t *testing.T) {
	w := newWatchHub(t)
	// Watches that end as soon as they start are restarted ever more
	// slowly; one end a minute is warned of.
	for i, want := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
		wait, f := w.end(t, 0)
		if wait != want {
			t.Errorf("end %d: waited %v, want %v", i, wait, want)
		}
		if lvl := map[bool]string{true: "WARN", false: "DEBUG"}[i == 0]; f["level"] != lvl {
			t.Errorf("end %d logged at %s, want %s", i, f["level"], lvl)
		}
		if f["retry_in"] != want.String() {
			t.Errorf("end %d: retry_in = %s, want %v", i, f["retry_in"], want)
		}
	}
	// One that stayed open watchHealthy starts the wait over.
	wait, f := w.end(t, watchHealthy)
	if wait != time.Second {
		t.Errorf("after a watch open %v: waited %v", watchHealthy, wait)
	}
	if f["level"] != "DEBUG" {
		t.Errorf("an end within a minute of the last warning: %v", f)
	}
	// A minute after the last warning, the next end is warned of, with a
	// count of those that were not.
	wait, f = w.end(t, watchEndLogEvery)
	if wait != time.Second {
		t.Errorf("after a watch open a minute: waited %v", wait)
	}
	if f["level"] != "WARN" || f["ended_again"] != "3" {
		t.Errorf("the next warning: %v", f)
	}
	// One that ends early again doubles the wait from there.
	if wait, _ := w.end(t, time.Second); wait != 2*time.Second {
		t.Errorf("after a short watch: waited %v", wait)
	}
}

func TestWatchSkipsAdsThatAreNotIRIs(t *testing.T) {
	h := newHub(&activity{now: time.Now}, nil, slog.New(slog.DiscardHandler), time.Now)
	s, _ := h.subscribe("alice", false, "")
	// Attribute names compare case folded: a lowercase IriJob is one.
	h.handle(tableJobs, WatchEvent{Kind: watchUpsert, Key: "101.0", AdText: strings.ReplaceAll(jobAd("alice", 101, 1, 0, "a"), "IriJob", "irijob")})
	h.handle(tableJobs, WatchEvent{Kind: watchUpsert, Key: "102.0", AdText: ad("ClusterId = 102", "ProcId = 0", `Owner = "alice"`, "JobStatus = 1")})
	h.handle(tableJobs, WatchEvent{Kind: watchUpsert, Key: "103.0", AdText: taskAd("alice", 103, 1, 0, "ls", "/home/alice", "")})
	var got []string
	for len(s.ch) > 0 {
		e := <-s.ch
		got = append(got, e.Type+" "+e.Row.ID)
	}
	if len(got) != 2 || !strings.HasPrefix(got[0], "row 101") || !strings.HasPrefix(got[1], "row ") {
		t.Errorf("events: %v", got)
	}
	for _, c := range []struct {
		s, sub string
		want   bool
	}{
		{"a IRIJOB = true", "IriJob", true},
		{"IriJo", "IriJob", false},
		{"", "IriJob", false},
		{"xIriTask", "IriTask", true},
		{"anything", "", true},
	} {
		if got := containsFold(c.s, c.sub); got != c.want {
			t.Errorf("containsFold(%q, %q) = %v", c.s, c.sub, got)
		}
	}
}
