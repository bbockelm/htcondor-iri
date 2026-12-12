package iri

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
	"github.com/bbockelm/htcondor-iri/principal"
)

// tokenAuth accepts "<user>-token" as <user>.
type tokenAuth struct{}

func (tokenAuth) Authenticate(_ context.Context, bearer string) (principal.Principal, error) {
	user, ok := strings.CutSuffix(bearer, "-token")
	if !ok || user == "" || user == "bad" {
		return principal.Principal{}, errors.New("bad token")
	}
	return principal.Principal{LocalUser: user, Provider: "test", Issuer: "https://issuer", Subject: user}, nil
}

// throttled is the API handler with the given limits in front, as the
// server mounts it.
type throttled struct {
	t   *testing.T
	h   http.Handler
	log *logBuffer
}

func newThrottled(t *testing.T, c ratelimit.IncomingConfig, o ThrottleOptions, mutate func(*Deps)) *throttled {
	t.Helper()
	lb := &logBuffer{}
	log := slog.New(slog.NewTextHandler(lb, &slog.HandlerOptions{Level: slog.LevelDebug}))
	d := Deps{Catalog: testCatalog(), Authenticators: []principal.Authenticator{tokenAuth{}}, Status: sampleStatus(), Logger: log}
	allDeps(&d)
	if mutate != nil {
		mutate(&d)
	}
	o.Logger = log
	return &throttled{t: t, h: Throttle(New(d), ratelimit.NewIncoming(c), o), log: lb}
}

// do sends a request from peer (host:port) with optional bearer token
// and header pairs.
func (e *throttled) do(method, target, peer, token, body string, hdr ...string) response {
	e.t.Helper()
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, target, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, target, nil)
	}
	r.RemoteAddr = peer
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Add(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, r)
	return response{code: rec.Code, header: rec.Header(), body: rec.Body.Bytes()}
}

// checkTooMany asserts a 429 problem with a Retry-After of secs.
func checkTooMany(t *testing.T, r response, secs int, detail string) {
	t.Helper()
	p := checkProblem(t, r, http.StatusTooManyRequests)
	if got := r.header.Get("Retry-After"); got != fmt.Sprint(secs) {
		t.Errorf("Retry-After %q, want %d", got, secs)
	}
	if typ, _ := p["type"].(string); !strings.HasSuffix(typ, "/problems/too-many-requests") {
		t.Errorf("problem type %q", typ)
	}
	if d, _ := p["detail"].(string); !strings.Contains(d, detail) {
		t.Errorf("detail %q lacks %q", d, detail)
	}
}

const jobsPath = "/api/v2/compute/status/" + computeID + "/7.0"

func TestThrottleKeepsAccountsApart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newThrottled(t, ratelimit.IncomingConfig{Client: ratelimit.Rate{PerSecond: 0.5, Burst: 3}}, ThrottleOptions{}, nil)
		// alice and bob share an address; each has a bucket of their own.
		const peer = "192.0.2.10:40000"
		for i := range 3 {
			if r := e.do("GET", jobsPath, peer, "alice-token", ""); r.code != http.StatusOK {
				t.Fatalf("alice's request %d: %d %s", i+1, r.code, r.body)
			}
		}
		checkTooMany(t, e.do("GET", jobsPath, peer, "alice-token", ""), 2, "Too many requests from this client")
		for i := range 3 {
			if r := e.do("GET", jobsPath, peer, "bob-token", ""); r.code != http.StatusOK {
				t.Fatalf("bob's request %d throttled by alice's burst: %d %s", i+1, r.code, r.body)
			}
		}
		// The refusal is logged, with the account it was kept for.
		if !strings.Contains(e.log.String(), "client=account:alice") {
			t.Errorf("log lacks the refusal:\n%s", e.log.String())
		}
		time.Sleep(2 * time.Second)
		if r := e.do("GET", jobsPath, peer, "alice-token", ""); r.code != http.StatusOK {
			t.Fatalf("alice still refused after her bucket refilled: %d", r.code)
		}
	})
}

func TestThrottleByAddressBehindTrustedProxy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newThrottled(t, ratelimit.IncomingConfig{Client: ratelimit.Rate{PerSecond: 1, Burst: 2}},
			ThrottleOptions{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}, nil)
		const proxy = "10.1.2.3:5555"
		facility := "/api/v2/facility"
		// Two clients behind the proxy: two buckets.
		for range 2 {
			if r := e.do("GET", facility, proxy, "", "", "X-Forwarded-For", "198.51.100.7"); r.code != http.StatusOK {
				t.Fatalf("first client: %d", r.code)
			}
		}
		checkTooMany(t, e.do("GET", facility, proxy, "", "", "X-Forwarded-For", "198.51.100.7"), 1, "Too many requests")
		if r := e.do("GET", facility, proxy, "", "", "X-Forwarded-For", "198.51.100.8"); r.code != http.StatusOK {
			t.Fatalf("second client behind the proxy throttled by the first: %d", r.code)
		}
		// X-Forwarded-For from a peer that is not a trusted proxy is
		// ignored: the request is keyed by its own address.
		const direct = "203.0.113.5:4000"
		for i := range 2 {
			if r := e.do("GET", facility, direct, "", "", "X-Forwarded-For", fmt.Sprint("192.0.2.", i)); r.code != http.StatusOK {
				t.Fatalf("direct request %d: %d", i+1, r.code)
			}
		}
		checkTooMany(t, e.do("GET", facility, direct, "", "", "X-Forwarded-For", "192.0.2.99"), 1, "Too many requests")
		// An address before the proxy's own entry is not the key either.
		if r := e.do("GET", facility, proxy, "", "", "X-Forwarded-For", "192.0.2.50, 198.51.100.7"); r.code != http.StatusTooManyRequests {
			t.Fatalf("an extra leading entry was not throttled: %d", r.code)
		}
	})
}

func TestClientAddr(t *testing.T) {
	proxies := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("2001:db8:ff::/48")}
	for _, tc := range []struct {
		peer string
		xff  []string
		want string
	}{
		{"203.0.113.5:1", nil, "203.0.113.5"},
		{"203.0.113.5:1", []string{"192.0.2.1"}, "203.0.113.5"},
		{"10.0.0.1:1", nil, "10.0.0.1"},
		{"10.0.0.1:1", []string{"192.0.2.1"}, "192.0.2.1"},
		{"10.0.0.1:1", []string{"192.0.2.1, 10.9.9.9"}, "192.0.2.1"},
		{"10.0.0.1:1", []string{"192.0.2.9", "192.0.2.1, 10.9.9.9"}, "192.0.2.1"},
		{"10.0.0.1:1", []string{"192.0.2.1, garbage, 10.9.9.9"}, "10.9.9.9"},
		{"10.0.0.1:1", []string{"192.0.2.1:8080"}, "192.0.2.1"},
		{"[::ffff:10.0.0.1]:1", []string{"192.0.2.1"}, "192.0.2.1"},
		{"[2001:db8:1:2:3:4:5:6]:1", nil, "2001:db8:1:2::/64"},
		{"[2001:db8:ff::1]:1", []string{"2001:db8:9:9::42"}, "2001:db8:9:9::/64"},
		{"@", nil, "@"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = tc.peer
		for _, v := range tc.xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		if got := clientAddr(r, proxies); got != tc.want {
			t.Errorf("peer %s, X-Forwarded-For %q: %q, want %q", tc.peer, tc.xff, got, tc.want)
		}
	}
}

func TestThrottleWriteLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newThrottled(t, ratelimit.IncomingConfig{
			Client: ratelimit.Rate{PerSecond: 100, Burst: 100},
			Write:  ratelimit.Rate{PerSecond: 0.2, Burst: 2},
		}, ThrottleOptions{}, nil)
		const peer = "192.0.2.10:40000"
		submit := "/api/v2/compute/job/" + computeID
		spec := `{"executable":"/bin/true"}`
		// An invalid request costs no write token.
		if r := e.do("POST", submit, peer, "alice-token", `{"executable":7}`); r.code != http.StatusBadRequest {
			t.Fatalf("invalid submit: %d %s", r.code, r.body)
		}
		for i := range 2 {
			if r := e.do("POST", submit, peer, "alice-token", spec); r.code != http.StatusOK {
				t.Fatalf("submit %d: %d %s", i+1, r.code, r.body)
			}
		}
		checkTooMany(t, e.do("POST", submit, peer, "alice-token", spec), 5, "job submissions")
		checkTooMany(t, e.do("POST", "/api/v2/filesystem/mkdir/"+fsID, peer, "alice-token", `{"path":"/home/alice/d"}`), 5, "filesystem operations")
		// Reads are not writes.
		if r := e.do("GET", jobsPath, peer, "alice-token", ""); r.code != http.StatusOK {
			t.Fatalf("read refused by the write limit: %d", r.code)
		}
		if r := e.do("POST", submit, peer, "bob-token", spec); r.code != http.StatusOK {
			t.Fatalf("bob's submit refused by alice's: %d", r.code)
		}
	})
}

func TestThrottleAuthFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newThrottled(t, ratelimit.IncomingConfig{
			Client:      ratelimit.Rate{PerSecond: 100, Burst: 100},
			AuthFailure: ratelimit.Rate{PerSecond: 0.1, Burst: 2},
		}, ThrottleOptions{}, nil)
		const peer = "192.0.2.66:1"
		for i := range 2 {
			if r := e.do("GET", jobsPath, peer, "bad-token", ""); r.code != http.StatusUnauthorized {
				t.Fatalf("bad token %d: %d", i+1, r.code)
			}
		}
		checkTooMany(t, e.do("GET", jobsPath, peer, "bad-token", ""), 10, "refused credentials")
		// Every request with a token from that address waits it out...
		checkTooMany(t, e.do("GET", jobsPath, peer, "alice-token", ""), 10, "refused credentials")
		// ...but not one without, nor another address's.
		if r := e.do("GET", "/api/v2/facility", peer, "", ""); r.code != http.StatusOK {
			t.Fatalf("anonymous read: %d", r.code)
		}
		if r := e.do("GET", jobsPath, "192.0.2.67:1", "alice-token", ""); r.code != http.StatusOK {
			t.Fatalf("another address: %d", r.code)
		}
		// A token on an operation that needs none is not a failure.
		for range 5 {
			if r := e.do("GET", "/api/v2/facility", "192.0.2.68:1", "anything", ""); r.code != http.StatusOK {
				t.Fatalf("token on a public read: %d", r.code)
			}
		}
	})
}

func TestThrottleLoginPaths(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/login", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusFound) })
		mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {})
		h := Throttle(mux, ratelimit.NewIncoming(ratelimit.IncomingConfig{Login: ratelimit.Rate{PerSecond: 1, Burst: 1}}),
			ThrottleOptions{LoginPaths: []string{"/login"}, Logger: slog.New(slog.DiscardHandler)})
		get := func(path string) response {
			r := httptest.NewRequest("GET", path, nil)
			r.RemoteAddr = "192.0.2.1:1"
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			return response{code: rec.Code, header: rec.Header(), body: rec.Body.Bytes()}
		}
		if r := get("/login"); r.code != http.StatusFound {
			t.Fatalf("first login: %d", r.code)
		}
		checkTooMany(t, get("/login"), 1, "login or token")
		if r := get("/other"); r.code != http.StatusOK {
			t.Fatalf("a page refused by the login limit: %d", r.code)
		}
	})
}

func TestThrottleInFlight(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{})
	slow := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		entered <- struct{}{}
		<-release
	})
	h := Throttle(slow, ratelimit.NewIncoming(ratelimit.IncomingConfig{InFlight: 1}), ThrottleOptions{Logger: slog.New(slog.DiscardHandler)})
	done := make(chan int)
	go func() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v2/facility", nil))
		done <- rec.Code
	}()
	<-entered
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v2/facility", nil))
	p := checkProblem(t, response{code: rec.Code, header: rec.Header(), body: rec.Body.Bytes()}, http.StatusServiceUnavailable)
	if rec.Header().Get("Retry-After") != "1" || !strings.Contains(p["detail"].(string), "too many requests in progress") {
		t.Errorf("Retry-After %q, detail %v", rec.Header().Get("Retry-After"), p["detail"])
	}
	close(release)
	if code := <-done; code != http.StatusOK {
		t.Fatalf("first request: %d", code)
	}
	go func() { <-entered }()
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v2/facility", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("refused after the first request ended: %d", rec.Code)
	}
}

// busyCompute fails every read with err.
type busyCompute struct {
	fakeCompute
	err error
}

func (b *busyCompute) Get(context.Context, principal.Principal, string, string, JobQuery) (api.Job, error) {
	return api.Job{}, b.err
}

func TestBusyGateAnswers503(t *testing.T) {
	busy := &ratelimit.BusyError{Target: "schedd", RetryAfter: 2500 * time.Millisecond}
	for _, tc := range []struct {
		name   string
		err    error
		detail string
	}{
		{"bare", fmt.Errorf("query: %w", busy), "The schedd is busy. Retry after 3 seconds."},
		{"wrapped in a 503", &Error{Status: http.StatusServiceUnavailable, Detail: "The job cannot be read right now.", Err: busy},
			"The job cannot be read right now. Retry after 3 seconds."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, func(d *Deps) { d.Compute = &busyCompute{err: tc.err} })
			r := e.get(jobsPath, goodToken)
			p := checkProblem(t, r, http.StatusServiceUnavailable)
			if r.header.Get("Retry-After") != "3" {
				t.Errorf("Retry-After %q, want 3", r.header.Get("Retry-After"))
			}
			if p["detail"] != tc.detail {
				t.Errorf("detail %q, want %q", p["detail"], tc.detail)
			}
			if strings.Contains(e.log.String(), "request failed") {
				t.Errorf("a busy refusal was logged as a failure:\n%s", e.log.String())
			}
		})
	}
}

func TestThrottleNilIsTransparent(t *testing.T) {
	h := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	if got := Throttle(h, nil, ThrottleOptions{}); fmt.Sprintf("%p", got) != fmt.Sprintf("%p", h) {
		t.Fatal("Throttle with no limits wrapped the handler")
	}
}
