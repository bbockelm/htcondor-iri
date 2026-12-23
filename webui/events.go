package webui

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/bbockelm/htcondor-iri/backend/jobspec"
	"github.com/bbockelm/htcondor-iri/backend/tasks"
	"github.com/bbockelm/htcondor-iri/internal/opname"
	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
)

// Live updates: GET /web/api/events is a server-sent event stream of
// changes to the user's activity (with ?scope=all on the admin pages:
// every user's). One htcondordb watch per table feeds every stream; each
// event reaches a stream only when its ad passes the activity list's
// checks and its Owner is the stream's account, compared exactly here.

// WatchEvent is one change to a mirror table.
type WatchEvent struct {
	Kind   uint8 // watchUpsert, watchDelete, watchReset, watchSynced or watchResync
	Key    string
	AdText string
}

// Watch event kinds (htcondordb's).
const (
	watchUpsert uint8 = 0
	watchDelete uint8 = 1
	watchReset  uint8 = 2
	watchSynced uint8 = 3 // caught up: nothing to send
	watchResync uint8 = 4 // the watch restarts its replay: re-query
)

// Watcher streams the changes to a mirror table from now on; the channel
// closes when the stream ends.
type Watcher interface {
	Watch(ctx context.Context, table string) (<-chan WatchEvent, func(), error)
}

// Event stream bounds.
const (
	eventRing       = 1000
	eventsPerUser   = 4
	streamLifetime  = 30 * time.Minute
	subscriberQueue = 256
	watchRetryMin   = time.Second
	watchRetryMax   = time.Minute
	// watchHealthy is how long a watch stays open before the wait to
	// restart the next one goes back to watchRetryMin.
	watchHealthy = 30 * time.Second
	// watchEndLogEvery bounds how often an ended watch is warned of.
	watchEndLogEvery = time.Minute
)

// Stream timing; variables so tests can shorten them.
var (
	// streamWriteTimeout bounds each write to a stream.
	streamWriteTimeout = 30 * time.Second
	// heartbeatEvery is how often an idle stream is written to, and its
	// session checked.
	heartbeatEvery = 20 * time.Second
)

// event is one change, as streams send it.
type event struct {
	seq   uint64
	owner string // "" for a reset, which goes to every stream
	Type  string `json:"type"` // row, gone or reset
	Row   *Row   `json:"row,omitempty"`
	Kind  string `json:"kind,omitempty"` // gone
	ID    string `json:"id,omitempty"`   // gone
	// Deleted marks a gone task that was deleted: it has no history
	// record to follow.
	Deleted bool `json:"deleted,omitempty"`
}

type subscriber struct {
	user string
	all  bool
	ch   chan event
	n    uint64 // order of subscription
	once sync.Once
}

func (s *subscriber) close() { s.once.Do(func() { close(s.ch) }) }

// queueEntry is what the hub knows of a job or task in the queue.
type queueEntry struct{ owner, kind, id string }

// hub runs the watches and fans their events out to the streams.
type hub struct {
	act   *activity
	w     Watcher
	log   *slog.Logger
	now   func() time.Time
	epoch string

	active atomic.Int64 // streams being served

	mu    sync.Mutex
	seq   uint64
	nsub  uint64
	ring  []event
	subs  map[*subscriber]bool
	queue map[string]queueEntry // by the jobs table's key

	// sleep waits between watches; tests replace it.
	sleep func(context.Context, time.Duration) bool

	cancel context.CancelFunc
	done   sync.WaitGroup
}

func newHub(act *activity, w Watcher, log *slog.Logger, now func() time.Time) *hub {
	return &hub{
		act: act, w: w, log: log, now: now,
		epoch: strconv.FormatInt(now().UnixNano(), 36),
		subs:  map[*subscriber]bool{}, queue: map[string]queueEntry{},
		sleep: sleepCtx,
	}
}

// start runs a watch per table until stop.
func (h *hub) start() {
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	for _, table := range []string{tableJobs, tableHistory} {
		h.done.Go(func() { h.run(ctx, table) })
	}
}

func (h *hub) stop() {
	if h.cancel != nil {
		h.cancel()
		h.done.Wait()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		s.close()
		delete(h.subs, s)
	}
}

// run keeps a watch of table open, starting it again after it ends. A
// watch that ends, or starts after one ended, may have missed changes:
// every stream is told to re-query.
//
// The wait before a restart doubles up to watchRetryMax, and goes back to
// watchRetryMin only after a watch that stayed open watchHealthy: a watch
// that keeps ending soon after it starts is not restarted every second.
func (h *hub) run(ctx context.Context, table string) {
	wait := watchRetryMin
	first := true
	var report endReport
	for ctx.Err() == nil {
		st := watchStats{opened: h.now()}
		ch, stop, err := h.w.Watch(ctx, table)
		if err == nil {
			if !first {
				h.publish(event{Type: "reset"})
			}
			first = false
		read:
			for {
				select {
				case <-ctx.Done():
					stop()
					return
				case ev, ok := <-ch:
					if !ok {
						break read
					}
					st.count(ev.Kind)
					h.handle(table, ev)
				}
			}
			stop()
			openFor := h.now().Sub(st.opened)
			if openFor >= watchHealthy {
				wait = watchRetryMin
			}
			attrs := st.attrs(table, openFor, ctx.Err() != nil, wait)
			if ctx.Err() != nil {
				h.log.Debug("web live updates: the htcondordb watch ended as the server stops", attrs...)
				return
			}
			if again, ok := report.due(h.now()); ok {
				if again > 0 {
					attrs = append(attrs, "ended_again", again)
				}
				h.log.Warn("web live updates: the htcondordb watch ended; starting it again", attrs...)
			} else {
				h.log.Debug("web live updates: the htcondordb watch ended again; starting it again", attrs...)
			}
			h.publish(event{Type: "reset"})
		} else {
			h.log.Warn("web live updates: cannot watch htcondordb", "table", table, "error", err, "retry_in", wait)
		}
		if !h.sleep(ctx, wait) {
			return
		}
		wait = min(2*wait, watchRetryMax)
	}
}

// sleepCtx waits d, or until ctx ends; it reports whether d passed.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// watchKindNames names the watch event kinds, by kind.
var watchKindNames = [...]string{
	watchUpsert: "upsert",
	watchDelete: "delete",
	watchReset:  "reset",
	watchSynced: "synced",
	watchResync: "resync",
}

func watchKindName(k uint8) string {
	if int(k) < len(watchKindNames) {
		return watchKindNames[k]
	}
	return "kind " + strconv.Itoa(int(k))
}

// watchStats is what one watch delivered, for the line that says why it
// ended: htcondordb's client does not pass on the server's reason, so the
// events it sent are what is known.
type watchStats struct {
	opened time.Time
	counts [len(watchKindNames)]int
	other  int // events of a kind not known here
	n      int
	last   uint8
}

func (s *watchStats) count(k uint8) {
	if int(k) < len(s.counts) {
		s.counts[k]++
	} else {
		s.other++
	}
	s.n++
	s.last = k
}

// reason says, as far as is known, why the watch ended.
func (s *watchStats) reason(stopping bool) string {
	switch {
	case stopping:
		return "the server is stopping"
	case s.n > 0 && s.last == watchResync:
		return "htcondordb said the watch fell behind"
	default:
		return "the stream closed with no reason given (the connection closed, or htcondordb ended it with an error)"
	}
}

// attrs are the log fields of a watch that ended after openFor.
func (s *watchStats) attrs(table string, openFor time.Duration, stopping bool, retryIn time.Duration) []any {
	counts := make([]any, 0, len(s.counts)+1)
	for k, n := range s.counts {
		counts = append(counts, slog.Int(watchKindNames[k], n))
	}
	if s.other > 0 {
		counts = append(counts, slog.Int("other", s.other))
	}
	last := "none"
	if s.n > 0 {
		last = watchKindName(s.last)
	}
	return []any{
		"table", table,
		"reason", s.reason(stopping),
		"open_for", openFor.Round(time.Millisecond),
		slog.Group("events", counts...),
		"last_event", last,
		"fell_behind", s.n > 0 && s.last == watchResync,
		"context_ended", stopping,
		"retry_in", retryIn,
	}
}

// endReport limits the warnings of watches that ended to one per
// watchEndLogEvery; the next one counts the ends it did not report.
type endReport struct {
	last   time.Time
	missed int
}

// due reports whether an end at now is to be logged, and how many ended
// since the last one logged.
func (r *endReport) due(now time.Time) (int, bool) {
	if !r.last.IsZero() && now.Sub(r.last) < watchEndLogEvery {
		r.missed++
		return 0, false
	}
	n := r.missed
	r.last, r.missed = now, 0
	return n, true
}

// handle turns one watch event into stream events.
func (h *hub) handle(table string, ev WatchEvent) {
	inQueue := table == tableJobs
	switch ev.Kind {
	case watchReset, watchResync:
		if inQueue {
			h.mu.Lock()
			clear(h.queue)
			h.mu.Unlock()
		}
		h.publish(event{Type: "reset"})
	case watchDelete:
		if !inQueue {
			return
		}
		h.mu.Lock()
		q, ok := h.queue[ev.Key]
		delete(h.queue, ev.Key)
		h.mu.Unlock()
		if ok {
			h.publish(event{Type: "gone", owner: q.owner, Kind: q.kind, ID: q.id})
		}
	case watchUpsert:
		// Most of a busy AP's jobs are not IRI's, and row takes none of
		// them: an ad that does not name IriJob or IriTask is not parsed.
		if !containsFold(ev.AdText, jobspec.AttrIriJob) && !containsFold(ev.AdText, tasks.AttrTask) {
			return
		}
		ad, err := parseAd(ev.AdText)
		if err != nil {
			h.log.Debug("web live updates: an unreadable ad", "table", table, "key", ev.Key, "error", err)
			return
		}
		row, ok := h.act.row(ad, inQueue, h.now())
		if !ok || row.Owner == "" {
			return
		}
		if _, routed := ad.Lookup("RoutedFromJobId"); routed {
			return
		}
		if deleted, _ := ad.EvaluateAttrBool(tasks.AttrDeleted); deleted {
			if inQueue {
				h.mu.Lock()
				delete(h.queue, ev.Key)
				h.mu.Unlock()
			}
			h.publish(event{Type: "gone", owner: row.Owner, Kind: row.Kind, ID: row.ID, Deleted: true})
			return
		}
		if inQueue {
			h.mu.Lock()
			h.queue[ev.Key] = queueEntry{owner: row.Owner, kind: row.Kind, id: row.ID}
			h.mu.Unlock()
		}
		h.publish(event{Type: "row", owner: row.Owner, Row: &row})
	}
}

// wants reports whether s gets e.
func (s *subscriber) wants(e event) bool {
	return e.Type == "reset" || s.all || e.owner == s.user
}

// publish numbers e, keeps it, and sends it to the streams that want it.
// A stream too slow to take it is ended; its browser reconnects.
func (h *hub) publish(e event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seq++
	e.seq = h.seq
	h.ring = append(h.ring, e)
	if len(h.ring) > eventRing {
		h.ring = h.ring[len(h.ring)-eventRing:]
	}
	for s := range h.subs {
		if !s.wants(e) {
			continue
		}
		select {
		case s.ch <- e:
		default:
			s.close()
			delete(h.subs, s)
		}
	}
}

// subscribe adds a stream for user (all: every user's) and returns the
// events it missed since lastID, or a reset when they are not all kept.
// A user over eventsPerUser streams loses the oldest.
func (h *hub) subscribe(user string, all bool, lastID string) (*subscriber, []event) {
	s := &subscriber{user: user, all: all, ch: make(chan event, subscriberQueue)}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.nsub++
	s.n = h.nsub
	var mine []*subscriber
	for o := range h.subs {
		if o.user == user {
			mine = append(mine, o)
		}
	}
	for len(mine) >= eventsPerUser {
		oldest := 0
		for i, o := range mine {
			if o.n < mine[oldest].n {
				oldest = i
			}
		}
		mine[oldest].close()
		delete(h.subs, mine[oldest])
		mine = append(mine[:oldest], mine[oldest+1:]...)
	}
	h.subs[s] = true

	var missed []event
	epoch, seqText, ok := strings.Cut(lastID, "-")
	seq, err := strconv.ParseUint(seqText, 10, 64)
	switch {
	case lastID == "":
	case !ok || err != nil || epoch != h.epoch || seq > h.seq || (len(h.ring) > 0 && seq+1 < h.ring[0].seq) || (len(h.ring) == 0 && seq < h.seq):
		missed = []event{{Type: "reset", seq: h.seq}}
	default:
		for _, e := range h.ring {
			if e.seq > seq && s.wants(e) {
				missed = append(missed, e)
			}
		}
	}
	return s, missed
}

// closeUser ends every stream of user.
func (h *hub) closeUser(user string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for s := range h.subs {
		if s.user == user {
			s.close()
			delete(h.subs, s)
			n++
		}
	}
	return n
}

func (h *hub) unsubscribe(s *subscriber) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.subs[s] {
		delete(h.subs, s)
		s.close()
	}
}

// handleEvents serves the stream.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request, sess *session) {
	opname.SetStreaming(r.Context())
	if s.events == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Live updates need htcondordb."})
		return
	}
	all := r.URL.Query().Get("scope") == "all"
	if all && !s.isAdmin(sess.p.LocalUser) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
		return
	}
	rc := http.NewResponseController(w)
	// Each write must finish within streamWriteTimeout: a browser that
	// stops reading ends its stream instead of holding it open.
	send := func(text string) error {
		// The real clock: a deadline is the network's, not the session's.
		_ = rc.SetWriteDeadline(time.Now().Add(streamWriteTimeout))
		if _, err := fmt.Fprint(w, text); err != nil {
			return err
		}
		return rc.Flush()
	}
	s.events.active.Add(1)
	defer s.events.active.Add(-1)
	// The stream stays open: it does not hold a slot of the requests in
	// progress; eventsPerUser bounds it.
	ratelimit.LongLived(r.Context())
	sub, missed := s.events.subscribe(sess.p.LocalUser, all, r.Header.Get("Last-Event-ID"))
	defer s.events.unsubscribe(sub)

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	format := func(e event) string {
		data, _ := json.Marshal(e)
		return fmt.Sprintf("id: %s-%d\nevent: %s\ndata: %s\n\n", s.events.epoch, e.seq, e.Type, data)
	}
	// The browser waits 2 s before it reconnects.
	first := "retry: 2000\n: connected\n\n"
	for _, e := range missed {
		first += format(e)
	}
	if send(first) != nil {
		return
	}
	beat := time.NewTicker(heartbeatEvery)
	defer beat.Stop()
	end := time.NewTimer(streamLifetime)
	defer end.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-end.C:
			return
		case <-beat.C:
			// A session that ended, or whose login no longer maps to its
			// account, ends its stream.
			if _, live := s.sessions.bySid(sess.sid); !live {
				return
			}
			if s.remapCheck(r.Context(), sess, false) == mappingEnded {
				return
			}
			// A suspended account, or one whose standing cannot be
			// confirmed, ends its stream.
			if ref := s.o.Guard.Check(r.Context(), sess.p.LocalUser); ref != nil {
				if ref.Status == http.StatusForbidden {
					s.sessions.end(sess)
				}
				return
			}
			if send(": heartbeat\n\n") != nil {
				return
			}
		case e, ok := <-sub.ch:
			if !ok {
				return
			}
			// A session that ended stops its stream.
			if _, live := s.sessions.bySid(sess.sid); !live {
				return
			}
			if send(format(e)) != nil {
				return
			}
		}
	}
}

// containsFold reports whether s contains sub, ASCII case folded, as
// ClassAd attribute names compare.
func containsFold(s, sub string) bool {
	if sub == "" {
		return true
	}
	c := sub[0] | 0x20
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i]|0x20 == c && strings.EqualFold(s[i:i+len(sub)], sub) {
			return true
		}
	}
	return false
}

// parseAd reads a watch event's ad, which htcondordb sends in either
// ClassAd syntax.
func parseAd(text string) (*classad.ClassAd, error) {
	if t := strings.TrimSpace(text); strings.HasPrefix(t, "[") {
		return classad.Parse(t)
	}
	return classad.ParseOld(text)
}
