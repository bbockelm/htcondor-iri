// Package iri serves the IRI Facility API v2 over the backend interfaces
// in backends.go. It holds no HTCondor logic of its own: a deployment
// passes its backends in Deps, and any it leaves nil answers 501.
package iri

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/internal/opname"
	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
	"github.com/bbockelm/htcondor-iri/principal"
)

// APIPrefix is the path prefix of every IRI v2 operation.
const APIPrefix = "/api/v2"

// Deps is everything the handler depends on.
type Deps struct {
	// Catalog describes the facility, sites and resources (groups
	// "facility" and "status", and the resource listings of "compute" and
	// "filesystem").
	Catalog Catalog

	// PublicURL is the URL clients reach the server at, without /api/v2
	// (e.g. "https://iri.example.edu" or a gateway URL with a path).
	// Empty: derive it from each request (see origin).
	PublicURL string

	// TrustedProxies are the TCP peers whose X-Forwarded-Host, -Proto and
	// -Prefix headers are believed when PublicURL is empty. From any
	// other peer those headers are ignored.
	TrustedProxies []netip.Prefix

	// Authenticators verify bearer tokens; the first to accept a token
	// wins. With none, every operation that needs a token answers 401.
	Authenticators []principal.Authenticator

	// MaxRequestBytes bounds a JSON request body; 0 means
	// DefaultMaxRequestBytes. MaxUploadBytes is the largest file an
	// upload accepts (the task backend's own limit); the multipart body
	// may exceed it by UploadOverhead. 0 means DefaultMaxUploadBytes. A
	// body over its bound is refused with a 422 after reading at most the
	// bound.
	MaxRequestBytes int64
	MaxUploadBytes  int64

	Compute Compute
	Tasks   Tasks
	Account Account
	Status  Status
	Storage Storage

	// Logger receives the access log (one line per request) and errors.
	// nil means slog.Default().
	Logger *slog.Logger

	// Extensions are operations outside the specification, served under
	// ExtensionPrefix and listed in the OpenAPI document under
	// ExtensionTag.
	Extensions []Extension

	// Admins reports whether a caller may use the Admin extensions; nil
	// accepts nobody.
	Admins func(p principal.Principal) bool

	// WriteGate, when set, is asked before every operation of the
	// specification that changes state (see Mutating); an *Error it
	// returns is the answer instead. The service mode's read-only gate.
	WriteGate func(ctx context.Context) *Error

	// AuthRefused, when set, is called for every request a secured
	// operation answers 401: err wraps ErrNoBearerToken when the request
	// carried no usable Authorization header, otherwise the
	// authenticators' errors. The request context carries RequestID and
	// ClientAddr.
	AuthRefused func(ctx context.Context, err error)

	// AuthAccepted, when set, is called for every bearer token a secured
	// operation accepts, with the caller it maps to.
	AuthAccepted func(ctx context.Context, p principal.Principal)

	// AccountCheck, when set, is asked about every caller a secured
	// operation authenticated, before anything else: an *Error it returns
	// (403 for a suspended account, 503 when its standing cannot be
	// confirmed) is the answer.
	AccountCheck func(ctx context.Context, p principal.Principal) *Error
}

type handler struct {
	deps       Deps
	log        *slog.Logger
	ops        []operation
	enabled    map[string]bool // by operationId
	classifier *classifier
	validator  *validator
	openapi    openAPIDoc
	api        http.Handler
	extMux     *http.ServeMux // the extensions
	maxRequest int64
	maxUpload  int64
	sample     *ratelimit.Sampler // the refusal log's
	testJobs   *ratelimit.Keyed   // test jobs, per account
}

// New returns the IRI v2 handler. It serves every operation under
// /api/v2 and the deployment's OpenAPI document at /openapi.json and
// /api/v2/openapi.json.
//
// It panics if the embedded specification cannot be read, which is a
// build defect, not a runtime condition.
func New(d Deps) http.Handler {
	h, err := newHandler(d)
	if err != nil {
		panic(fmt.Sprintf("iri: %v", err))
	}
	return h
}

func newHandler(d Deps) (*handler, error) {
	h := &handler{deps: d, log: d.Logger, maxRequest: d.MaxRequestBytes, maxUpload: d.MaxUploadBytes, sample: newRefusalSampler(),
		testJobs: ratelimit.NewKeyed(testJobRate, 10000)}
	if h.log == nil {
		h.log = slog.Default()
	}
	if h.maxRequest <= 0 {
		h.maxRequest = DefaultMaxRequestBytes
	}
	if h.maxUpload <= 0 {
		h.maxUpload = DefaultMaxUploadBytes
	}
	ops, err := specOperations()
	if err != nil {
		return nil, err
	}
	h.ops = ops
	h.enabled = map[string]bool{}
	for _, o := range ops {
		h.enabled[o.ID] = h.implemented(o)
	}
	if err := validateExtensions(d.Extensions); err != nil {
		return nil, err
	}
	h.deps.Extensions = slices.Clone(d.Extensions)
	exts := extensionOperations(h.deps.Extensions)
	h.extMux = http.NewServeMux()
	for _, o := range exts {
		h.enabled[o.ID] = true
		h.extMux.Handle(o.pattern(), h.extensionHandler(o.ext))
	}
	h.classifier = newClassifier(append(slices.Clone(ops), exts...))
	if h.validator, err = newValidator(); err != nil {
		return nil, err
	}

	mux := http.NewServeMux()
	strict := api.NewStrictHandlerWithOptions(&server{h: h}, nil, api.StrictHTTPServerOptions{
		RequestErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			if nf := h.unknownResource(r); nf != nil {
				h.writeProblem(w, r, nf)
				return
			}
			h.writeProblem(w, r, BadRequest("%s", err.Error()))
		},
		ResponseErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			h.writeProblem(w, r, asError(err))
		},
	})
	h.api = api.HandlerWithOptions(strict, api.StdHTTPServerOptions{
		BaseRouter: mux,
		ErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			h.writeProblem(w, r, BadRequest("%s", err.Error()))
		},
	})
	return h, nil
}

// unknownResource is the 404 for a request whose resource_id names no
// resource of the kind its operation acts on, nil otherwise. A body that
// cannot be decoded (one with an integer too large for the server, say)
// fails before the operation runs; answering 404 first keeps the status
// the same as for a body that decodes.
func (h *handler) unknownResource(r *http.Request) *Error {
	id := r.PathValue("resource_id")
	if id == "" {
		return nil
	}
	o, _, _ := h.classifier.classify(r)
	var kind ResourceKind
	switch o.Group {
	case GroupCompute:
		kind = KindCompute
	case GroupFilesystem, GroupStorage:
		kind = KindFilesystem
	default:
		return nil
	}
	if res, ok := h.deps.Catalog.resource(id); ok && res.Kind == kind {
		return nil
	}
	return NotFound("No %s resource %q.", kind, id)
}

// implemented reports whether this deployment serves o.
func (h *handler) implemented(o operation) bool {
	d := h.deps
	switch o.Group {
	case GroupFacility, GroupStatus:
		// Resources come from the Catalog; incidents and events need Status.
		switch o.ID {
		case "getIncidents", "getIncident", "getEventsByIncident", "getEventByIncident":
			return d.Status != nil
		}
		return true
	case GroupAccount:
		if o.ID == "whoami" {
			return true
		}
		return d.Account != nil
	case GroupCompute:
		return d.Compute != nil
	case GroupFilesystem:
		if d.Tasks == nil {
			return false
		}
		if o.ID == "getFilesystemResources" {
			return true
		}
		return d.Tasks.Supports(FilesystemOp(o.ID))
	case GroupTask:
		return d.Tasks != nil
	case GroupStorage:
		return d.Storage != nil
	}
	return false
}

// ServeHTTP runs, in order: the access log, the OpenAPI document, routing
// (404/405), the 501 gate for unimplemented operations, bearer
// authentication (401) for secured operations, the client's rate limit
// (429, when Throttle is in front), the request body's size limit (422),
// request validation against the schema (400), the write rate limit for
// costly operations (429), and finally the operation.
func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	slot := &principalSlot{}
	rw := &statusWriter{ResponseWriter: w}
	id := newRequestID()
	w.Header().Set(RequestIDHeader, id)
	ctx := context.WithValue(r.Context(), principalSlotKey{}, slot)
	ctx = context.WithValue(ctx, originKey{}, h.origin(r))
	ctx = context.WithValue(ctx, requestKey{}, requestInfo{id: id, client: r.RemoteAddr})
	r = r.WithContext(ctx)
	if h.deps.PublicURL == "" && h.fromTrustedProxy(r) {
		// The URLs in the answer depend on these headers.
		for _, k := range forwardedHeaders {
			w.Header().Add("Vary", k)
		}
	}
	defer func() {
		who := "-"
		if slot.p != nil {
			who = slot.p.LocalUser
		}
		attrs := []any{
			"method", r.Method,
			"path", r.URL.Path,
			"status", rw.code(),
			"principal", who,
			"duration_ms", float64(time.Since(start).Microseconds()) / 1000,
			"request_id", id,
		}
		if slot.p != nil {
			attrs = append(attrs, "provider", slot.p.Provider)
			if slot.p.TestKey != "" {
				attrs = append(attrs, "test_key", slot.p.TestKey)
			}
			if slot.p.Session != "" {
				attrs = append(attrs, "via", "web-session", "session", slot.p.Session)
			}
		}
		h.log.InfoContext(r.Context(), "access", attrs...)
	}()
	h.serve(rw, r, slot)
}

func (h *handler) serve(w http.ResponseWriter, r *http.Request, slot *principalSlot) {
	if r.URL.Path == "/openapi.json" || r.URL.Path == APIPrefix+"/openapi.json" {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			h.writeProblem(w, r, NewError(http.StatusMethodNotAllowed, "%s is not allowed here.", r.Method))
			return
		}
		opname.Set(r.Context(), "openapi")
		h.serveOpenAPI(w, r)
		return
	}

	op, status, allow := h.classifier.classify(r)
	if status == 0 {
		opname.Set(r.Context(), op.ID)
	}
	switch status {
	case 0:
	case http.StatusMethodNotAllowed:
		if allow != "" {
			w.Header().Set("Allow", allow)
		}
		h.writeProblem(w, r, NewError(status, "HTTP method %s is not allowed for this resource.", r.Method))
		return
	default:
		h.writeProblem(w, r, NewError(http.StatusNotFound, "No such resource."))
		return
	}

	if !h.enabled[op.ID] {
		h.writeProblem(w, r, NotImplemented("", fmt.Sprintf("Operation %s is not implemented by this deployment.", op.ID)))
		return
	}

	r, tooLarge := h.limitBody(w, r, op)
	if op.Secured {
		p, err := h.authenticate(r)
		if err != nil {
			h.writeProblem(w, r, err)
			return
		}
		slot.p = &p
		r = r.WithContext(principal.With(r.Context(), p))
		if h.deps.AccountCheck != nil {
			if e := h.deps.AccountCheck(r.Context(), p); e != nil {
				h.writeProblem(w, r, e)
				return
			}
		}
		if ref := ratelimit.Admit(r.Context(), p.LocalUser); ref != nil {
			h.refuse(w, r, ref)
			return
		}
	} else if ref := ratelimit.AdmitAddress(r.Context()); ref != nil {
		h.refuse(w, r, ref)
		return
	}
	if op.ext != nil && op.ext.Admin && !h.isAdmin(slot.p) {
		if op.ext.Refused != nil {
			op.ext.Refused(r.Context(), *slot.p)
		}
		h.writeProblem(w, r, NewError(http.StatusForbidden, "This operation is for the server's administrators."))
		return
	}
	if tooLarge != nil {
		h.writeProblem(w, r, tooLarge)
		return
	}
	if gated(op) && h.deps.WriteGate != nil {
		if e := h.deps.WriteGate(r.Context()); e != nil {
			h.writeProblem(w, r, e)
			return
		}
	}
	if op.ext != nil {
		if op.ext.Write {
			if ref := ratelimit.AdmitWrite(r.Context()); ref != nil {
				h.refuse(w, r, ref)
				return
			}
		}
		h.extMux.ServeHTTP(w, r)
		return
	}

	if err := h.validator.validate(r, op); err != nil {
		h.writeProblem(w, r, err)
		return
	}
	if costly(op) {
		if ref := ratelimit.AdmitWrite(r.Context()); ref != nil {
			h.refuse(w, r, ref)
			return
		}
	}
	if op.ID == "launchJob" && r.Header.Get(TestJobHeader) == "1" && slot.p != nil && slot.p.Session != "" {
		// A test job takes its token first; a refused one gives it back.
		if ok, wait := h.testJobs.Take(slot.p.LocalUser, time.Now()); !ok {
			e := NewError(http.StatusTooManyRequests, "You have submitted %d test jobs recently; you can submit another in %d seconds.",
				testJobRate.Burst, int(math.Ceil(wait.Seconds())))
			e.Header = http.Header{"Retry-After": {strconv.Itoa(max(1, int(math.Ceil(wait.Seconds()))))}}
			h.writeProblem(w, r, e)
			return
		}
		sw := &statusWriter{ResponseWriter: w}
		h.api.ServeHTTP(sw, r.WithContext(WithTestJob(r.Context())))
		if c := sw.code(); c < 200 || c >= 300 {
			h.testJobs.Return(slot.p.LocalUser)
		}
		return
	}
	h.api.ServeHTTP(w, r)
}

// authenticate verifies the request's bearer token.
func (h *handler) authenticate(r *http.Request) (principal.Principal, *Error) {
	authz := r.Header.Get("Authorization")
	scheme, token, ok := strings.Cut(authz, " ")
	token = strings.TrimSpace(token)
	if authz == "" || !ok || !strings.EqualFold(scheme, "Bearer") || token == "" {
		h.authRefused(r.Context(), ErrNoBearerToken)
		e := NewError(http.StatusUnauthorized, "Bearer token is missing or invalid.")
		e.Header = http.Header{"WWW-Authenticate": []string{`Bearer`}}
		return principal.Principal{}, e
	}
	if p, ok := inProcessPrincipal(r.Context(), token); ok {
		h.authAccepted(r.Context(), p)
		return p, nil
	}
	var errs []error
	for _, a := range h.deps.Authenticators {
		p, err := a.Authenticate(r.Context(), token)
		if err == nil {
			if p.LocalUser == "" {
				errs = append(errs, errors.New("authenticator returned no local user"))
				continue
			}
			h.authAccepted(r.Context(), p)
			return p, nil
		}
		errs = append(errs, err)
	}
	refusal := errors.Join(errs...)
	if refusal == nil {
		refusal = errNoAuthenticator
	}
	if len(errs) > 0 {
		h.log.DebugContext(r.Context(), "bearer token refused", "path", r.URL.Path, "error", refusal)
	}
	h.authRefused(r.Context(), refusal)
	if errors.Is(refusal, principal.ErrUnavailable) {
		// The token verified, but the account it maps to cannot be read.
		e := Unavailable("The account this token maps to cannot be determined right now; retry later.")
		e.Header = http.Header{"Retry-After": []string{"30"}}
		return principal.Principal{}, e
	}
	e := NewError(http.StatusUnauthorized, "Bearer token is missing or invalid.")
	e.Header = http.Header{"WWW-Authenticate": []string{`Bearer error="invalid_token"`}}
	return principal.Principal{}, e
}

// origin is the URL clients reach the server at, without /api/v2:
// PublicURL when set. Otherwise the request's Host, with https when the
// connection is TLS; from a trusted proxy, its X-Forwarded-Host,
// X-Forwarded-Proto and X-Forwarded-Prefix replace the host and scheme and
// add a path prefix.
func (h *handler) origin(r *http.Request) string {
	if h.deps.PublicURL != "" {
		return strings.TrimRight(h.deps.PublicURL, "/")
	}
	host := r.Host
	proto := "http"
	if r.TLS != nil {
		proto = "https"
	}
	prefix := ""
	if h.fromTrustedProxy(r) {
		if v := lastValue(r.Header, "X-Forwarded-Host"); validHost(v) {
			host = v
		}
		if v := strings.ToLower(lastValue(r.Header, "X-Forwarded-Proto")); v == "http" || v == "https" {
			proto = v
		}
		if v := strings.TrimRight(lastValue(r.Header, "X-Forwarded-Prefix"), "/"); validPrefix(v) {
			prefix = v
		}
	}
	return proto + "://" + host + prefix
}

// forwardedHeaders are the request headers origin reads from a trusted
// proxy.
var forwardedHeaders = []string{"X-Forwarded-Host", "X-Forwarded-Proto", "X-Forwarded-Prefix"}

// fromTrustedProxy reports whether the request's TCP peer is in
// TrustedProxies.
func (h *handler) fromTrustedProxy(r *http.Request) bool {
	if len(h.deps.TrustedProxies) == 0 {
		return false
	}
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	return trusted(h.deps.TrustedProxies, ap.Addr().Unmap().WithZone(""))
}

// lastValue is the last comma-separated value of the header: the one the
// nearest proxy set, when a proxy appends to a value it received.
func lastValue(hdr http.Header, name string) string {
	vs := hdr.Values(name)
	if len(vs) == 0 {
		return ""
	}
	v := vs[len(vs)-1]
	if i := strings.LastIndexByte(v, ','); i >= 0 {
		v = v[i+1:]
	}
	return strings.TrimSpace(v)
}

// validHost accepts a host with an optional port: letters, digits and
// the characters of a DNS name or a bracketed IPv6 literal.
func validHost(v string) bool {
	if v == "" || len(v) > 255 {
		return false
	}
	for _, c := range v {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.ContainsRune("-.:[]_", c):
		default:
			return false
		}
	}
	return true
}

// validPrefix accepts an absolute path of unreserved and sub-delimiter
// characters, with no empty, "." or ".." segments.
func validPrefix(v string) bool {
	if v == "" || v[0] != '/' || len(v) > 1024 {
		return false
	}
	for seg := range strings.SplitSeq(v[1:], "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
		for _, c := range seg {
			switch {
			case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
			case strings.ContainsRune("-._~!$&'()*+,;=:@%", c):
			default:
				return false
			}
		}
	}
	return true
}

// apiBase is the request's origin + /api/v2.
func (h *handler) apiBase(ctx context.Context) string {
	if o, ok := ctx.Value(originKey{}).(string); ok {
		return o + APIPrefix
	}
	return strings.TrimRight(h.deps.PublicURL, "/") + APIPrefix
}

type originKey struct{}

type principalSlotKey struct{}

// principalSlot carries the authenticated principal back out to the
// access log.
type principalSlot struct{ p *principal.Principal }

// callerFrom returns the authenticated caller; secured operations always
// have one.
func callerFrom(ctx context.Context) (principal.Principal, error) {
	p, ok := principal.From(ctx)
	if !ok {
		return principal.Principal{}, NewError(http.StatusUnauthorized, "Bearer token is missing or invalid.")
	}
	return p, nil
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

// Unwrap lets http.ResponseController reach the underlying writer.
func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }
