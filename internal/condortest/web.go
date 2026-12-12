//go:build linux || darwin

package condortest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// WebClient calls the web interface's routes (/web/api/...) with a
// logged-in session's cookies.
type WebClient struct {
	base    string
	cookies map[string]*http.Cookie
	http    *http.Client
}

// WebLogin logs user in to the web interface through the demo's provider,
// as a browser does, and returns a client holding the session.
func (e *Env) WebLogin(t testing.TB, user string) *WebClient {
	t.Helper()
	w := &WebClient{base: e.URL, cookies: map[string]*http.Cookie{}, http: &http.Client{
		Timeout:       60 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	ctx := context.Background()
	resp, err := w.do(ctx, http.MethodGet, e.URL+"/login?next=/", nil)
	if err != nil || resp.StatusCode != http.StatusFound {
		t.Fatalf("web login: /login: %v %v", status(resp), err)
	}
	authz, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("web login: %v", err)
	}
	form := authz.Query()
	form.Set("username", user)
	form.Set("password", e.in.Password)
	form.Set("decision", "allow")
	authz.RawQuery = ""
	resp, err = w.do(ctx, http.MethodPost, authz.String(), strings.NewReader(form.Encode()))
	if err != nil || resp.StatusCode != http.StatusFound {
		t.Fatalf("web login: sign-in at the provider: %v %v", status(resp), err)
	}
	resp, err = w.do(ctx, http.MethodGet, resp.Header.Get("Location"), nil)
	if err != nil || resp.StatusCode != http.StatusFound || strings.Contains(resp.Header.Get("Location"), "login_error") {
		t.Fatalf("web login: callback: %v %v %q", status(resp), err, resp.Header.Get("Location"))
	}
	return w
}

func status(r *http.Response) string {
	if r == nil {
		return "no response"
	}
	return r.Status
}

// do sends a request with the client's cookies (Secure ones included: the
// demo serves plain HTTP on localhost, which browsers treat as secure)
// and keeps the cookies the answer sets. A body is sent as a form.
func (w *WebClient) do(ctx context.Context, method, u string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if strings.HasPrefix(u, w.base) {
		for _, c := range w.cookies {
			req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
		}
	}
	resp, err := w.http.Do(req)
	if err != nil {
		return nil, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	for _, c := range resp.Cookies() {
		if c.MaxAge < 0 {
			delete(w.cookies, c.Name)
		} else {
			w.cookies[c.Name] = c
		}
	}
	return resp, nil
}

// Get fetches path (from the server's root, e.g. /web/api/dashboard).
func (w *WebClient) Get(ctx context.Context, path string) (*Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, w.base+path, nil)
	if err != nil {
		return nil, err
	}
	for _, c := range w.cookies {
		req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	resp, err := w.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &Response{Status: resp.StatusCode, Header: resp.Header, Body: b}, nil
}

// CSRF returns the session's CSRF token, "" when the session has ended.
func (w *WebClient) CSRF(ctx context.Context) (string, error) {
	r, err := w.Get(ctx, "/web/api/session")
	if err != nil {
		return "", err
	}
	var s struct {
		CSRF string `json:"csrf_token"`
	}
	if err := json.Unmarshal(r.Body, &s); err != nil {
		return "", fmt.Errorf("/web/api/session: %w", err)
	}
	return s.CSRF, nil
}

// Send sends method to path with the session's cookies, the CSRF token
// csrf and a JSON body (nil: none).
func (w *WebClient) Send(ctx context.Context, method, path, csrf string, body any) (*Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, w.base+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-CSRF-Token", csrf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, c := range w.cookies {
		req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	resp, err := w.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &Response{Status: resp.StatusCode, Header: resp.Header, Body: b}, nil
}

// Stream opens path (an event stream) with the session's cookies; the
// caller reads and closes the body. It has no client timeout.
func (w *WebClient) Stream(ctx context.Context, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, w.base+path, nil)
	if err != nil {
		return nil, err
	}
	for _, c := range w.cookies {
		req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	return (&http.Client{CheckRedirect: w.http.CheckRedirect}).Do(req)
}
