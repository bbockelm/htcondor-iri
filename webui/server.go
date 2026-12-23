// Package webui is htcondor-iri's browser interface, served beside the IRI
// API by the same server: login through an OIDC provider, a user's own IRI
// jobs and filesystem tasks, read-only admin views across users, the
// documentation, and an interactive reference of the served OpenAPI
// document.
//
// The pages are a Next.js static export embedded in the binary (DistFS,
// built with `make web` and the embed_web tag). They call the JSON
// routes under /web/api, which this package answers from the session
// cookie. The IRI API itself is untouched: it reads only bearer tokens
// and never the session cookie.
package webui

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/bbockelm/htcondor-iri/auth/oidc"
	"github.com/bbockelm/htcondor-iri/identity"
	"github.com/bbockelm/htcondor-iri/internal/metrics"
	"github.com/bbockelm/htcondor-iri/internal/opname"
	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
	"github.com/bbockelm/htcondor-iri/internal/suspension"
	"github.com/bbockelm/htcondor-iri/iri"
)

// Options configures the web interface.
type Options struct {
	// PublicURL is the origin browsers reach the server at, e.g.
	// https://iri.example.org (no path).
	PublicURL string
	// Facility is the facility's name, shown in page headers.
	Facility string
	// Login is browser login. Required.
	Login Login
	// Admins are the local accounts that see every user's activity.
	Admins []string
	// SessionLifetime is how long a login lasts (default 8 hours).
	SessionLifetime time.Duration
	// SessionFile, when set, keeps the sessions across restarts: hashes of
	// the cookie values with each session's account and expiry.
	SessionFile string
	// Mirror is the htcondordb mirror the activity pages read; nil makes
	// them answer 503.
	Mirror Mirror
	// ActivityWindow is how far back history is read (default 14 days).
	ActivityWindow time.Duration
	// Resources are the configured resources, for names and status.
	Resources []Resource
	// Status supplies incidents, events and resource status to the admin
	// overview; nil leaves them out.
	Status iri.Status
	// Health runs the backend checks of the admin overview.
	Health HealthFunc
	// Docs are the rendered documentation pages.
	Docs *Docs
	// Pages is the static export; nil means DistFS(), and when that is
	// nil too, pages answer 404 with a note that none are built in.
	Pages fs.FS
	// Logger; nil means slog.Default().
	Logger *slog.Logger
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Limits are the filesystem operations' size limits.
	Limits Limits
	// Watcher streams the mirror's changes for live updates; nil: none
	// (the pages re-query instead).
	Watcher Watcher
	// Metrics counts logins and session token mints, and supplies the
	// admin dashboard's rates and probes; nil: none.
	Metrics *metrics.Metrics
	// Hours supplies the admin dashboard's hour-by-hour counts; nil: none.
	Hours Hours
	// CoresPerNode converts core-hours to node-hours on the dashboards
	// (IRI_ACCOUNT_CORES_PER_NODE); 0 counts each job as one node.
	CoresPerNode int
	// Guard checks the account of every logged-in request against the
	// account directory; nil checks nothing.
	Guard *suspension.Guard
	// Reserved are the accounts no login may name; nil: root and condor.
	Reserved identity.Reserved
	// Linking is identity linking; its zero value offers none.
	Linking Linking
	// About is what the server info page reports of the server.
	About About
}

// Limits are the filesystem operations' size limits, in bytes, that the
// pages check before they send (0: none known).
type Limits struct {
	Upload   int64 `json:"upload"`
	Download int64 `json:"download"`
	View     int64 `json:"view"`
}

// Resource is a configured resource.
type Resource struct {
	ID   string
	Name string
	Kind string // compute, filesystem, service
	// MultiNode: a compute resource that may run multi-node jobs (an
	// HTCondor-CE whose routes may pass them).
	MultiNode bool
	// Queues are the attributes.queue_name values a job on a compute
	// resource may give (AP); AnyQueue: any name is accepted.
	Queues   []string
	AnyQueue bool
	// BatchQueue is the batch queue a CE compute resource submits to.
	BatchQueue string
	// Root is a filesystem resource's root path.
	Root string
}

// Server is the web interface's handler.
type Server struct {
	o        Options
	log      *slog.Logger
	now      func() time.Time
	origin   string
	idTokens *oidc.IDTokens
	sessions *sessions
	sealer   *sealer
	tokens   *sessionTokens
	hsts     bool
	act      *activity
	pages    http.Handler
	mux      *http.ServeMux
	// api is the API handler Mount was given; the API reference's example
	// fill calls it.
	api       atomic.Pointer[http.Handler]
	tryCache  tryCache
	events    *hub // nil without a Watcher
	adminDash adminCache
	// linkSealer seals pending identity links, apart from logins.
	linkSealer *sealer
}

// New returns the web interface.
func New(o Options) (*Server, error) {
	u, err := url.Parse(o.PublicURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || strings.Trim(u.Path, "/") != "" {
		return nil, fmt.Errorf("webui: public URL %q must be an http(s) origin without a path", o.PublicURL)
	}
	if (o.Login.Provider == nil) == (o.Login.Site == nil) || o.Login.ClientID == "" || o.Login.RedirectURL == "" {
		return nil, errors.New("webui: login needs one provider, a client id and a redirect URL")
	}
	if o.Login.Provider != nil {
		if !o.Login.Provider.HasDiscovery() {
			return nil, fmt.Errorf("webui: provider %s has no discovery document (JWKS_URL without DISCOVERY_URL), so no authorization or token endpoint", o.Login.ProviderName)
		}
		if !slices.Contains(o.Login.Scopes, "openid") {
			o.Login.Scopes = append([]string{"openid"}, o.Login.Scopes...)
		}
	} else if len(o.Login.Scopes) == 0 {
		o.Login.Scopes = []string{"htcondor:identity"}
	}
	if o.SessionLifetime <= 0 {
		o.SessionLifetime = 8 * time.Hour
	}
	if o.ActivityWindow <= 0 {
		o.ActivityWindow = 14 * 24 * time.Hour
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	var ids *oidc.IDTokens
	if o.Login.Provider != nil {
		if ids, err = o.Login.Provider.IDTokens(o.Login.ClientID); err != nil {
			return nil, fmt.Errorf("webui: %w", err)
		}
	}
	if o.Linking.SessionMaxAge <= 0 {
		o.Linking.SessionMaxAge = DefaultLinkSessionMaxAge
	}
	s := &Server{
		o:          o,
		log:        o.Logger,
		now:        o.Now,
		origin:     origin(u),
		idTokens:   ids,
		sessions:   newSessions(o.SessionLifetime, o.Now, o.SessionFile, o.Logger),
		sealer:     newSealer(),
		linkSealer: newSealer(),
		hsts:       u.Scheme == "https",
	}
	if s.tokens, err = newSessionTokens(o.PublicURL, s.sessions, o.Now); err != nil {
		return nil, fmt.Errorf("webui: %w", err)
	}
	names := map[string]string{}
	for _, r := range o.Resources {
		names[r.ID] = r.Name
	}
	s.act = &activity{mirror: o.Mirror, window: o.ActivityWindow, now: o.Now, resources: names}

	pages := o.Pages
	if pages == nil {
		pages = DistFS()
	}
	if pages == nil {
		s.pages = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "This htcondor-iri was built without its web pages (make build embeds them).", http.StatusNotFound)
		})
	} else {
		s.pages = spa{fsys: pages}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /login", s.handleLogin)
	mux.HandleFunc("GET /login/callback", s.handleCallback)
	mux.HandleFunc("POST /logout", s.handleLogout)
	mux.HandleFunc("GET /web/api/info", s.handleInfo)
	mux.HandleFunc("GET /web/api/session", s.handleSession)
	mux.HandleFunc("GET /web/api/server", s.user(s.handleServer))
	mux.HandleFunc("GET /web/api/activity", s.user(s.handleActivity))
	mux.HandleFunc("GET /web/api/activity/{kind}/{id}", s.user(s.handleDetail))
	mux.HandleFunc("GET /web/api/openapi.json", s.user(s.handleTryDocument))
	mux.HandleFunc("POST /web/api/token", s.user(s.handleToken))
	mux.HandleFunc("GET /web/api/events", s.user(s.handleEvents))
	mux.HandleFunc("GET /web/api/admin/overview", s.admin(s.handleAdminOverview))
	mux.HandleFunc("GET /web/api/admin/activity", s.admin(s.handleAdminActivity))
	mux.HandleFunc("GET /web/api/dashboard", s.user(s.handleDashboard))
	mux.HandleFunc("GET /web/api/admin/dashboard", s.admin(s.handleAdminDashboard))
	s.identityRoutes(mux)
	mux.HandleFunc("GET /web/api/docs", s.handleDocIndex)
	mux.HandleFunc("GET /web/api/docs/{section}/{page}", s.handleDocPage)
	mux.HandleFunc("/web/api/", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such route"})
	})
	mux.Handle("/", s.pages)
	s.mux = mux
	s.sessions.start()
	if o.Watcher != nil {
		s.events = newHub(s.act, o.Watcher, o.Logger, o.Now)
		s.events.start()
	}
	return s, nil
}

// Close stops the server's background work: the session purge, and the
// live updates' watches and streams.
func (s *Server) Close() {
	s.sessions.close()
	if s.events != nil {
		s.events.stop()
	}
}

// ChownSessions gives the session file, its lock file and their
// directory to uid and gid; call it before giving up root.
func (s *Server) ChownSessions(uid, gid int) error { return s.sessions.chown(uid, gid) }

// Mount returns a handler that sends the IRI API's paths (/api/ and
// /openapi.json) to api and every other path to the web interface.
//
// The web interface also calls api in-process, as the logged-in user, for
// test jobs.
func (s *Server) Mount(api http.Handler) http.Handler {
	s.api.Store(&api)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/openapi.json" || r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
			api.ServeHTTP(w, r)
			return
		}
		s.ServeHTTP(w, r)
	})
}

// StaticFile reports whether r asks Mount's handler for something served
// from embedded files alone: a GET or HEAD for
//
//   - a file of the export other than a page: a path outside the API,
//     the session routes and login whose last segment has an extension
//     other than .html (scripts, styles, fonts, images, /swagger/*,
//     .txt page payloads);
//   - a Next.js prefetch or payload request for a page (the _rsc query
//     parameter, or an RSC or Next-Router-Prefetch header);
//   - the web API's public info and documentation routes.
//
// One page view makes dozens of these, so the rate limits apply only
// their global caps to them. The page itself (a path without an
// extension, or .html) counts for its client.
func StaticFile(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	p := r.URL.Path
	switch {
	case p == SessionPrefix+"info", p == SessionPrefix+"docs", strings.HasPrefix(p, SessionPrefix+"docs/"):
		return true
	case p == "/openapi.json", p == "/api", strings.HasPrefix(p, "/api/"), p == iri.MetricsPath,
		strings.HasPrefix(p, SessionPrefix), p == "/login", strings.HasPrefix(p, "/login/"), p == "/logout":
		return false
	case strings.HasPrefix(p, "/_next/static/"), strings.HasPrefix(p, "/swagger/"):
		return true
	case r.URL.Query().Has("_rsc"), r.Header.Get("RSC") == "1", r.Header.Get("Next-Router-Prefetch") == "1":
		return true
	}
	ext := path.Ext(p[strings.LastIndexByte(p, '/')+1:])
	return ext != "" && ext != ".html"
}

// ServeHTTP serves the web interface, with its security headers on every
// response.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	securityHeaders(w.Header())
	if s.hsts {
		w.Header().Set("Strict-Transport-Security", "max-age=31536000")
	}
	start := s.now()
	sw := &statusWriter{ResponseWriter: w}
	s.mux.ServeHTTP(sw, r)
	opname.Set(r.Context(), routeName(r.Pattern))
	if strings.HasPrefix(r.URL.Path, "/_next/") {
		return
	}
	s.log.DebugContext(r.Context(), "web access", "method", r.Method, "path", r.URL.Path, "status", sw.code(), "duration_ms", s.now().Sub(start).Milliseconds())
}

// routeName is the operation name of a web interface route: "web" and
// its path pattern, or "web_page" for the pages and their files.
func routeName(pattern string) string {
	_, p, ok := strings.Cut(pattern, " ")
	if !ok {
		p = pattern
	}
	switch p {
	case "", "/":
		return "web_page"
	case SessionPrefix:
		return "web_unknown"
	}
	return "web " + p
}

// ActiveSessions is the number of logins in effect.
func (s *Server) ActiveSessions() int { return s.sessions.count() }

// ActiveStreams is the number of live-update streams being served.
func (s *Server) ActiveStreams() int64 {
	if s.events == nil {
		return 0
	}
	return s.events.active.Load()
}

// ContentSecurityPolicy is sent with every web interface response.
//
//   - script-src allows 'unsafe-inline': the static export bootstraps
//     hydration with inline scripts, and a static file cannot carry a
//     per-response nonce. No 'unsafe-eval'.
//   - connect-src is 'self': pages call only this server (the session
//     routes, and the API from the reference page).
//   - img-src allows data: for the API reference's inline icons.
const ContentSecurityPolicy = "default-src 'self'; " +
	"script-src 'self' 'unsafe-inline'; " +
	"style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data:; " +
	"font-src 'self'; " +
	"connect-src 'self'; " +
	"frame-src 'none'; " +
	"object-src 'none'; " +
	"frame-ancestors 'none'; " +
	"base-uri 'self'; " +
	"form-action 'self'"

func securityHeaders(h http.Header) {
	h.Set("Content-Security-Policy", ContentSecurityPolicy)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
}

// origin is u's origin as a browser sends it in Origin: scheme and host
// in lower case, without the scheme's default port.
func origin(u *url.URL) string {
	scheme, host, port := strings.ToLower(u.Scheme), strings.ToLower(u.Hostname()), u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	return scheme + "://" + host
}

// user wraps a handler that needs a logged-in browser: 401 without one.
func (s *Server) user(next func(http.ResponseWriter, *http.Request, *session)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, ok := s.sessions.get(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not_logged_in"})
			return
		}
		if s.throttled(w, r, sess) {
			return
		}
		if !s.remap(w, r, sess, false) {
			return
		}
		if !s.standing(w, r, sess) {
			return
		}
		next(w, r, sess)
	}
}

// standing checks the session's account against the account directory:
// a suspended account's session ends (403), and an account whose standing
// cannot be confirmed is answered 503. It reports whether to go on.
func (s *Server) standing(w http.ResponseWriter, r *http.Request, sess *session) bool {
	ref := s.o.Guard.Check(r.Context(), sess.p.LocalUser)
	if ref == nil {
		return true
	}
	if ref.Status == http.StatusForbidden {
		s.sessions.end(sess)
		setCookie(w, sessionCookie, "", 0)
	} else {
		w.Header().Set("Retry-After", suspension.RetryAfter)
	}
	writeJSON(w, ref.Status, map[string]string{"error": ref.Code, "detail": ref.Detail})
	return false
}

// throttled counts the request for the session's account, not for the
// address it came from (with the rate limits in front), and answers 429
// when the account is over its limit.
func (s *Server) throttled(w http.ResponseWriter, r *http.Request, sess *session) bool {
	ref := ratelimit.Admit(r.Context(), sess.p.LocalUser)
	if ref == nil {
		return false
	}
	w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(ref.RetryAfter.Seconds())))))
	writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too_many_requests"})
	return true
}

// admin wraps a handler for administrators: 401 without a login, 403 for
// a user not in the admin list.
func (s *Server) admin(next func(http.ResponseWriter, *http.Request, *session)) http.HandlerFunc {
	return s.user(func(w http.ResponseWriter, r *http.Request, sess *session) {
		if !s.isAdmin(sess.p.LocalUser) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
			return
		}
		next(w, r, sess)
	})
}

func (s *Server) isAdmin(user string) bool { return slices.Contains(s.o.Admins, user) }

// handleInfo is public: what the pages need before anyone logs in.
func (s *Server) handleInfo(w http.ResponseWriter, _ *http.Request) {
	res := []map[string]any{}
	for _, r := range s.o.Resources {
		m := map[string]any{"id": r.ID, "name": r.Name, "kind": r.Kind, "multinode": r.MultiNode}
		switch r.Kind {
		case "compute":
			queues := r.Queues
			if queues == nil {
				queues = []string{}
			}
			m["queues"] = queues
			m["any_queue"] = r.AnyQueue
			if r.BatchQueue != "" {
				m["batch_queue"] = r.BatchQueue
			}
		case "filesystem":
			if r.Root != "" {
				m["root"] = r.Root
			}
		}
		res = append(res, m)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"facility":  s.o.Facility,
		"openapi":   iri.APIPrefix + "/openapi.json",
		"provider":  s.o.Login.ProviderName,
		"resources": res,
		"limits":    s.o.Limits,
	})
}

// handleSession reports the logged-in user, or logged_in false.
func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.sessions.get(r)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"logged_in": false})
		return
	}
	if s.throttled(w, r, sess) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"logged_in":  true,
		"user":       sess.p.LocalUser,
		"provider":   sess.p.Provider,
		"admin":      s.isAdmin(sess.p.LocalUser),
		"csrf_token": sess.csrf,
		"expires_at": sess.expires.Unix(),
		"created_at": sess.created.Unix(),
		"linking":    len(s.linkProviders()) > 0,
		"version":    s.o.About.Version,
	})
}

// handleActivity lists the logged-in user's own IRI jobs and tasks.
func (s *Server) handleActivity(w http.ResponseWriter, r *http.Request, sess *session) {
	rows, truncated, err := s.act.rows(r.Context(), sess.p.LocalUser, false)
	if err != nil {
		s.activityError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"user":        sess.p.LocalUser,
		"window_days": int(s.o.ActivityWindow / (24 * time.Hour)),
		"rows":        rows,
		"truncated":   truncated,
	})
}

// handleDetail answers one of the logged-in user's jobs or tasks; another
// user's is 404, as an unknown one is.
func (s *Server) handleDetail(w http.ResponseWriter, r *http.Request, sess *session) {
	d, err := s.act.detail(r.Context(), sess.p.LocalUser, r.PathValue("kind"), r.PathValue("id"))
	if errors.Is(err, errNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "No such job or task of yours."})
		return
	}
	if err != nil {
		s.activityError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) activityError(w http.ResponseWriter, r *http.Request, err error) {
	s.log.WarnContext(r.Context(), "web activity read failed", "error", err)
	writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Activity cannot be read right now: htcondordb is unavailable."})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(true)
	_ = enc.Encode(v)
}

// statusWriter records the status code written.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusWriter) code() int {
	if s.status == 0 {
		return http.StatusOK
	}
	return s.status
}

func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }
