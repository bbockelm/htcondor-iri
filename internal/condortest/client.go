//go:build linux || darwin

package condortest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Client calls the environment's API (paths are under /api/v2) with one
// bearer token, or none.
type Client struct {
	base  string
	token func() (string, error)
	http  *http.Client
}

// Client returns a client acting as the demo user; "" means no token.
func (e *Env) Client(user string) *Client {
	c := &Client{base: e.URL + "/api/v2", http: &http.Client{Timeout: 60 * time.Second}}
	if user != "" {
		c.token = func() (string, error) { return e.in.Token(user) }
	}
	return c
}

// ClientWithToken returns a client presenting tok, a token from any
// issuer.
func (e *Env) ClientWithToken(tok string) *Client {
	return &Client{base: e.URL + "/api/v2", http: &http.Client{Timeout: 60 * time.Second},
		token: func() (string, error) { return tok, nil }}
}

// Response is one answer.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

// JSON is the body decoded as a JSON object (nil if it is not one).
func (r *Response) JSON() map[string]any {
	var m map[string]any
	_ = json.Unmarshal(r.Body, &m)
	return m
}

// Decode decodes the body into v.
func (r *Response) Decode(v any) error { return json.Unmarshal(r.Body, v) }

// Do sends method path (under /api/v2, with any query) with body, if not
// nil, as JSON, and the extra headers.
func (c *Client) Do(ctx context.Context, method, path string, body any, header map[string]string) (*Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	if c.token != nil {
		tok, err := c.token()
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	return &Response{Status: resp.StatusCode, Header: resp.Header, Body: b}, nil
}

// Final job states.
var finalStates = map[string]bool{"completed": true, "failed": true, "canceled": true}

// WaitJob polls the job as the client until it reaches a final state
// (completed, failed or canceled) and returns its last status document.
// An error means the timeout passed first; the document is then the last
// one read.
func (c *Client) WaitJob(ctx context.Context, computeID, id string, timeout time.Duration) (map[string]any, error) {
	var last map[string]any
	err := Poll(ctx, timeout, 500*time.Millisecond, func(ctx context.Context) (bool, error) {
		r, err := c.Do(ctx, http.MethodGet, "/compute/status/"+computeID+"/"+id, nil, nil)
		if err != nil {
			return false, err
		}
		if r.Status != http.StatusOK {
			return false, fmt.Errorf("GET job %s: %d %s", id, r.Status, bytes.TrimSpace(r.Body))
		}
		last = r.JSON()
		state := Str(last, "status", "state")
		return finalStates[state], fmt.Errorf("job %s is %s", id, state)
	})
	return last, err
}

// WaitTask polls the task as the client until it completes, fails or is
// canceled, and returns its last document.
func (c *Client) WaitTask(ctx context.Context, id string, timeout time.Duration) (map[string]any, error) {
	var last map[string]any
	err := Poll(ctx, timeout, 200*time.Millisecond, func(ctx context.Context) (bool, error) {
		r, err := c.Do(ctx, http.MethodGet, "/task/"+id, nil, nil)
		if err != nil {
			return false, err
		}
		if r.Status != http.StatusOK {
			return false, fmt.Errorf("GET task %s: %d %s", id, r.Status, bytes.TrimSpace(r.Body))
		}
		last = r.JSON()
		status := Str(last, "status")
		return finalStates[status], fmt.Errorf("task %s is %s", id, status)
	})
	return last, err
}

// Str follows keys through nested JSON objects to a string ("" if absent).
func Str(m map[string]any, keys ...string) string {
	s, _ := path(m, keys...).(string)
	return s
}

// Num follows keys through nested JSON objects to a number.
func Num(m map[string]any, keys ...string) (float64, bool) {
	f, ok := path(m, keys...).(float64)
	return f, ok
}

func path(m map[string]any, keys ...string) any {
	var v any = m
	for _, k := range keys {
		mm, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = mm[k]
	}
	return v
}
