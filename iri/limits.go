package iri

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
)

// DefaultMaxRequestBytes is Deps.MaxRequestBytes's default. The largest
// IRI request, a JobSpec, is a few kilobytes.
const DefaultMaxRequestBytes int64 = 1 << 20

// DefaultMaxUploadBytes is Deps.MaxUploadBytes's default, the IRI
// specification's 5 MiB upload limit.
const DefaultMaxUploadBytes int64 = 5 << 20

// UploadOverhead is how far an upload's multipart body may exceed
// Deps.MaxUploadBytes: room for the boundaries, part headers and small
// form fields around the file.
const UploadOverhead int64 = 64 << 10

// bodyLimit bounds one request's body and records whether the client
// sent more.
type bodyLimit struct {
	max   int64  // bytes of body read at most
	shown int64  // the limit the problem names
	field string // the field the problem names: body, or file for an upload
	hit   atomic.Bool
}

type bodyLimitKey struct{}

// problem is the answer to a body over the limit. The specification
// declares no 413 for any operation, so it is a 422 naming the field,
// as an upload over the task backend's own limit is.
func (l *bodyLimit) problem() *Error {
	if l.field == "file" {
		return Unprocessable(l.field, fmt.Sprintf("larger than the upload limit of %d bytes; use the storage resource for larger files", l.shown))
	}
	return Unprocessable(l.field, fmt.Sprintf("the request body is larger than the %d-byte limit", l.shown))
}

// limitBody bounds r's body for op: an upload's by the upload limit plus
// UploadOverhead, every other request's by the JSON limit. It returns
// the request to continue with and, when the client declared a length
// over the limit, the problem to answer without reading anything.
func (h *handler) limitBody(w http.ResponseWriter, r *http.Request, op operation) (*http.Request, *Error) {
	l := &bodyLimit{max: h.maxRequest, shown: h.maxRequest, field: "body"}
	if op.ID == string(OpUpload) {
		l.max, l.shown, l.field = h.maxUpload+UploadOverhead, h.maxUpload, "file"
	}
	r = r.WithContext(context.WithValue(r.Context(), bodyLimitKey{}, l))
	if r.ContentLength > l.max {
		return r, l.problem()
	}
	if r.Body != nil && r.Body != http.NoBody {
		r.Body = &limitedBody{rc: http.MaxBytesReader(w, r.Body, l.max), l: l}
	}
	return r, nil
}

// overLimit returns the problem for r when its body went over the limit.
// Whatever failed after that failed for want of the rest of the body.
func overLimit(r *http.Request) *Error {
	if l, ok := r.Context().Value(bodyLimitKey{}).(*bodyLimit); ok && l.hit.Load() {
		return l.problem()
	}
	return nil
}

// limitedBody notes when its http.MaxBytesReader refuses to read on: the
// validator, the generated decoders and the backends report the failure
// in their own words, and the handler answers it as a body over the limit.
type limitedBody struct {
	rc io.ReadCloser
	l  *bodyLimit
}

func (b *limitedBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		b.l.hit.Store(true)
	}
	return n, err
}

func (b *limitedBody) Close() error { return b.rc.Close() }
