package mapcallout

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

const (
	iss   = "https://cilogon.example.org"
	cred  = "s3cr3t-mapping-credential"
	alice = "alice"
)

// service is a mapping service stub.
type service struct {
	srv      *httptest.Server
	requests atomic.Int64

	mu      sync.Mutex
	bodies  []request
	authz   []string
	answers map[string]func(w http.ResponseWriter) // by subject
}

func newService(t *testing.T) *service {
	t.Helper()
	s := &service{answers: map[string]func(http.ResponseWriter){}}
	s.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requests.Add(1)
		var req request
		b, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "bad method or type", http.StatusBadRequest)
			return
		}
		if err := json.Unmarshal(b, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.bodies = append(s.bodies, req)
		s.authz = append(s.authz, r.Header.Get("Authorization"))
		answer := s.answers[req.Subject]
		s.mu.Unlock()
		if answer == nil {
			writeJSON(w, `{"user": null}`)
			return
		}
		answer(w)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func writeJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, body)
}

func (s *service) answer(sub string, f func(w http.ResponseWriter)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answers[sub] = f
}

func (s *service) maps(sub, user string) {
	s.answer(sub, func(w http.ResponseWriter) { writeJSON(w, `{"user": "`+user+`", "note": "ignored"}`) })
}

func (s *service) last() (request, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bodies[len(s.bodies)-1], s.authz[len(s.authz)-1]
}

// clock is a settable clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func tokenFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "mapping.token")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func newClient(t *testing.T, s *service, mod func(*Config)) (*Client, *clock, *bytes.Buffer) {
	t.Helper()
	clk := &clock{t: time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)}
	logs := &bytes.Buffer{}
	cfg := Config{
		Provider:   "cilogon",
		URL:        s.srv.URL + "/map",
		TokenFile:  tokenFile(t, cred+"\n"),
		Claims:     []string{"email", "groups", "absent"},
		HTTPClient: s.srv.Client(),
		Logger:     slog.New(slog.NewTextHandler(logs, nil)),
		Now:        clk.Now,
	}
	if mod != nil {
		mod(&cfg)
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c, clk, logs
}

var tokenClaims = map[string]any{
	"iss":    iss,
	"sub":    "sub-alice",
	"email":  "alice@example.edu",
	"groups": []any{"physics", "chem"},
	"secret": "not configured, never sent",
}

func TestMapped(t *testing.T) {
	s := newService(t)
	s.maps("sub-alice", alice)
	c, _, _ := newClient(t, s, nil)
	user, ok, err := c.Map(context.Background(), iss, "sub-alice", tokenClaims)
	if err != nil || !ok || user != alice {
		t.Fatalf("got %q %v %v, want alice", user, ok, err)
	}
	req, authz := s.last()
	if authz != "Bearer "+cred {
		t.Fatalf("Authorization %q, want the token file's credential", authz)
	}
	if req.Provider != "cilogon" || req.Issuer != iss || req.Subject != "sub-alice" {
		t.Fatalf("request %+v", req)
	}
	want := map[string]any{"email": "alice@example.edu", "groups": []any{"physics", "chem"}}
	gb, _ := json.Marshal(req.Claims)
	wb, _ := json.Marshal(want)
	if !bytes.Equal(gb, wb) {
		t.Fatalf("claims sent %s, want %s (only configured claims the token has)", gb, wb)
	}
}

func TestRequestShape(t *testing.T) {
	// The body is exactly the documented object: no token, no other member.
	var raw []byte
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ = io.ReadAll(r.Body)
		writeJSON(w, `{"user":"alice"}`)
	}))
	defer srv.Close()
	c, err := New(Config{Provider: "p", URL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Map(context.Background(), iss, "s", map[string]any{"email": "x"}); err != nil {
		t.Fatal(err)
	}
	const want = `{"provider":"p","issuer":"https://cilogon.example.org","subject":"s","claims":{}}`
	if string(raw) != want {
		t.Fatalf("body %s, want %s", raw, want)
	}
}

func TestNoTokenFileNoAuthorization(t *testing.T) {
	s := newService(t)
	s.maps("sub-alice", alice)
	c, _, _ := newClient(t, s, func(c *Config) { c.TokenFile = "" })
	if _, _, err := c.Map(context.Background(), iss, "sub-alice", nil); err != nil {
		t.Fatal(err)
	}
	if _, authz := s.last(); authz != "" {
		t.Fatalf("Authorization %q sent without a token file", authz)
	}
}

func TestNoMapping(t *testing.T) {
	s := newService(t)
	c, _, _ := newClient(t, s, nil)
	user, ok, err := c.Map(context.Background(), iss, "nobody", nil)
	if err != nil || ok || user != "" {
		t.Fatalf("got %q %v %v, want no mapping", user, ok, err)
	}
}

// TestFailsClosed: every answer outside the contract is an error, logged,
// not cached, and never logs the credential.
func TestFailsClosed(t *testing.T) {
	status := func(code int) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { http.Error(w, "nope", code) }
	}
	body := func(b string) func(http.ResponseWriter) { return func(w http.ResponseWriter) { writeJSON(w, b) } }
	cases := map[string]func(http.ResponseWriter){
		"500":               status(http.StatusInternalServerError),
		"503":               status(http.StatusServiceUnavailable),
		"401":               status(http.StatusUnauthorized),
		"404":               status(http.StatusNotFound),
		"204":               func(w http.ResponseWriter) { w.WriteHeader(http.StatusNoContent) },
		"redirect":          func(w http.ResponseWriter) { w.Header().Set("Location", "/elsewhere"); w.WriteHeader(http.StatusFound) },
		"not JSON":          body(`alice`),
		"empty":             body(``),
		"array":             body(`["alice"]`),
		"JSON null":         body(`null`),
		"no user member":    body(`{"username": "alice"}`),
		"user is a number":  body(`{"user": 7}`),
		"user is an object": body(`{"user": {"name": "alice"}}`),
		"trailing data":     body(`{"user": "alice"} {"user": "root"}`),
		"empty user":        body(`{"user": ""}`),
		"root":              body(`{"user": "root"}`),
		"condor":            body(`{"user": "condor"}`),
		"user@domain":       body(`{"user": "alice@example.org"}`),
		"space":             body(`{"user": "alice bob"}`),
		"path":              body(`{"user": "../alice"}`),
		"leading digit":     body(`{"user": "1alice"}`),
		"too long":          body(`{"user": "a` + strings.Repeat("b", 64) + `"}`),
		"oversized": func(w http.ResponseWriter) {
			writeJSON(w, `{"user": "alice", "pad": "`+strings.Repeat("x", MaxResponseBytes)+`"}`)
		},
	}
	s := newService(t)
	c, _, logs := newClient(t, s, nil)
	ran := 0
	for name, answer := range cases {
		sub := "sub-" + name
		s.answer(sub, answer)
		before := s.requests.Load()
		for range 2 {
			user, ok, err := c.Map(context.Background(), iss, sub, nil)
			if err == nil || ok || user != "" {
				t.Errorf("%s: got %q %v %v, want an error", name, user, ok, err)
			}
			if !errors.Is(err, ErrService) && !errors.Is(err, ErrBadUser) {
				t.Errorf("%s: %v is neither ErrService nor ErrBadUser", name, err)
			}
		}
		if n := s.requests.Load() - before; n != 2 {
			t.Errorf("%s: %d requests for two lookups; a failure must not be cached", name, n)
		}
		ran++
	}
	if ran != len(cases) || ran < 20 {
		t.Fatalf("ran %d cases", ran)
	}
	if c.cacheLen() != 0 {
		t.Fatalf("%d failures cached", c.cacheLen())
	}
	out := logs.String()
	if strings.Count(out, "mapping service: refusing the caller") != 2*len(cases) {
		t.Fatalf("expected one log line per refusal; log:\n%s", out)
	}
	if strings.Contains(out, cred) {
		t.Fatal("the credential reached the log")
	}
	if !strings.Contains(out, "refused the server's credential") {
		t.Fatal("a 401 from the service is not called out in the log")
	}
}

func TestTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	c, err := New(Config{URL: srv.URL, HTTPClient: srv.Client(), Timeout: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, ok, err := c.Map(context.Background(), iss, "slow", nil)
	if !errors.Is(err, ErrService) || ok {
		t.Fatalf("got %v %v, want ErrService", ok, err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("a 200 ms timeout held the request for %v", d)
	}
}

func TestUnreachable(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	url, client := srv.URL, srv.Client()
	srv.Close()
	c, err := New(Config{URL: url, HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := c.Map(context.Background(), iss, "s", nil); !errors.Is(err, ErrService) || ok {
		t.Fatalf("got %v %v, want ErrService", ok, err)
	}
}

func TestTLSVerified(t *testing.T) {
	s := newService(t)
	s.maps("sub-alice", alice)
	// The default client trusts the system roots only, not the test CA.
	c, err := New(Config{URL: s.srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Map(context.Background(), iss, "sub-alice", nil); !errors.Is(err, ErrService) ||
		!strings.Contains(err.Error(), "certificate") {
		t.Fatalf("got %v, want a certificate error", err)
	}
	if s.requests.Load() != 0 {
		t.Fatal("the request reached an unverified server")
	}
}

func TestCacheTTL(t *testing.T) {
	s := newService(t)
	s.maps("sub-alice", alice)
	c, clk, _ := newClient(t, s, func(c *Config) {
		c.CacheTTL = 10 * time.Minute
		c.NegativeCacheTTL = time.Minute
	})
	ctx := context.Background()
	lookup := func(sub string) string {
		t.Helper()
		user, _, err := c.Map(ctx, iss, sub, tokenClaims)
		if err != nil {
			t.Fatal(err)
		}
		return user
	}
	steps := []struct {
		advance  time.Duration
		sub      string
		user     string
		requests int64 // total so far
	}{
		{0, "sub-alice", alice, 1},
		{0, "sub-alice", alice, 1},
		{9 * time.Minute, "sub-alice", alice, 1},
		{0, "nobody", "", 2},
		{59 * time.Second, "nobody", "", 2},
		{time.Second, "nobody", "", 3},                     // negative entry expired
		{time.Minute - time.Second, "sub-alice", alice, 4}, // positive entry expired at 10 min
		{0, "sub-alice", alice, 4},
	}
	for i, st := range steps {
		clk.Add(st.advance)
		if got := lookup(st.sub); got != st.user {
			t.Fatalf("step %d: %q, want %q", i, got, st.user)
		}
		if n := s.requests.Load(); n != st.requests {
			t.Fatalf("step %d: %d requests, want %d", i, n, st.requests)
		}
	}
	// A different claim value is a different identity.
	other := map[string]any{"email": "other@example.edu"}
	if _, _, err := c.Map(ctx, iss, "sub-alice", other); err != nil {
		t.Fatal(err)
	}
	if n := s.requests.Load(); n != 5 {
		t.Fatalf("%d requests; a changed claim must not hit the cache", n)
	}
}

func TestCacheOff(t *testing.T) {
	s := newService(t)
	s.maps("sub-alice", alice)
	c, _, _ := newClient(t, s, func(c *Config) { c.CacheTTL, c.NegativeCacheTTL = -1, -1 })
	for range 3 {
		if _, _, err := c.Map(context.Background(), iss, "sub-alice", nil); err != nil {
			t.Fatal(err)
		}
		if _, _, err := c.Map(context.Background(), iss, "nobody", nil); err != nil {
			t.Fatal(err)
		}
	}
	if n := s.requests.Load(); n != 6 {
		t.Fatalf("%d requests with caching off, want 6", n)
	}
}

func TestCacheBounded(t *testing.T) {
	s := newService(t)
	c, _, _ := newClient(t, s, nil)
	for i := range MaxCacheEntries + 5 {
		c.store(string(rune(i))+"key", alice)
	}
	if n := c.cacheLen(); n > MaxCacheEntries {
		t.Fatalf("cache holds %d entries, bound %d", n, MaxCacheEntries)
	}
}

func TestTokenRotation(t *testing.T) {
	s := newService(t)
	s.maps("sub-alice", alice)
	c, _, _ := newClient(t, s, func(c *Config) { c.CacheTTL = -1 })
	path := c.cfg.TokenFile
	ctx := context.Background()
	if _, _, err := c.Map(ctx, iss, "sub-alice", nil); err != nil {
		t.Fatal(err)
	}
	if _, authz := s.last(); authz != "Bearer "+cred {
		t.Fatalf("Authorization %q", authz)
	}
	// A new credential of another length; a rename replaces it atomically.
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte("rotated-credential-2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Map(ctx, iss, "sub-alice", nil); err != nil {
		t.Fatal(err)
	}
	if _, authz := s.last(); authz != "Bearer rotated-credential-2" {
		t.Fatalf("Authorization %q after rotation", authz)
	}
	// A credential replaced by an unusable file refuses rather than
	// keeping the old one.
	if err := os.WriteFile(tmp, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Map(ctx, iss, "sub-alice", nil); !errors.Is(err, ErrService) {
		t.Fatalf("got %v with an empty token file, want ErrService", err)
	}
}

func TestNewRefuses(t *testing.T) {
	good := tokenFile(t, cred)
	open := filepath.Join(t.TempDir(), "open.token")
	if err := os.WriteFile(open, []byte(cred), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o644); err != nil {
		t.Fatal(err)
	}
	cases := map[string]Config{
		"http":                 {URL: "http://map.example.com/map"},
		"no scheme":            {URL: "map.example.com/map"},
		"no host":              {URL: "https:///map"},
		"userinfo":             {URL: "https://user:pw@map.example.com/map"},
		"fragment":             {URL: "https://map.example.com/map#x"},
		"missing token file":   {URL: "https://map.example.com/", TokenFile: "/nonexistent/token"},
		"world-readable token": {URL: "https://map.example.com/", TokenFile: open},
		"empty token":          {URL: "https://map.example.com/", TokenFile: tokenFile(t, " \n")},
		"two-line token":       {URL: "https://map.example.com/", TokenFile: tokenFile(t, "a\nb")},
		"token with space":     {URL: "https://map.example.com/", TokenFile: tokenFile(t, "a b")},
		"huge token":           {URL: "https://map.example.com/", TokenFile: tokenFile(t, strings.Repeat("a", MaxTokenFileBytes+1))},
	}
	for name, cfg := range cases {
		c, err := New(cfg)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if strings.Contains(err.Error(), cred) {
			t.Errorf("%s: the error shows the credential", name)
		}
		_ = c
	}
	if _, err := New(Config{URL: "https://map.example.com/map?site=x", TokenFile: good}); err != nil {
		t.Fatalf("a valid configuration was refused: %v", err)
	}
}

// roundTripper answers from a function, without a network, so the test
// can run in a synctest bubble.
type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestConcurrentLookupsShareOneRequest: callers waiting for the same
// identity share the one request in flight, and a caller that gives up
// does not cancel it for the others.
func TestConcurrentLookupsShareOneRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var requests atomic.Int64
		client := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			requests.Add(1)
			select {
			case <-release:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"user":"alice"}`)),
			}, nil
		})}
		c, err := New(Config{URL: "https://map.example.com/map", HTTPClient: client})
		if err != nil {
			t.Fatal(err)
		}
		const n = 8
		var wg sync.WaitGroup
		var mapped atomic.Int64
		lookup := func(ctx context.Context) {
			wg.Go(func() {
				if user, ok, err := c.Map(ctx, iss, "sub-alice", nil); err == nil && ok && user == alice {
					mapped.Add(1)
				}
			})
		}
		// The first caller starts the request, then gives up.
		impatient, giveUp := context.WithCancel(context.Background())
		lookup(impatient)
		synctest.Wait()
		for range n - 1 {
			lookup(context.Background())
		}
		synctest.Wait()
		giveUp()
		synctest.Wait()
		if mapped.Load() != 0 || requests.Load() != 1 {
			t.Fatalf("before release: %d mapped, %d requests", mapped.Load(), requests.Load())
		}
		close(release)
		wg.Wait()
		if requests.Load() != 1 {
			t.Fatalf("%d requests for %d concurrent lookups, want 1", requests.Load(), n)
		}
		if mapped.Load() != n-1 {
			t.Fatalf("%d of the %d patient lookups mapped", mapped.Load(), n-1)
		}
		if c.cacheLen() != 1 {
			t.Fatalf("the shared answer was not cached")
		}
	})
}

func TestTimeoutInBubble(t *testing.T) {
	// The configured timeout bounds the shared request on the fake clock.
	synctest.Test(t, func(t *testing.T) {
		client := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		})}
		c, err := New(Config{URL: "https://map.example.com/map", HTTPClient: client, Timeout: 3 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if _, _, err := c.Map(context.Background(), iss, "s", nil); !errors.Is(err, ErrService) {
			t.Fatalf("got %v, want ErrService", err)
		}
		if d := time.Since(start); d != 3*time.Second {
			t.Fatalf("the request was held %v, want the 3 s timeout", d)
		}
	})
}
