package webui

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"

	"github.com/bbockelm/htcondor-iri/iri"
)

// The server's own calls to the API, as a logged-in user: the reads that
// fill the API reference's examples. Each runs the API handler in-process
// (iri.NewInProcessRequest) with a one-time bearer token that only its own
// request context carries.

// csrfOK reports whether a state-changing request carries the session's
// CSRF token and comes from this site.
func (s *Server) csrfOK(r *http.Request, sess *session) bool {
	return sess.csrf != "" && s.sameOrigin(r) && subtle.ConstantTimeCompare([]byte(r.Header.Get(csrfHeader)), []byte(sess.csrf)) == 1
}

// apiAnswer is the API's answer to an in-process call.
type apiAnswer struct {
	status int
	header http.Header
	body   []byte
}

// recorder keeps an in-process call's answer.
type recorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (r *recorder) Header() http.Header { return r.header }
func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.body.Write(b)
}
func (r *recorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
}

// callAPI runs one request through the API handler as the session's
// principal.
func (s *Server) callAPI(r *http.Request, sess *session, method, path string, body any) (apiAnswer, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return apiAnswer{}, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := iri.NewInProcessRequest(r.Context(), method, s.origin+path, rd, sess.p)
	if err != nil {
		return apiAnswer{}, err
	}
	req.RemoteAddr = r.RemoteAddr
	rec := &recorder{header: http.Header{}}
	(*s.api.Load()).ServeHTTP(rec, req)
	if rec.status == 0 {
		rec.status = http.StatusOK
	}
	return apiAnswer{status: rec.status, header: rec.header, body: rec.body.Bytes()}, nil
}

func (s *Server) apiUnavailable(w http.ResponseWriter) bool {
	if s.api.Load() == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "The API is not available to the web interface."})
		return true
	}
	return false
}
