package metrics

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/bbockelm/htcondor-iri/internal/opname"
	"github.com/bbockelm/htcondor-iri/principal"
)

// Path is where the metrics are served.
const Path = "/metrics"

// Handler serves the metrics in Prometheus's exposition formats, to
// anyone who reaches it: it is what IRI_METRICS_LISTEN serves.
func (m *Metrics) Handler() http.Handler {
	if m == nil {
		return http.NotFoundHandler()
	}
	h := promhttp.HandlerFor(m.Gatherer(), promhttp.HandlerOpts{ErrorHandling: promhttp.ContinueOnError})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		opname.Set(r.Context(), "metrics")
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// Instrument returns h with every request counted under the operation
// the handlers behind it name (opname.Set), with its status and duration.
func (m *Metrics) Instrument(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ctx, slot := opname.With(r.Context())
		sw := &statusWriter{ResponseWriter: w}
		h.ServeHTTP(sw, r.WithContext(ctx))
		code := sw.status
		if code == 0 {
			code = http.StatusOK
		}
		m.Request(slot.Name(), code, time.Since(start), slot.Streaming())
	})
}

// statusWriter notes the status of a response.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Access is who may read the metrics on the API's listener.
type Access struct {
	// Token, when not empty, is a bearer token that reads them
	// (IRI_METRICS_TOKEN_FILE's content).
	Token string
	// Authenticators check any other bearer token; it reads them when it
	// maps to one of Admins (IRI_WEB_ADMINS).
	Authenticators []principal.Authenticator
	Admins         []string
}

// Protected serves the metrics on the API's listener: only to a request
// with a bearer token, either a.Token or a token of an administrator.
// Others are answered 401, or 403 for a token of an account that is not
// an administrator.
func (m *Metrics) Protected(a Access) http.Handler {
	h := m.Handler()
	var want [32]byte
	if a.Token != "" {
		want = sha256.Sum256([]byte(a.Token))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		opname.Set(r.Context(), "metrics")
		scheme, tok, ok := strings.Cut(r.Header.Get("Authorization"), " ")
		tok = strings.TrimSpace(tok)
		if !ok || !strings.EqualFold(scheme, "Bearer") || tok == "" {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "a bearer token is required", http.StatusUnauthorized)
			return
		}
		if a.Token != "" {
			got := sha256.Sum256([]byte(tok))
			if subtle.ConstantTimeCompare(got[:], want[:]) == 1 {
				h.ServeHTTP(w, r)
				return
			}
		}
		for _, au := range a.Authenticators {
			p, err := au.Authenticate(r.Context(), tok)
			if err != nil || p.LocalUser == "" {
				continue
			}
			if !slices.Contains(a.Admins, p.LocalUser) {
				http.Error(w, "this account may not read the metrics", http.StatusForbidden)
				return
			}
			h.ServeHTTP(w, r)
			return
		}
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		http.Error(w, "the bearer token is not accepted", http.StatusUnauthorized)
	})
}
