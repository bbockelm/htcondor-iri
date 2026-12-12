// Package metrics is the server's Prometheus metrics: what it counts,
// the /metrics endpoint, the counters' persistence in htcondordb, and the
// numbers the web interface's dashboards show.
//
// No label carries a user name, a job id or any other value a client
// chooses freely. Resources come from the configuration (SetResources)
// and filesystem operations from the API's fixed set; any other value is
// "other". Request operations, providers and reasons are capped at a
// number of distinct values, past which new ones count as "other".
package metrics

import (
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"github.com/bbockelm/htcondor-iri/iri"
)

// Namespace prefixes every metric the server defines.
const Namespace = "iri"

// Other is the label value that stands for every value past a label's
// cap.
const Other = "other"

// Label caps: the most distinct values one label takes.
const (
	maxOperations = 200
	maxProviders  = 32
	maxReasons    = 32
)

// BuildInfo describes the running binary.
type BuildInfo struct {
	Version  string
	Backend  string
	Topology string
}

// Metrics holds the server's metrics. Its methods are safe for concurrent
// use, and a nil *Metrics counts nothing.
type Metrics struct {
	reg    *prometheus.Registry
	help   map[string]string   // counter family name -> help, for persisted series
	labels map[string][]string // counter family name -> its label names

	requests *prometheus.CounterVec
	duration *prometheus.HistogramVec
	auth     *prometheus.CounterVec
	logins   *prometheus.CounterVec
	tokens   *prometheus.CounterVec
	jobs     *prometheus.CounterVec
	finished *prometheus.CounterVec
	coreSecs *prometheus.CounterVec
	tasks    *prometheus.CounterVec
	tasksFin *prometheus.CounterVec

	backendUp    *prometheus.GaugeVec
	backendProbe *prometheus.GaugeVec
	backendAt    *prometheus.GaugeVec

	reconPasses   *prometheus.CounterVec
	reconCharged  prometheus.Counter
	reconRecords  prometheus.Counter
	reconDuration prometheus.Gauge
	reconLag      prometheus.Gauge
	reconLast     prometheus.Gauge

	persists    *prometheus.CounterVec
	persistLast prometheus.Gauge

	ops, providers, reasons *guard

	mu        sync.Mutex
	resources map[string]bool // the configured resources' ids
	persister *Persister      // where per-user counts go; nil: nowhere
	sessions  func() int
	streams   func() int64
	limits    *limitsCollector

	base   baseState
	recent *minutes
	now    func() time.Time
}

// New returns the server's metrics, registered with a registry of their
// own, with the Go runtime's and the process's.
func New(b BuildInfo) *Metrics {
	m := &Metrics{
		reg:       prometheus.NewRegistry(),
		help:      map[string]string{},
		labels:    map[string][]string{},
		ops:       newGuard(maxOperations),
		providers: newGuard(maxProviders),
		reasons:   newGuard(maxReasons),
		recent:    newMinutes(),
		now:       time.Now,
	}
	counter := func(name, help string, labels ...string) *prometheus.CounterVec {
		m.help[Namespace+"_"+name] = help
		m.labels[Namespace+"_"+name] = labels
		c := prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: Namespace, Name: name, Help: help}, labels)
		m.reg.MustRegister(c)
		return c
	}
	gauge := func(name, help string, labels ...string) *prometheus.GaugeVec {
		g := prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: Namespace, Name: name, Help: help}, labels)
		m.reg.MustRegister(g)
		return g
	}
	m.requests = counter("http_requests_total", "Requests answered, by operation and HTTP status.", "operation", "code")
	m.duration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: Namespace, Name: "http_request_duration_seconds",
		Help:    "Time to answer a request, by operation (event streams are not timed).",
		Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30},
	}, []string{"operation"})
	m.reg.MustRegister(m.duration)
	m.auth = counter("auth_total", "Bearer tokens checked, by provider, outcome (accepted, refused) and reason.", "provider", "outcome", "reason")
	m.logins = counter("web_logins_total", "Browser logins to the web interface, by outcome.", "outcome")
	m.tokens = counter("tokens_minted_total", "Tokens minted: web session tokens, and the IDTOKENs or SciTokens the server presents to HTCondor for users.", "kind", "outcome")
	m.jobs = counter("jobs_total", "Job submits, updates and cancels through the API, by compute resource, action and outcome.", "resource", "action", "outcome")
	m.finished = counter("jobs_finished_total", "API jobs that left the schedd's queue, by compute resource and outcome (completed, failed, canceled), as read from htcondordb's history.", "resource", "outcome")
	m.coreSecs = counter("jobs_core_seconds_total", "Core-seconds (wall time x cores) of the API jobs counted by iri_jobs_finished_total.", "resource")
	m.tasks = counter("tasks_total", "Filesystem task submissions, by operation and outcome.", "operation", "outcome")
	m.tasksFin = counter("tasks_finished_total", "Filesystem tasks that left the schedd's queue, by operation and outcome, as read from htcondordb's history.", "operation", "outcome")

	m.backendUp = gauge("backend_up", "Whether the last probe of the backend (schedd, htcondordb) succeeded.", "backend")
	m.backendProbe = gauge("backend_probe_seconds", "How long the last probe of the backend took.", "backend")
	m.backendAt = gauge("backend_probe_timestamp_seconds", "When the backend was last probed (Unix time).", "backend")

	m.reconPasses = counter("allocation_reconcile_passes_total", "Allocation reconciler passes, by outcome.", "outcome")
	m.reconCharged = counter("allocation_jobs_charged_total", "Jobs the allocation reconciler charged to the usage ledger.").WithLabelValues()
	m.reconRecords = counter("allocation_history_records_total", "History records the allocation reconciler read.").WithLabelValues()
	m.reconDuration = gauge("allocation_reconcile_duration_seconds", "How long the last allocation reconciler pass took.").WithLabelValues()
	m.reconLag = gauge("allocation_reconcile_lag_seconds", "How far the allocation reconciler is behind the history: 0 when its last pass read to the end.").WithLabelValues()
	m.reconLast = gauge("allocation_reconcile_last_success_timestamp_seconds", "When the last successful allocation reconciler pass ended (Unix time).").WithLabelValues()

	m.persists = counter("metrics_persist_total", "Writes of the counters to htcondordb, by outcome.", "outcome")
	m.persistLast = gauge("metrics_persist_last_success_timestamp_seconds", "When the counters were last written to htcondordb (Unix time).").WithLabelValues()

	info := gauge("build_info", "The server's version, the Go version it was built with, its backend and topology.", "version", "goversion", "backend", "topology")
	info.WithLabelValues(b.Version, runtime.Version(), b.Backend, b.Topology).Set(1)

	m.reg.MustRegister(
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{Namespace: Namespace, Name: "web_sessions", Help: "Web interface logins in effect."},
			func() float64 { return float64(m.sessionCount()) }),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{Namespace: Namespace, Name: "web_event_streams", Help: "Live-update event streams being served."},
			func() float64 { return float64(m.streamCount()) }),
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	m.limits = newLimitsCollector(m)
	m.reg.MustRegister(m.limits)
	return m
}

// SetResources names the configured resources: the only values the
// resource label takes besides "other". Call it before Load.
func (m *Metrics) SetResources(ids []string) {
	if m == nil {
		return
	}
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resources = set
}

// resource is id as a label: id when it is a configured resource, else
// "other".
func (m *Metrics) resource(id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.resources[id] {
		return id
	}
	return Other
}

// taskOps are the filesystem operations, the only values a task's
// operation label takes besides "other".
var taskOps = func() map[string]bool {
	out := map[string]bool{}
	for _, op := range iri.FilesystemOps {
		out[string(op)] = true
	}
	return out
}()

// taskOp is op as a label: op when it is a filesystem operation, else
// "other".
func taskOp(op string) string {
	if taskOps[op] {
		return op
	}
	return Other
}

// Registry is the registry the metrics are in, without the persisted
// counts added (see Gatherer).
func (m *Metrics) Registry() *prometheus.Registry { return m.reg }

// SetWebGauges sets the functions the web sessions and event streams
// gauges read; nil reads zero.
func (m *Metrics) SetWebGauges(sessions func() int, streams func() int64) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions, m.streams = sessions, streams
}

func (m *Metrics) sessionCount() int {
	m.mu.Lock()
	f := m.sessions
	m.mu.Unlock()
	if f == nil {
		return 0
	}
	return f()
}

func (m *Metrics) streamCount() int64 {
	m.mu.Lock()
	f := m.streams
	m.mu.Unlock()
	if f == nil {
		return 0
	}
	return f()
}

// Request counts one answered request: op is the operation it was
// ("" when nothing routed it), code its status, d how long it took.
// Streams count but are not timed.
func (m *Metrics) Request(op string, code int, d time.Duration, streaming bool) {
	if m == nil {
		return
	}
	if op == "" {
		op = "unrouted"
	}
	op = m.ops.value(op)
	m.requests.WithLabelValues(op, statusLabel(code)).Inc()
	if !streaming {
		m.duration.WithLabelValues(op).Observe(d.Seconds())
	}
	m.recent.add(m.now(), code)
}

// statusLabel is an HTTP status as a label: its digits, or "other"
// outside 100-599.
func statusLabel(code int) string {
	if code < 100 || code > 599 {
		return Other
	}
	return strconv.Itoa(code)
}

// Transfer counts a file of n bytes that user uploaded (upload) or
// downloaded through the API. Per-user counts are kept in the persister's
// table, never in a label.
func (m *Metrics) Transfer(user string, upload bool, n int64) {
	if m == nil {
		return
	}
	m.mu.Lock()
	p := m.persister
	m.mu.Unlock()
	if p != nil {
		p.addTransfer(user, upload, n)
	}
}

// Auth outcomes.
const (
	AuthAccepted = "accepted"
	AuthRefused  = "refused"
)

// Auth counts a bearer token checked by provider (the IRI_AUTH_PROVIDERS
// entry; "none" when no provider took it) with outcome and reason.
func (m *Metrics) Auth(provider, outcome, reason string) {
	if m == nil {
		return
	}
	if provider == "" {
		provider = "none"
	}
	if reason == "" {
		reason = "ok"
	}
	m.auth.WithLabelValues(m.providers.value(provider), outcome, m.reasons.value(reason)).Inc()
}

// Login counts a browser login: "ok" or the error code the home page
// shows.
func (m *Metrics) Login(outcome string) {
	if m == nil {
		return
	}
	m.logins.WithLabelValues(m.reasons.value(outcome)).Inc()
}

// Token kinds.
const (
	TokenWebSession = "web_session"
	TokenIDToken    = "idtoken"
	TokenSciToken   = "scitoken"
)

// TokenMinted counts a token minted of kind; err is the failure, if any.
func (m *Metrics) TokenMinted(kind string, err error) {
	if m == nil {
		return
	}
	m.tokens.WithLabelValues(kind, outcomeOf(err)).Inc()
}

func outcomeOf(err error) string {
	if err != nil {
		return "error"
	}
	return "ok"
}

// Probe records a probe of backend ("schedd" or "htcondordb"): whether it
// answered and how long it took.
func (m *Metrics) Probe(backend string, up bool, d time.Duration) {
	if m == nil {
		return
	}
	v := 0.0
	if up {
		v = 1
	}
	m.backendUp.WithLabelValues(backend).Set(v)
	m.backendProbe.WithLabelValues(backend).Set(d.Seconds())
	m.backendAt.WithLabelValues(backend).Set(float64(m.now().Unix()))
}

// ProbeResult is the last probe of a backend.
type ProbeResult struct {
	Up      bool    `json:"up"`
	Seconds float64 `json:"seconds"`
	At      int64   `json:"at"`
}

// Probes returns the last probe of each backend probed.
func (m *Metrics) Probes() map[string]ProbeResult {
	out := map[string]ProbeResult{}
	if m == nil {
		return out
	}
	for _, f := range m.gatherRaw() {
		var set func(*ProbeResult, float64)
		switch f.GetName() {
		case Namespace + "_backend_up":
			set = func(p *ProbeResult, v float64) { p.Up = v == 1 }
		case Namespace + "_backend_probe_seconds":
			set = func(p *ProbeResult, v float64) { p.Seconds = v }
		case Namespace + "_backend_probe_timestamp_seconds":
			set = func(p *ProbeResult, v float64) { p.At = int64(v) }
		default:
			continue
		}
		for _, mt := range f.GetMetric() {
			b := labelOf(mt, "backend")
			p := out[b]
			set(&p, mt.GetGauge().GetValue())
			out[b] = p
		}
	}
	return out
}

// ReconcilePass records an allocation reconciler pass: its duration, the
// records it read and the jobs it charged, and how far behind it is.
func (m *Metrics) ReconcilePass(d time.Duration, read, charged int, lag time.Duration, err error) {
	if m == nil {
		return
	}
	m.reconDuration.Set(d.Seconds())
	if err != nil {
		m.reconPasses.WithLabelValues("error").Inc()
		return
	}
	m.reconPasses.WithLabelValues("ok").Inc()
	m.reconRecords.Add(float64(read))
	m.reconCharged.Add(float64(charged))
	m.reconLag.Set(max(0, lag.Seconds()))
	m.reconLast.Set(float64(m.now().Unix()))
}

// guard caps the distinct values of one label.
type guard struct {
	max  int
	mu   sync.Mutex
	seen map[string]bool
}

func newGuard(n int) *guard { return &guard{max: n, seen: map[string]bool{}} }

// value is v while v is one of the first max values seen, else Other.
func (g *guard) value(v string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.seen[v] {
		return v
	}
	if len(g.seen) >= g.max {
		return Other
	}
	g.seen[v] = true
	return v
}
