package iri

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bbockelm/htcondor-iri/principal"
)

// Error is a failure with an HTTP status, answered as an RFC 9457 problem
// (the specification's Problem schema).
type Error struct {
	Status int
	// Title defaults to the status text.
	Title string
	// Detail is shown to the client.
	Detail string
	// InvalidParams names the offending parameters or fields.
	InvalidParams []InvalidParam
	// Header holds extra response headers, e.g. Retry-After.
	Header http.Header
	// Problem, when set, is the problem type's slug (the last segment of
	// "type") instead of the status's.
	Problem string
	// Err is the underlying cause; logged, never shown.
	Err error
}

// InvalidParam names one offending parameter or body field.
type InvalidParam struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

func (e *Error) Error() string {
	msg := fmt.Sprintf("%d %s", e.Status, e.title())
	if e.Detail != "" {
		msg += ": " + e.Detail
	}
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

func (e *Error) Unwrap() error { return e.Err }

func (e *Error) title() string {
	if e.Title != "" {
		return e.Title
	}
	return http.StatusText(e.Status)
}

// NewError returns an Error with the given status and detail.
func NewError(status int, format string, args ...any) *Error {
	return &Error{Status: status, Detail: fmt.Sprintf(format, args...)}
}

// BadRequest is a 400.
func BadRequest(format string, args ...any) *Error {
	return NewError(http.StatusBadRequest, format, args...)
}

// NotFound is a 404.
func NotFound(format string, args ...any) *Error {
	return NewError(http.StatusNotFound, format, args...)
}

// Unprocessable is a 422 naming the field (a JSON path such as
// "resources.node_count") and why its value is refused.
func Unprocessable(field, reason string) *Error {
	return &Error{
		Status:        http.StatusUnprocessableEntity,
		Detail:        field + ": " + reason,
		InvalidParams: []InvalidParam{{Name: field, Reason: reason}},
	}
}

// NotImplemented is a 501. field names what is not implemented; it may be
// empty when a whole operation is meant.
func NotImplemented(field, reason string) *Error {
	e := &Error{Status: http.StatusNotImplemented, Detail: reason}
	if field != "" {
		e.Detail = field + ": " + reason
		e.InvalidParams = []InvalidParam{{Name: field, Reason: reason}}
	}
	return e
}

// Conflict is a 409. A positive retryAfter is sent as Retry-After.
func Conflict(retryAfter time.Duration, format string, args ...any) *Error {
	e := NewError(http.StatusConflict, format, args...)
	if retryAfter > 0 {
		secs := int((retryAfter + time.Second - 1) / time.Second)
		e.Header = http.Header{"Retry-After": []string{strconv.Itoa(secs)}}
	}
	return e
}

// Unavailable is a 503.
func Unavailable(format string, args ...any) *Error {
	return NewError(http.StatusServiceUnavailable, format, args...)
}

// problemTypes are the problem type slugs the reference implementation
// uses, by status.
var problemTypes = map[int]string{
	http.StatusBadRequest:          "invalid-parameter",
	http.StatusUnauthorized:        "unauthorized",
	http.StatusForbidden:           "forbidden",
	http.StatusNotFound:            "not-found",
	http.StatusMethodNotAllowed:    "method-not-allowed",
	http.StatusConflict:            "conflict",
	http.StatusUnprocessableEntity: "unprocessable-entity",
	http.StatusTooManyRequests:     "too-many-requests",
	http.StatusInternalServerError: "internal-error",
	http.StatusNotImplemented:      "not-implemented",
	http.StatusServiceUnavailable:  "service-unavailable",
	http.StatusGatewayTimeout:      "gateway-timeout",
}

// asError turns any error into an *Error; errors that are not one become a
// 500 that hides their text.
func asError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Status: http.StatusInternalServerError, Detail: "An unexpected error occurred.", Err: err}
}

// writeProblem answers r with e as an application/problem+json body.
func (h *handler) writeProblem(w http.ResponseWriter, r *http.Request, e *Error) {
	if big := overLimit(r); big != nil {
		e = big
	}
	busy := busyProblem(e)
	if busy != nil {
		e = busy
	}
	base := h.origin(r)
	if c := connectionProblem(e, base); c != nil {
		e = c
	}
	slug := problemTypes[e.Status]
	if e.Problem != "" {
		slug = e.Problem
	}
	if slug == "" {
		slug = "generic-error"
	}
	body := map[string]any{
		"type":     base + "/problems/" + slug,
		"title":    e.title(),
		"status":   e.Status,
		"detail":   e.Detail,
		"instance": base + escapedRequestURI(r),
	}
	if e.Detail == "" {
		body["detail"] = e.title()
	}
	if len(e.InvalidParams) > 0 {
		body["invalid_params"] = e.InvalidParams
	}
	for k, vs := range e.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	if e.Status == http.StatusUnauthorized && w.Header().Get("WWW-Authenticate") == "" {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	// A busy schedd or htcondordb is logged by its gate, a line now and then.
	if e.Status >= 500 && e.Err != nil && busy == nil {
		h.log.ErrorContext(r.Context(), "request failed", "method", r.Method, "path", r.URL.Path, "status", e.Status, "error", e.Err)
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(e.Status)
	_ = json.NewEncoder(w).Encode(body)
}

// Problem types of a caller whose account the server holds no grant for
// (IRI_USER_CREDENTIALS = htcondor-api).
const (
	ProblemNotConnected    = "account-not-connected"
	ProblemConnectionEnded = "account-connection-ended"
)

// connectionProblem is the answer when e was caused by the server holding
// no grant to act as the caller's account, whatever answer the backend
// wrapped it in: 403, telling the user to sign in to the web interface.
func connectionProblem(e *Error, base string) *Error {
	if e.Err == nil {
		return nil
	}
	web := base + "/"
	switch {
	case errors.Is(e.Err, principal.ErrNotConnected):
		return &Error{Status: http.StatusForbidden, Problem: ProblemNotConnected, Err: e.Err,
			Detail: "This server is not connected to your account on the access point. Sign in to the web interface at " + web + " to connect it."}
	case errors.Is(e.Err, principal.ErrConnectionEnded):
		return &Error{Status: http.StatusForbidden, Problem: ProblemConnectionEnded, Err: e.Err,
			Detail: "The access point ended this server's access to your account. Sign in to the web interface at " + web + " to connect it again."}
	}
	return nil
}

// escapedRequestURI is the request's path and query, escaped so the
// result is a valid URI reference.
func escapedRequestURI(r *http.Request) string {
	u := url.URL{Path: r.URL.Path, RawQuery: r.URL.RawQuery}
	s := u.EscapedPath()
	if r.URL.RawQuery != "" {
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err == nil {
			s += "?" + q.Encode()
		} else {
			s += "?" + url.QueryEscape(r.URL.RawQuery)
		}
	}
	return strings.ReplaceAll(s, " ", "%20")
}
