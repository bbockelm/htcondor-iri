//go:build linux || darwin

package demo

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bbockelm/htcondor-iri/internal/config"
)

func TestSettle(t *testing.T) {
	st, err := settle(Options{}, nil)
	if err != nil || st.Port != DefaultPort || !slices.Equal(st.Users, DefaultUsers) || st.Admin != "alice" ||
		st.URL != "http://localhost:8743" || st.Issuer != "http://localhost:8743/idp" {
		t.Fatalf("defaults: %+v %v", st, err)
	}
	prev := &State{Port: 9000, Users: []string{"carol", "dave"}, Admin: "dave"}
	if st, err := settle(Options{}, prev); err != nil || st.Port != 9000 || !slices.Equal(st.Users, prev.Users) || st.Admin != "dave" {
		t.Fatalf("from the last run: %+v %v", st, err)
	}
	if st, err := settle(Options{Port: 9100, Users: []string{"erin"}}, prev); err != nil || st.Port != 9100 || st.Admin != "erin" {
		t.Fatalf("flags over the last run: %+v %v", st, err)
	}
	bad := []Options{
		{Users: []string{"Alice"}},
		{Users: []string{"root"}},
		{Users: []string{"a", "a"}},
		{Users: []string{"a/b"}},
		{Admin: "mallory"},
		{Port: 70000},
	}
	for _, o := range bad {
		if _, err := settle(o, nil); err == nil {
			t.Errorf("settle(%+v) accepted", o)
		}
	}
}

func TestConditionEnv(t *testing.T) {
	env, dropped := conditionEnv([]string{"PATH=/bin", "CONDOR_CONFIG=/etc/condor/condor_config", "_CONDOR_SCHEDD_NAME=x", "_condor_LOG=/tmp", "HOME=/h"}, "/d/condor_config")
	want := []string{"PATH=/bin", "HOME=/h", "CONDOR_CONFIG=/d/condor_config"}
	if !slices.Equal(env, want) || len(dropped) != 3 {
		t.Fatalf("env %v dropped %v", env, dropped)
	}
}

func TestStartedPids(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "log"), 0o755); err != nil {
		t.Fatal(err)
	}
	log := `12/12/26 08:00:00 ** condor_master (CONDOR_MASTER) STARTING UP
12/12/26 08:00:01 Started DaemonCore process "/sbin/condor_collector", pid and pgroup = 100
12/12/26 09:00:00 ** condor_master (CONDOR_MASTER) STARTING UP
12/12/26 09:00:01 Started DaemonCore process "/sbin/condor_collector", pid and pgroup = 200
12/12/26 09:00:01 Started process "/bin/htcondor-iri", pid and pgroup = 201
`
	if err := os.WriteFile(filepath.Join(dir, "log", "MasterLog"), []byte(log), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := startedPids(dir); !slices.Equal(got, []int{200, 201}) {
		t.Fatalf("startedPids = %v, want the last start's [200 201]", got)
	}
}

// The configuration the demo writes is one the server accepts, with the
// demo's provider, the web interface and both filesystems.
func TestConfigAccepted(t *testing.T) {
	dir := t.TempDir()
	if err := makeLayout(dir); err != nil {
		t.Fatal(err)
	}
	st, err := settle(Options{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeUserFiles(dir, st); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "condor_config")
	bins := binaries{Master: "/x/sbin/condor_master", SBin: "/x/sbin", Bin: "/x/bin", HTCondorDB: "/x/htcondordb", Self: "/x/htcondor-iri"}
	if err := writeConfig(file, configParams{Dir: dir, Bin: bins, OSUser: "someone", CollectorPort: 1, IRIPort: 2,
		PublicURL: st.URL, Issuer: st.Issuer, Users: st.Users, Admin: st.Admin, WebClientID: WebClientID}); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Web.Enable || cfg.Web.ClientID != WebClientID || cfg.PublicURL != st.URL || len(cfg.Filesystems) != 2 ||
		len(cfg.AuthProviders) != 1 || cfg.AuthProviders[0].Name != "demo" || cfg.StateDir != filepath.Join(dir, "state") {
		t.Fatalf("config: web %+v public %q filesystems %d providers %+v state %q", cfg.Web, cfg.PublicURL, len(cfg.Filesystems), cfg.AuthProviders, cfg.StateDir)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "idp", "users.map"))
	if strings.Count(string(b), "SCITOKENS") != 2 || !strings.Contains(string(b), `"http://localhost:8743/idp,demo-user-bob" bob`) {
		t.Fatalf("users.map:\n%s", b)
	}
}

// The front end hands the browser the server's __Host- cookies as
// iri-demo- cookies without Secure, and the server gets them back under
// its own names.
func TestFrontCookies(t *testing.T) {
	var got []string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, c := range r.Cookies() {
			got = append(got, c.Name+"="+c.Value)
		}
		http.SetCookie(w, &http.Cookie{Name: "__Host-iri_session", Value: "s1", Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode, MaxAge: 3600})
		http.SetCookie(w, &http.Cookie{Name: "__Host-iri_login", Value: "", Path: "/", Secure: true, MaxAge: -1})
		http.SetCookie(w, &http.Cookie{Name: "other", Value: "o", Secure: true})
	}))
	defer backend.Close()
	u, _ := url.Parse(backend.URL)
	front := httptest.NewServer(frontHandler(http.NotFoundHandler(), u, t.TempDir()))
	defer front.Close()

	req, _ := http.NewRequest(http.MethodGet, front.URL+"/activity", nil)
	req.Header.Set("Cookie", "iri-demo-iri_session=abc; __Host-iri_session=forged; keep=1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if !slices.Equal(got, []string{"__Host-iri_session=abc", "keep=1"}) {
		t.Errorf("the server got cookies %v", got)
	}
	set := map[string]*http.Cookie{}
	for _, c := range resp.Cookies() {
		set[c.Name] = c
	}
	s := set["iri-demo-iri_session"]
	if s == nil || s.Value != "s1" || s.Secure || !s.HttpOnly || s.SameSite != http.SameSiteLaxMode || s.Path != "/" || s.MaxAge != 3600 {
		t.Errorf("session cookie %+v", s)
	}
	if l := set["iri-demo-iri_login"]; l == nil || l.MaxAge >= 0 {
		t.Errorf("cleared login cookie %+v", l)
	}
	if o := set["other"]; o == nil || !o.Secure {
		t.Errorf("a cookie without the __Host- prefix changed: %+v", o)
	}
	if len(set) != 3 || set["__Host-iri_session"] != nil {
		t.Errorf("cookies set: %v", resp.Header.Values("Set-Cookie"))
	}
}

// The front end listens on loopback only, unless -listen names another
// address; an unspecified address replaces 127.0.0.1.
func TestListenFront(t *testing.T) {
	addrs := func(ls []net.Listener) []string {
		var out []string
		for _, l := range ls {
			out = append(out, l.Addr().(*net.TCPAddr).IP.String())
			_ = l.Close()
		}
		return out
	}
	// want is the first listener's address; ::1 may follow. Go listens
	// on 0.0.0.0 with a dual-stack socket, [::], where the host has IPv6.
	cases := []struct {
		extra string
		want  []string
	}{
		{"", []string{"127.0.0.1"}},
		{"127.0.0.1", []string{"127.0.0.1"}},
		{"0.0.0.0", []string{"0.0.0.0", "::"}},
	}
	for _, c := range cases {
		port, err := freePort()
		if err != nil {
			t.Fatal(err)
		}
		ls, err := listenFront(c.extra, port)
		if err != nil {
			t.Fatalf("listenFront(%q): %v", c.extra, err)
		}
		got := addrs(ls)
		if len(got) == 0 || !slices.Contains(c.want, got[0]) || len(got) > 2 || (len(got) == 2 && got[1] != "::1") {
			t.Errorf("listenFront(%q) listens on %v, want one of %v and perhaps ::1", c.extra, got, c.want)
		}
	}
	for _, bad := range []string{"localhost", "0.0.0.0:80", "nonsense"} {
		if ls, err := listenFront(bad, 1); err == nil {
			addrs(ls)
			t.Errorf("listenFront(%q) accepted", bad)
		}
	}
	// A port in use is refused, and nothing is left listening.
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()
	if ls, err := listenFront("", busy.Addr().(*net.TCPAddr).Port); err == nil {
		addrs(ls)
		t.Error("listenFront on a busy port succeeded")
	}
}

// TestBannerKeepsTokenOutOfArguments: the banner's commands write the
// token's header to a file with printf, a shell builtin, and curl reads it
// from there.
func TestBannerKeepsTokenOutOfArguments(t *testing.T) {
	var b strings.Builder
	printBanner(&b, bannerInfo{
		State: State{Users: []string{"alice"}, URL: "http://localhost:8743", Issuer: "http://localhost:8743/idp", CLIClientID: "cli", Admin: "alice"},
		Dir:   "/tmp/demo", Password: "pw", Config: "/tmp/demo/condor_config", Self: "htcondor-iri",
	})
	out := b.String()
	n := 0
	for line := range strings.SplitSeq(out, "\n") {
		if strings.Contains(line, "Bearer") {
			n++
			if want := `  (umask 077; printf 'Authorization: Bearer %s\n' "$IRI_TOKEN" > ~/.iri-demo-auth)`; line != want {
				t.Errorf("banner line %q, want %q", line, want)
			}
		}
	}
	if n != 1 || !strings.Contains(out, "curl -s -H @$HOME/.iri-demo-auth http://localhost:8743/api/v2/account/whoami") {
		t.Errorf("banner:\n%s", out)
	}
}
