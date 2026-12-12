package webui

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeWatcher hands out one channel per Watch call, which the test feeds.
type fakeWatcher struct {
	mu      sync.Mutex
	streams map[string][]chan WatchEvent
	calls   map[string]int
	ready   chan string // gets the table of each Watch call
}

func newFakeWatcher() *fakeWatcher {
	return &fakeWatcher{streams: map[string][]chan WatchEvent{}, calls: map[string]int{}, ready: make(chan string, 16)}
}

func (f *fakeWatcher) Watch(ctx context.Context, table string) (<-chan WatchEvent, func(), error) {
	ch := make(chan WatchEvent, 16)
	f.mu.Lock()
	f.streams[table] = append(f.streams[table], ch)
	f.calls[table]++
	f.mu.Unlock()
	f.ready <- table
	var once sync.Once
	return ch, func() { once.Do(func() {}) }, nil
}

// send feeds the newest watch of table.
func (f *fakeWatcher) send(table string, ev WatchEvent) {
	f.mu.Lock()
	ch := f.streams[table][len(f.streams[table])-1]
	f.mu.Unlock()
	ch <- ev
}

// end closes the newest watch of table, as a watch that drops.
func (f *fakeWatcher) end(table string) {
	f.mu.Lock()
	ch := f.streams[table][len(f.streams[table])-1]
	f.mu.Unlock()
	close(ch)
}

func newEventsEnv(t *testing.T) (*env, *fakeWatcher) {
	t.Helper()
	fw := newFakeWatcher()
	e := newEnv(t, func(o *Options) { o.Watcher = fw })
	// Both tables watched.
	for range 2 {
		select {
		case <-fw.ready:
		case <-time.After(5 * time.Second):
			t.Fatal("the hub did not watch both tables")
		}
	}
	return e, fw
}

type sseEvent struct {
	id, typ string
	data    map[string]any
}

type sseStream struct {
	t      *testing.T
	resp   *http.Response
	events chan sseEvent
}

// stream opens the browser's event stream.
func (b *browser) stream(query, lastID string) *sseStream {
	b.t.Helper()
	req, _ := http.NewRequest("GET", b.e.http.URL+"/web/api/events"+query, nil)
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	for _, c := range b.cookies {
		req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	s := &sseStream{t: b.t, resp: resp, events: make(chan sseEvent, 64)}
	b.t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		return s
	}
	go func() {
		defer close(s.events)
		sc := bufio.NewScanner(resp.Body)
		var ev sseEvent
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if ev.typ != "" {
					s.events <- ev
				}
				ev = sseEvent{}
			case strings.HasPrefix(line, "id: "):
				ev.id = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "event: "):
				ev.typ = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				_ = json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev.data)
			}
		}
	}()
	return s
}

// next is the next event, or fails after a while.
func (s *sseStream) next() sseEvent {
	s.t.Helper()
	select {
	case ev, ok := <-s.events:
		if !ok {
			s.t.Fatal("the stream ended")
		}
		return ev
	case <-time.After(5 * time.Second):
		s.t.Fatal("no event")
	}
	return sseEvent{}
}

// none checks that no event comes for a moment.
func (s *sseStream) none() {
	s.t.Helper()
	select {
	case ev, ok := <-s.events:
		if ok {
			s.t.Fatalf("unexpected event %+v", ev)
		}
	case <-time.After(300 * time.Millisecond):
	}
}

// closed checks that the stream ends.
func (s *sseStream) closed() {
	s.t.Helper()
	for {
		select {
		case _, ok := <-s.events:
			if !ok {
				return
			}
		case <-time.After(5 * time.Second):
			s.t.Fatal("the stream did not end")
		}
	}
}

func ad(lines ...string) string { return strings.Join(lines, "\n") }

func TestEventsAreTheUsersOwn(t *testing.T) {
	e, fw := newEventsEnv(t)
	alice, bob, ops := e.browser(), e.browser(), e.browser()
	alice.login("alice-sub", "")
	bob.login("bob-sub", "")
	ops.login("ops-sub", "")
	as, bs := alice.stream("", ""), bob.stream("", "")
	if s := alice.stream("?scope=all", ""); s.resp.StatusCode != http.StatusForbidden {
		t.Errorf("a non-admin's scope=all: %s", s.resp.Status)
	}
	all := ops.stream("?scope=all", "")
	if e.browser().stream("", "").resp.StatusCode != http.StatusUnauthorized {
		t.Error("a stream without a login")
	}

	// Ads the activity list would never show alice: another owner, the
	// owner in other case, a routed copy, a job that is not an IRI job.
	fw.send(tableJobs, WatchEvent{Kind: watchUpsert, Key: "102.0", AdText: jobAd("bob", 102, 1, 0, "bob-job")})
	fw.send(tableJobs, WatchEvent{Kind: watchUpsert, Key: "104.0", AdText: jobAd("Alice", 104, 1, 0, "case-folded")})
	fw.send(tableJobs, WatchEvent{Kind: watchUpsert, Key: "105.0", AdText: jobAd("alice", 105, 1, 0, "routed") + "\nRoutedFromJobId = \"7.0\""})
	fw.send(tableJobs, WatchEvent{Kind: watchUpsert, Key: "106.0", AdText: ad("ClusterId = 106", "ProcId = 0", `Owner = "alice"`, "JobStatus = 1")})
	// alice's job.
	fw.send(tableJobs, WatchEvent{Kind: watchUpsert, Key: "101.0", AdText: jobAd("alice", 101, 2, 0, "alice-job")})
	ev := as.next()
	if ev.typ != "row" || ev.data["row"].(map[string]any)["id"] != "101.0" || ev.data["row"].(map[string]any)["owner"] != "alice" {
		t.Fatalf("alice got %+v", ev)
	}
	as.none()
	if ev := bs.next(); ev.typ != "row" || ev.data["row"].(map[string]any)["id"] != "102.0" {
		t.Fatalf("bob got %+v", ev)
	}
	bs.none()
	// The admin stream: every user's IRI jobs, not the routed copy or the
	// non-IRI job.
	ids := map[string]bool{}
	for range 3 {
		ids[all.next().data["row"].(map[string]any)["id"].(string)] = true
	}
	if !ids["101.0"] || !ids["102.0"] || !ids["104.0"] {
		t.Errorf("admin stream %v", ids)
	}
	all.none()

	// Leaving the queue: alice's goes to alice; an unknown key to no one.
	fw.send(tableJobs, WatchEvent{Kind: watchDelete, Key: "101.0"})
	if ev := as.next(); ev.typ != "gone" || ev.data["id"] != "101.0" || ev.data["kind"] != "job" || ev.data["deleted"] != nil {
		t.Fatalf("alice got %+v", ev)
	}
	fw.send(tableJobs, WatchEvent{Kind: watchDelete, Key: "999.0"})
	as.none()
	bs.none()
	// Its history record follows.
	fw.send(tableHistory, WatchEvent{Kind: watchUpsert, Key: "h1", AdText: jobAd("alice", 101, 4, 0, "alice-job")})
	if ev := as.next(); ev.typ != "row" || ev.data["row"].(map[string]any)["in_queue"] != false {
		t.Fatalf("alice got %+v", ev)
	}
	bs.none()
	// A deleted task is gone.
	fw.send(tableJobs, WatchEvent{Kind: watchUpsert, Key: "103.0", AdText: taskAd("alice", 103, 2, 0, "ls", "/home/alice", "") + "\nIriTaskDeleted = true"})
	// Deleted, not finished: it has no history record to wait for.
	if ev := as.next(); ev.typ != "gone" || ev.data["kind"] != "task" || ev.data["deleted"] != true {
		t.Fatalf("alice got %+v", ev)
	}
	// htcondordb sends ads in the new ClassAd syntax too.
	fw.send(tableJobs, WatchEvent{Kind: watchUpsert, Key: "107.0", AdText: `[ClusterId = 107; ProcId = 0; Owner = "alice"; IriJob = true; JobStatus = 1; QDate = 1700000107; JobBatchName = "new-syntax"]`})
	if ev := as.next(); ev.typ != "row" || ev.data["row"].(map[string]any)["name"] != "new-syntax" {
		t.Fatalf("new syntax: %+v", ev)
	}
	// A reset goes to everyone.
	fw.send(tableJobs, WatchEvent{Kind: watchReset})
	for _, s := range []*sseStream{as, bs} {
		if ev := s.next(); ev.typ != "reset" {
			t.Errorf("reset: %+v", ev)
		}
	}
}

func TestEventsReconnect(t *testing.T) {
	e, fw := newEventsEnv(t)
	alice := e.browser()
	alice.login("alice-sub", "")
	s := alice.stream("", "")
	fw.send(tableJobs, WatchEvent{Kind: watchUpsert, Key: "101.0", AdText: jobAd("alice", 101, 1, 0, "a")})
	first := s.next()
	_ = s.resp.Body.Close()
	// Missed while away: one of alice's and one of bob's.
	fw.send(tableJobs, WatchEvent{Kind: watchUpsert, Key: "102.0", AdText: jobAd("bob", 102, 1, 0, "b")})
	fw.send(tableJobs, WatchEvent{Kind: watchUpsert, Key: "101.0", AdText: jobAd("alice", 101, 2, 0, "a")})
	again := alice.stream("", first.id)
	if ev := again.next(); ev.typ != "row" || ev.data["row"].(map[string]any)["state"] != "active" {
		t.Fatalf("replayed %+v", ev)
	}
	again.none()
	// An id from before a restart, or garbage: reset.
	for _, id := range []string{"oldepoch-1", "x", strings.Split(first.id, "-")[0] + "-999999"} {
		if ev := alice.stream("", id).next(); ev.typ != "reset" {
			t.Errorf("Last-Event-ID %q: %+v", id, ev)
		}
	}
	// Too old for the kept events: reset.
	for i := range eventRing + 5 {
		fw.send(tableHistory, WatchEvent{Kind: watchUpsert, Key: "h", AdText: jobAd("bob", 200+i, 4, 0, "b")})
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		e.srv.events.mu.Lock()
		n := e.srv.events.seq
		e.srv.events.mu.Unlock()
		if n >= uint64(eventRing+8) || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if ev := alice.stream("", first.id).next(); ev.typ != "reset" {
		t.Errorf("an id older than the kept events: %+v", ev)
	}
}

func TestEventsPerUserCap(t *testing.T) {
	e, _ := newEventsEnv(t)
	alice := e.browser()
	alice.login("alice-sub", "")
	var ss []*sseStream
	for range eventsPerUser {
		ss = append(ss, alice.stream("", ""))
	}
	waitSubs(t, e, eventsPerUser)
	extra := alice.stream("", "")
	ss[0].closed()
	waitSubs(t, e, eventsPerUser)
	_ = extra
}

func waitSubs(t *testing.T, e *env, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		e.srv.events.mu.Lock()
		got := len(e.srv.events.subs)
		e.srv.events.mu.Unlock()
		if got == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d streams, want %d", got, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestEventsWatchRestarts(t *testing.T) {
	e, fw := newEventsEnv(t)
	alice := e.browser()
	alice.login("alice-sub", "")
	s := alice.stream("", "")
	waitSubs(t, e, 1)
	fw.end(tableHistory)
	if ev := s.next(); ev.typ != "reset" {
		t.Fatalf("after the watch dropped: %+v", ev)
	}
	select {
	case table := <-fw.ready:
		if table != tableHistory {
			t.Errorf("rewatched %s", table)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the watch was not started again")
	}
	// The new watch's events arrive, after a reset for what it may have
	// missed while down.
	if ev := s.next(); ev.typ != "reset" {
		t.Fatalf("after the watch came back: %+v", ev)
	}
	fw.send(tableHistory, WatchEvent{Kind: watchUpsert, Key: "h", AdText: jobAd("alice", 90, 4, 3, "x")})
	if ev := s.next(); ev.typ != "row" {
		t.Fatalf("from the new watch: %+v", ev)
	}
}

func TestEventsEndWithTheSession(t *testing.T) {
	e, fw := newEventsEnv(t)
	alice := e.browser()
	alice.login("alice-sub", "")
	s := alice.stream("", "")
	waitSubs(t, e, 1)
	e.srv.RevokeUser("alice")
	fw.send(tableJobs, WatchEvent{Kind: watchUpsert, Key: "101.0", AdText: jobAd("alice", 101, 1, 0, "a")})
	s.closed()
}

func TestEventsWithoutWatcher(t *testing.T) {
	e := newEnv(t)
	alice := e.browser()
	alice.login("alice-sub", "")
	if s := alice.stream("", ""); s.resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("no watcher: %s", s.resp.Status)
	}
}

// TestEventsClientThatStopsReading: a stream whose browser reads nothing
// ends once a write cannot finish, instead of holding a goroutine and a
// connection.
func TestEventsClientThatStopsReading(t *testing.T) {
	old := streamWriteTimeout
	streamWriteTimeout = 200 * time.Millisecond
	t.Cleanup(func() { streamWriteTimeout = old })
	e, fw := newEventsEnv(t)
	alice := e.browser()
	alice.login("alice-sub", "")
	conn, err := net.Dial("tcp", strings.TrimPrefix(e.http.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetReadBuffer(4096)
	}
	_, _ = fmt.Fprintf(conn, "GET /web/api/events HTTP/1.1\r\nHost: x\r\nCookie: %s=%s\r\n\r\n", sessionCookie, alice.cookies[sessionCookie].Value)
	waitActive(t, e, 1)
	big := strings.Repeat("x", 8000)
	go func() {
		for i := range 3000 {
			fw.send(tableJobs, WatchEvent{Kind: watchUpsert, Key: fmt.Sprint(i), AdText: jobAd("alice", 1000+i, 1, 0, big)})
		}
	}()
	waitActive(t, e, 0)
}

// TestEventsEndOnRevokeWithoutEvents: an idle stream ends at its next
// heartbeat once its session is gone.
func TestEventsEndOnRevokeWithoutEvents(t *testing.T) {
	old := heartbeatEvery
	heartbeatEvery = 100 * time.Millisecond
	t.Cleanup(func() { heartbeatEvery = old })
	e, _ := newEventsEnv(t)
	alice := e.browser()
	alice.login("alice-sub", "")
	s := alice.stream("", "")
	waitActive(t, e, 1)
	e.srv.RevokeUser("alice")
	s.closed()
	waitActive(t, e, 0)
}

func waitActive(t *testing.T, e *env, n int64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for e.srv.events.active.Load() != n {
		if time.Now().After(deadline) {
			t.Fatalf("%d streams served, want %d", e.srv.events.active.Load(), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
