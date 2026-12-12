package iri

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/bbockelm/htcondor-iri/internal/opname"
	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
)

// ThrottleOptions configures Throttle.
type ThrottleOptions struct {
	// PublicURL and TrustedProxies are as in Deps. A request whose TCP
	// peer is a trusted proxy is limited as the client X-Forwarded-For
	// names.
	PublicURL      string
	TrustedProxies []netip.Prefix
	// LoginPaths are the URL paths limited as login requests: browser
	// login and the issuer's endpoints.
	LoginPaths []string
	// Unmetered reports the requests that only the in-flight cap and the
	// global rate apply to: the web interface's static files, of which
	// one page load fetches dozens. nil: none.
	Unmetered func(*http.Request) bool
	// SessionCookie and SessionPrefix name the web interface's session
	// cookie and the paths that look it up. A request under the prefix
	// with the cookie is charged to the account its session names (the
	// web interface calls ratelimit.Admit). Empty: none.
	SessionCookie, SessionPrefix string
	// Logger; nil means slog.Default().
	Logger *slog.Logger
}

// Throttle returns next behind the request limits in: everything the
// server serves (the API, and whatever is mounted beside it) passes
// through it. A refused request is answered 429, or 503 when too many
// requests are in progress, with Retry-After and a problem body. The API
// handler, behind it, charges each request to the account its token
// authenticates (Admit). A nil in returns next.
func Throttle(next http.Handler, in *ratelimit.Incoming, o ThrottleOptions) http.Handler {
	if in == nil {
		return next
	}
	t := &throttle{
		next:  next,
		in:    in,
		h:     &handler{deps: Deps{PublicURL: o.PublicURL, TrustedProxies: o.TrustedProxies}, log: o.Logger, sample: newRefusalSampler()},
		login: map[string]bool{},
		o:     o,
	}
	if t.h.log == nil {
		t.h.log = slog.Default()
	}
	for _, p := range o.LoginPaths {
		t.login[p] = true
	}
	return t
}

type throttle struct {
	next  http.Handler
	in    *ratelimit.Incoming
	h     *handler // origin, problems and the refusal log
	login map[string]bool
	o     ThrottleOptions
}

func (t *throttle) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req *ratelimit.Request
	var ref *ratelimit.Refusal
	if t.o.Unmetered != nil && t.o.Unmetered(r) {
		req, ref = t.in.BeginUnmetered()
	} else {
		req, ref = t.in.Begin(clientAddr(r, t.h.deps.TrustedProxies), t.login[r.URL.Path], t.credential(r))
	}
	if ref != nil {
		opname.Set(r.Context(), "throttled")
		t.h.refuse(w, r, ref)
		return
	}
	sw := &statusWriter{ResponseWriter: w}
	defer func() { req.End(sw.code()) }()
	t.next.ServeHTTP(sw, r.WithContext(ratelimit.WithRequest(r.Context(), req)))
}

// credential is what r carries that the handler behind will attribute to
// an account: a bearer token on the API's paths, or the session cookie on
// the web interface's session paths. Elsewhere neither is looked at, so
// the request is charged to its address.
func (t *throttle) credential(r *http.Request) ratelimit.Credential {
	p := r.URL.Path
	if r.Header.Get("Authorization") != "" && (p == "/openapi.json" || p == "/api" || strings.HasPrefix(p, "/api/") || p == MetricsPath) {
		return ratelimit.Bearer
	}
	if t.o.SessionCookie != "" && t.o.SessionPrefix != "" && strings.HasPrefix(p, t.o.SessionPrefix) {
		if c, err := r.Cookie(t.o.SessionCookie); err == nil && c.Value != "" {
			return ratelimit.Session
		}
	}
	return ratelimit.NoCredential
}

// MetricsPath is the server's Prometheus metrics, read with a bearer
// token on the API's listener.
const MetricsPath = "/metrics"

func newRefusalSampler() *ratelimit.Sampler { return ratelimit.NewSampler(10 * time.Second) }

// refusalDetails are the problem details of refused requests, by reason.
var refusalDetails = map[ratelimit.Reason]string{
	ratelimit.ReasonInFlight:    "The server has too many requests in progress.",
	ratelimit.ReasonGlobal:      "The server is answering as many requests as it allows.",
	ratelimit.ReasonClient:      "Too many requests from this client.",
	ratelimit.ReasonWrite:       "Too many job submissions, job changes or filesystem operations from this account.",
	ratelimit.ReasonLogin:       "Too many login or token requests from this address.",
	ratelimit.ReasonAuthFailure: "Too many requests with refused credentials from this address.",
}

// refuse answers a request a limit refused, and logs the refusal (at most
// one line per reason every ten seconds).
func (h *handler) refuse(w http.ResponseWriter, r *http.Request, ref *ratelimit.Refusal) {
	status := http.StatusTooManyRequests
	if ref.Reason == ratelimit.ReasonInFlight {
		status = http.StatusServiceUnavailable
	}
	secs := retryAfterSeconds(ref.RetryAfter)
	e := NewError(status, "%s Retry after %d seconds.", refusalDetails[ref.Reason], secs)
	e.Header = http.Header{"Retry-After": []string{strconv.Itoa(secs)}}
	if h.sample != nil {
		if ok, suppressed := h.sample.Allow(string(ref.Reason)); ok {
			h.log.WarnContext(r.Context(), "request refused by a rate limit", "limit", string(ref.Reason), "client", ref.Key,
				"method", r.Method, "path", r.URL.Path, "retry_after", secs, "suppressed", suppressed)
		}
	}
	h.writeProblem(w, r, e)
}

// retryAfterSeconds is d in whole seconds, rounded up, at least one.
func retryAfterSeconds(d time.Duration) int {
	return max(1, int(math.Ceil(d.Seconds())))
}

// busyProblem is e, a server-side failure caused by an outgoing call that
// found no room (a *ratelimit.BusyError), as a 503 with Retry-After; nil
// when e is not one.
func busyProblem(e *Error) *Error {
	var busy *ratelimit.BusyError
	if e.Status < 500 || e.Status == http.StatusNotImplemented || !errors.As(e.Err, &busy) {
		return nil
	}
	secs := retryAfterSeconds(busy.RetryAfter)
	c := *e
	c.Header = e.Header.Clone()
	if c.Header == nil {
		c.Header = http.Header{}
	}
	c.Header.Set("Retry-After", strconv.Itoa(secs))
	if c.Status != http.StatusServiceUnavailable {
		c.Status, c.Title = http.StatusServiceUnavailable, ""
		c.Detail = fmt.Sprintf("The %s is busy.", busy.Target)
	}
	c.Detail = strings.TrimSpace(c.Detail + fmt.Sprintf(" Retry after %d seconds.", secs))
	return &c
}

// costly reports whether o changes something or starts work on the
// schedd: job submits, updates and cancels, every filesystem operation
// (each runs as a task job), and task deletes. These take the write
// limit besides the client limit.
func costly(o operation) bool {
	switch o.Group {
	case GroupCompute:
		return o.ID == "launchJob" || o.ID == "updateJob" || o.ID == "cancelJob"
	case GroupFilesystem:
		return o.ID != "getFilesystemResources"
	case GroupTask:
		return o.ID == "deleteTask"
	}
	return false
}

// operationWrites classifies every operation of the specification as a
// change (true) or a read (false), by operationId. The service mode's
// read-only gate (Deps.WriteGate) applies to the changes. Filesystem
// reads run as tasks too, but change nothing. TestOperationsClassified
// checks that every operation of the pinned specification is here.
var operationWrites = map[string]bool{
	// facility, status
	"getFacility": false, "getSites": false, "getSite": false,
	"getResources": false, "getResource": false,
	"getIncidents": false, "getIncident": false, "getEventsByIncident": false, "getEventByIncident": false,
	// account
	"whoami": false, "getCapabilities": false, "getCapability": false, "getProjects": false, "getProject": false,
	"getProjectAllocationsByProject": false, "getProjectAllocationByProject": false,
	"getUserAllocationsByProjectAllocation": false, "getUserAllocationByProjectAllocation": false,
	// compute
	"getComputeResources": false, "getJob": false, "getJobs": false,
	"launchJob": true, "updateJob": true, "cancelJob": true,
	// filesystem
	"getFilesystemResources": false,
	string(OpFile):           false, string(OpStat): false, string(OpLs): false, string(OpHead): false, string(OpView): false,
	string(OpTail): false, string(OpChecksum): false, string(OpDownload): false,
	string(OpChmod): true, string(OpChown): true, string(OpMkdir): true, string(OpSymlink): true, string(OpRm): true,
	string(OpCompress): true, string(OpExtract): true, string(OpMv): true, string(OpCp): true, string(OpUpload): true,
	// storage
	"getStorageLocations": false, "getStorageAccessEndpoints": false,
	// task
	"getTask": false, "getTasks": false, "deleteTask": true,
}

// Mutating reports whether the operation of the specification with this
// operationId changes state (operationWrites). An operation missing from
// the table counts as a change.
func Mutating(id string) bool {
	w, ok := operationWrites[id]
	return w || !ok
}

// gated reports whether the write gate applies to o: an operation of the
// specification that changes state, or one the table does not classify
// whose method is not GET or HEAD. Extensions are never gated.
func gated(o operation) bool {
	if o.ext != nil {
		return false
	}
	if w, ok := operationWrites[o.ID]; ok {
		return w
	}
	return o.Method != http.MethodGet && o.Method != http.MethodHead
}

// clientAddr is the address requests are limited by: the request's TCP
// peer or, when the peer is a trusted proxy, the address X-Forwarded-For
// gives for the client, read from the nearest hop back past every
// trusted proxy. An IPv6 client is its /64 network.
func clientAddr(r *http.Request, proxies []netip.Prefix) string {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	a := ap.Addr().Unmap().WithZone("")
	if trusted(proxies, a) {
		a = forwardedFor(r.Header, proxies, a)
	}
	if a.Is6() {
		p, _ := a.Prefix(64)
		return p.String()
	}
	return a.String()
}

// forwardedFor walks X-Forwarded-For from its last hop (the one the
// nearest proxy added) back to the first address that is not a trusted
// proxy. A hop that is not an address ends the walk at the hop after it.
func forwardedFor(h http.Header, proxies []netip.Prefix, peer netip.Addr) netip.Addr {
	var hops []string
	for _, v := range h.Values("X-Forwarded-For") {
		hops = append(hops, strings.Split(v, ",")...)
	}
	client := peer
	for i := len(hops) - 1; i >= 0; i-- {
		a, ok := parseHop(hops[i])
		if !ok {
			break
		}
		client = a
		if !trusted(proxies, a) {
			break
		}
	}
	return client
}

func parseHop(s string) (netip.Addr, bool) {
	s = strings.TrimSpace(s)
	a, err := netip.ParseAddr(s)
	if err != nil {
		ap, perr := netip.ParseAddrPort(s)
		if perr != nil {
			return netip.Addr{}, false
		}
		a = ap.Addr()
	}
	return a.Unmap().WithZone(""), true
}

// trusted reports whether a is in proxies.
func trusted(proxies []netip.Prefix, a netip.Addr) bool {
	for _, p := range proxies {
		if p.Contains(a) {
			return true
		}
	}
	return false
}
