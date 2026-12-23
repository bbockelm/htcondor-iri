package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/golang-htcondor/audit"
	htcconfig "github.com/htcondor/golang-htcondor/config"

	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/internal/admin"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/iriaudit"
	"github.com/bbockelm/htcondor-iri/internal/metrics"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/store"
)

// TestMain runs the command itself when a test starts the test binary as
// the server.
func TestMain(m *testing.M) {
	if os.Getenv("IRI_TEST_RUN_COMMAND") == "1" {
		os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

func TestDaemonCoreArgs(t *testing.T) {
	for _, c := range []struct{ in, want []string }{
		{[]string{"serve"}, []string{"serve"}},
		{[]string{"-local-name", "IRI", "serve"}, []string{"serve", "-local-name", "IRI"}},
		{[]string{"-f", "-local-name", "IRI", "serve", "-debug"}, []string{"serve", "-f", "-local-name", "IRI", "-debug"}},
		{[]string{"-local-name"}, []string{"-local-name"}},
		{[]string{"-f"}, []string{"-f"}},
		{[]string{"version"}, []string{"version"}},
	} {
		if got := daemonCoreArgs(c.in); !slices.Equal(got, c.want) {
			t.Errorf("daemonCoreArgs(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestLiveConfig(t *testing.T) {
	base := params{"IRI_FACILITY_NAME": "Test", "IRI_FACILITY_SHORT_NAME": "test"}
	started, err := config.FromParams(base)
	if err != nil {
		t.Fatal(err)
	}
	changed := params{"IRI_FACILITY_NAME": "Renamed", "IRI_FACILITY_SHORT_NAME": "test",
		"IRI_LISTEN": ":9443", "IRI_SERVICE_USER": "someone", "IRI_MAX_REQUEST_BYTES": "2048"}
	cur, err := config.FromParams(changed)
	if err != nil {
		t.Fatal(err)
	}
	merged, pending := liveConfig(started, cur)
	if !slices.Equal(pending, []string{"IRI_LISTEN", "IRI_SERVICE_USER"}) {
		t.Errorf("pending = %q", pending)
	}
	if merged.Listen != started.Listen || merged.ServiceUser != started.ServiceUser {
		t.Errorf("restart-only settings applied live: listen %q user %q", merged.Listen, merged.ServiceUser)
	}
	if merged.Facility.Name != "Renamed" || merged.HTTP.MaxRequestBytes != 2048 {
		t.Errorf("live settings not applied: %q %d", merged.Facility.Name, merged.HTTP.MaxRequestBytes)
	}
	if _, pending := liveConfig(started, started); len(pending) != 0 {
		t.Errorf("unchanged configuration has pending settings %q", pending)
	}
	if len(restartOnly) != 31 {
		t.Errorf("%d restart-only settings", len(restartOnly))
	}
}

// TestServeStandalone runs the server as its own process outside
// condor_master: it writes its address file, serves the API, applies a
// reconfig (SIGHUP) to live settings and reports the others, records a
// refused token in its audit journal, and stops on SIGTERM.
func TestServeStandalone(t *testing.T) {
	if testing.Short() {
		t.Skip("starts the server")
	}
	dir := t.TempDir()
	logDir := filepath.Join(dir, "log")
	if err := os.Mkdir(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(dir, "condor_config")
	body := func(name, listen string, short ...string) string {
		shortName := "test"
		if len(short) > 0 {
			shortName = short[0]
		}
		return "LOG = " + logDir + "\n" +
			"USE_SHARED_PORT = false\n" +
			"IRI_LISTEN = " + listen + "\n" +
			"IRI_STATUS_STORE = memory\n" +
			"IRI_TLS_CERTIFICATE_FILE =\n" +
			"IRI_TLS_KEY_FILE =\n" +
			"IRI_STATE_DIR = " + dir + "\n" +
			"IRI_METRICS_LISTEN = 127.0.0.1:0\n" +
			"IRI_FACILITY_NAME = " + name + "\n" +
			"IRI_FACILITY_SHORT_NAME = " + shortName + "\n"
	}
	if err := writeFile(conf, body("First", "127.0.0.1:0")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "serve", "-config", conf)
	cmd.Env = append(os.Environ(), "IRI_TEST_RUN_COMMAND=1", "CONDOR_CONFIG="+conf)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		t.Logf("server stopped: %v", <-exited)
	})

	// IRI_LOG is unset: co-located, it defaults to $(LOG)/IriLog.
	logFile := filepath.Join(logDir, "IriLog")
	addrFile := filepath.Join(logDir, ".iri_address")
	var addr string
	waitFor(t, exited, &stderr, "the address file and the HTTP listener", func() bool {
		if b, err := os.ReadFile(addrFile); err != nil || !strings.HasPrefix(string(b), "<") {
			return false
		}
		addr = listenAddress(logFile)
		return addr != ""
	})

	name, _, facilityIDs := facility(t, addr)
	if name != "First" || !strings.HasPrefix(facilityIDs, config.FacilityID("test")+" ") || !strings.HasSuffix(facilityIDs, "/"+config.SiteID("test", "First")) {
		t.Fatalf("facility %q %s", name, facilityIDs)
	}
	if ids, err := (config.IDStore{Path: filepath.Join(dir, config.IDsFileName)}).Read(); err != nil || ids[config.KeyFacility] != config.FacilityID("test") {
		t.Fatalf("ids.json: %v %v", ids, err)
	}
	resp, err := http.Get("http://" + addr + "/api/v2/account/whoami")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get(iri.RequestIDHeader) == "" {
		t.Fatalf("whoami without a token: %d, request id %q", resp.StatusCode, resp.Header.Get(iri.RequestIDHeader))
	}
	// /metrics: open on IRI_METRICS_LISTEN, a bearer token on the API's
	// listener.
	if resp, err := http.Get("http://" + addr + "/metrics"); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("/metrics on the API's listener without a token: %v %v", resp, err)
	} else {
		_ = resp.Body.Close()
	}
	var metricsAddr string
	waitFor(t, exited, &stderr, "the metrics listener", func() bool {
		b, _ := os.ReadFile(logFile)
		if m := metricsRE.FindSubmatch(b); m != nil {
			metricsAddr = strings.Trim(string(m[1]), `"`)
		}
		return metricsAddr != ""
	})
	if text := getText(t, "http://"+metricsAddr+"/metrics"); !strings.Contains(text, `iri_http_requests_total{code="401",operation="whoami"} 1`) ||
		!strings.Contains(text, `iri_auth_total{outcome="refused",provider="none",reason="missing_token"} 1`) {
		t.Errorf("/metrics does not count the refused whoami:\n%s", text)
	}

	// Reconfig: the facility name and short name apply at once, keeping
	// the ids; IRI_LISTEN at restart.
	if err := writeFile(conf, body("Second", "127.0.0.1:1", "renamed")); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	waitFor(t, exited, &stderr, "the reconfig", func() bool { return facilityName(t, addr) == "Second" })
	// The site's name, part of its derived id, changed too.
	if _, short, ids := facility(t, addr); short != "renamed" || ids != facilityIDs {
		t.Errorf("after the reconfig: short name %q, ids %s (were %s)", short, ids, facilityIDs)
	}
	if b, _ := os.ReadFile(logFile); !strings.Contains(string(b), "IRI_LISTEN") || !strings.Contains(string(b), "takes effect when the server restarts") {
		t.Errorf("the log does not report IRI_LISTEN as needing a restart:\n%s", b)
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-exited:
		exited <- err
		if err != nil {
			t.Fatalf("server exit: %v\n%s", err, stderr.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the server did not stop on SIGTERM")
	}
	if b, err := os.ReadFile(addrFile); err == nil && len(b) > 0 {
		t.Errorf("address file left behind: %q", b)
	}

	journal := filepath.Join(logDir, "IriAuditLog")
	if rep := audit.Verify(journal); !rep.OK() || rep.Records == 0 {
		t.Errorf("audit journal: %d records, breaks %v", rep.Records, rep.Breaks)
	}
	refusals := 0
	for _, ad := range journalAds(t, journal) {
		if typ, _ := ad.EvaluateAttrString(audit.AttrType); typ == iriaudit.AuthRefused {
			refusals++
		}
	}
	if refusals != 1 {
		t.Errorf("%d %s records, want 1", refusals, iriaudit.AuthRefused)
	}
}

// waitFor polls cond until it holds, the server exits or a deadline
// passes.
func waitFor(t *testing.T, exited chan error, stderr *bytes.Buffer, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for !cond() {
		select {
		case err := <-exited:
			exited <- err
			t.Fatalf("server exited waiting for %s: %v\n%s", what, err, stderr.String())
		case <-tick.C:
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s\n%s", what, stderr.String())
		}
	}
}

var (
	listeningRE = regexp.MustCompile(`listening.*address=(\S+)`)
	metricsRE   = regexp.MustCompile(`serving metrics.*address=(\S+)`)
)

// getText is the body of a GET that must answer 200.
func getText(t *testing.T, url string) string {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s: %s", url, resp.Status)
	}
	return string(b)
}

// listenAddress is the HTTP address the log says the server listens on.
func listenAddress(logFile string) string {
	b, err := os.ReadFile(logFile)
	if err != nil {
		return ""
	}
	if m := listeningRE.FindSubmatch(b); m != nil {
		return strings.Trim(string(m[1]), `"`)
	}
	return ""
}

func facilityName(t *testing.T, addr string) string {
	t.Helper()
	name, _, _ := facility(t, addr)
	return name
}

// facility is the facility's name, short name, and its id and its
// site's.
func facility(t *testing.T, addr string) (name, short, ids string) {
	t.Helper()
	resp, err := http.Get("http://" + addr + "/api/v2/facility")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var f struct {
		Name  string   `json:"name"`
		Short string   `json:"short_name"`
		ID    string   `json:"id"`
		Sites []string `json:"site_uris"`
	}
	b, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatalf("facility: %d %s", resp.StatusCode, b)
	}
	return f.Name, f.Short, f.ID + " " + strings.Join(f.Sites, " ")
}

func journalAds(t *testing.T, path string) []*classad.ClassAd {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var ads []*classad.ClassAd
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		ad, err := audit.ParseLine(sc.Bytes())
		if err != nil {
			t.Fatalf("journal line: %v", err)
		}
		ads = append(ads, ad)
	}
	return ads
}

// TestBuildKeepsState: a rebuild keeps the authenticator chain while its
// knobs are unchanged, and the task backend while its settings are.
func TestBuildKeepsState(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := &server{
		rp:  &rootParts{conn: &conditionalConn{err: errors.New("no schedd in this test")}},
		rec: iriaudit.New(), log: quiet, httpLog: quiet,
	}
	projects := filepath.Join(t.TempDir(), "projects.json")
	if err := writeFile(projects, "{}"); err != nil {
		t.Fatal(err)
	}
	knobs := params{
		"IRI_FACILITY_NAME": "Test", "IRI_FACILITY_SHORT_NAME": "test",
		"IRI_AUTH_PROVIDERS": "amsc", "IRI_AUTH_amsc_TYPE": "amsc_keycard",
		"IRI_AUTH_amsc_ISSUER": "https://keycard.example.org", "IRI_AUTH_amsc_AUDIENCE": "https://iri.example.org",
		"IRI_AUTH_amsc_PROJECT_MAP": projects,
	}
	load := func() *config.Config {
		t.Helper()
		cfg, err := config.FromParams(knobs)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	_, first, err := s.build(load(), backends{})
	if err != nil {
		t.Fatal(err)
	}
	if first.chain == nil || len(first.authKnobs) < 5 {
		t.Fatalf("chain %v, %d knobs recorded", first.chain, len(first.authKnobs))
	}
	knobs["IRI_FACILITY_NAME"] = "Renamed"
	_, second, err := s.build(load(), first)
	if err != nil {
		t.Fatal(err)
	}
	if second.chain != first.chain {
		t.Error("a reconfig that left the IRI_AUTH_* knobs alone replaced the chain")
	}
	knobs["IRI_AUTH_amsc_AUDIENCE"] = "https://other.example.org"
	_, third, err := s.build(load(), second)
	if err != nil {
		t.Fatal(err)
	}
	if third.chain == second.chain || third.chain == nil {
		t.Error("a changed audience kept the old chain")
	}
}

// TestBuildKeepsWeb: a reconfig keeps the web interface while what it is
// built from is unchanged, and rebuilds it (closing the old one) when an
// IRI_WEB_* knob changes; IRI_WEB_ENABLE and the secret file wait for a
// restart.
func TestBuildKeepsWeb(t *testing.T) {
	var issuer *httptest.Server
	issuer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": issuer.URL, "jwks_uri": issuer.URL + "/jwks",
			"authorization_endpoint": issuer.URL + "/authorize", "token_endpoint": issuer.URL + "/token",
		})
	}))
	defer issuer.Close()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := &server{
		rp:  &rootParts{conn: &conditionalConn{err: errors.New("no schedd in this test")}},
		rec: iriaudit.New(), log: quiet, httpLog: quiet,
	}
	knobs := params{
		"IRI_FACILITY_NAME": "Test", "IRI_FACILITY_SHORT_NAME": "test",
		"IRI_PUBLIC_URL": "http://localhost:8443", "IRI_STATE_DIR": t.TempDir(),
		"IRI_AUTH_PROVIDERS": "web", "IRI_AUTH_web_TYPE": "oidc",
		"IRI_AUTH_web_ISSUER": issuer.URL, "IRI_AUTH_web_AUDIENCE": "iri", "IRI_AUTH_web_MAPFILE": "/dev/null",
		"IRI_WEB_ENABLE": "true", "IRI_WEB_PROVIDER": "web", "IRI_WEB_CLIENT_ID": "iri-web",
	}
	load := func() *config.Config {
		t.Helper()
		cfg, err := config.FromParams(knobs)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	_, first, err := s.build(load(), backends{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { first.web.Close() }()
	if first.web == nil {
		t.Fatal("no web interface")
	}
	knobs["IRI_MAX_REQUEST_BYTES"] = "2048"
	_, second, err := s.build(load(), first)
	if err != nil {
		t.Fatal(err)
	}
	if second.web != first.web {
		t.Error("a reconfig that changed nothing of the web interface rebuilt it")
	}
	knobs["IRI_ADMINS"] = "alice"
	_, third, err := s.build(load(), second)
	if err != nil {
		t.Fatal(err)
	}
	defer third.web.Close()
	if third.web == second.web || third.web == nil {
		t.Error("a changed IRI_ADMINS kept the old web interface")
	}
	started := load()
	knobs["IRI_WEB_ENABLE"] = "false"
	knobs["IRI_WEB_CLIENT_SECRET_FILE"] = "/etc/secret"
	cur := load()
	merged, pending := liveConfig(started, cur)
	if !merged.Web.Enable || merged.Web.ClientSecretFile != "" || !slices.Contains(pending, "IRI_WEB_ENABLE") || !slices.Contains(pending, "IRI_WEB_CLIENT_SECRET_FILE") {
		t.Errorf("IRI_WEB_ENABLE and IRI_WEB_CLIENT_SECRET_FILE applied live: %+v %q", merged.Web, pending)
	}
}

// TestAugment: the daemon ad carries the server's state and the rate
// limits' counters.
func TestAugment(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg, err := config.FromParams(params{"IRI_FACILITY_NAME": "Test", "IRI_FACILITY_SHORT_NAME": "test", "IRI_PUBLIC_URL": "https://iri.example.org"})
	if err != nil {
		t.Fatal(err)
	}
	m := metrics.New(metrics.BuildInfo{})
	s := &server{rp: &rootParts{conn: &conditionalConn{err: errors.New("no schedd in this test")}, m: m}, lim: buildLimits(cfg, quiet)}
	m.SetLimits(s.lim.in, s.lim.schedd, s.lim.db)
	s.cfg.Store(cfg)
	s.pending.Store(&[]string{"IRI_LISTEN"})
	for range 3 {
		m.Request("getJobs", http.StatusOK, time.Millisecond, false)
	}
	ad := classad.New()
	s.augment(ad)
	for attr, want := range map[string]string{
		"IriPublicURL": `"https://iri.example.org"`, "IriRequests": "3", "IriScheddReachable": "false",
		"IriRestartNeeded": `"IRI_LISTEN"`, "IriRequestsThrottled": "0", "IriScheddCalls": "0",
	} {
		e, ok := ad.Lookup(attr)
		if !ok || e.String() != want {
			t.Errorf("%s = %v, want %s", attr, e, want)
		}
	}
	if _, ok := ad.Lookup("IriServiceMode"); ok {
		t.Error("IriServiceMode without admin operations")
	}

	// The service mode, its message and its until-time.
	adm, err := admin.New(admin.Options{Store: store.New(store.NewMemory()), Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(time.Hour).Truncate(time.Second)
	if _, err := adm.SetMode(context.Background(), admin.Caller{Surface: admin.SurfaceCLI, User: "root"},
		admin.ModeInput{Mode: "read-only", Message: "Moving\n the   spool", Until: &until}); err != nil {
		t.Fatal(err)
	}
	s.admin.Store(adm)
	ad = classad.New()
	s.augment(ad)
	for attr, want := range map[string]string{
		"IriServiceMode": `"read-only"`, "IriServiceMessage": `"Moving the spool"`, "IriServiceUntil": fmt.Sprint(until.Unix()),
	} {
		e, ok := ad.Lookup(attr)
		if !ok || e.String() != want {
			t.Errorf("%s = %v, want %s", attr, e, want)
		}
	}
}

// TestLiveConfigTLSAfterDrop: after the drop the server cannot open the
// key it serves, so a reread resolves no pair; with the TLS knobs
// unchanged that is not a pending change, and the running pair stays.
func TestLiveConfigTLSAfterDrop(t *testing.T) {
	knobs := params{"IRI_FACILITY_NAME": "Test", "IRI_FACILITY_SHORT_NAME": "test",
		"AUTH_SSL_SERVER_CERTFILE": "/etc/condor/host.crt", "AUTH_SSL_SERVER_KEYFILE": "/etc/condor/host.key"}
	started, err := config.FromParams(knobs)
	if err != nil {
		t.Fatal(err)
	}
	started.TLSCertFile, started.TLSKeyFile, started.TLSProblem = "/etc/condor/host.crt", "/etc/condor/host.key", ""
	cur, err := config.FromParams(knobs)
	if err != nil {
		t.Fatal(err)
	}
	if cur.TLSProblem == "" {
		t.Fatal("the test expects the pair to be unreadable here")
	}
	merged, pending := liveConfig(started, cur)
	if len(pending) != 0 || merged.TLSCertFile != started.TLSCertFile || merged.TLSProblem != "" {
		t.Errorf("pending %q, merged %q %q", pending, merged.TLSCertFile, merged.TLSProblem)
	}
	off := maps.Clone(knobs)
	off["IRI_TLS_CERTIFICATE_FILE"], off["IRI_TLS_KEY_FILE"] = "", ""
	cur, err = config.FromParams(off)
	if err != nil {
		t.Fatal(err)
	}
	if _, pending := liveConfig(started, cur); !slices.Equal(pending, []string{"IRI_TLS_*"}) {
		t.Errorf("turning TLS off is not pending: %q", pending)
	}
}

// TestReloadStoresConfigBeforeDroppingTestKeys: when a reconfig turns
// IRI_TEST_TOKENS off and keeps the chain, the new configuration is in
// place before the temporary keys are dropped, so a test-token request
// arriving meanwhile is refused rather than installing a key that stays.
func TestReloadStoresConfigBeforeDroppingTestKeys(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := &server{
		rp:  &rootParts{conn: &conditionalConn{err: errors.New("no schedd in this test")}},
		rec: iriaudit.New(), log: quiet, httpLog: quiet,
	}
	projects := filepath.Join(t.TempDir(), "projects.json")
	if err := writeFile(projects, "{}"); err != nil {
		t.Fatal(err)
	}
	knobs := params{
		"IRI_FACILITY_NAME": "Test", "IRI_FACILITY_SHORT_NAME": "test", "IRI_TEST_TOKENS": "true",
		"IRI_STATE_DIR": t.TempDir(), "IRI_AUTH_PROVIDERS": "amsc", "IRI_AUTH_amsc_TYPE": "amsc_keycard",
		"IRI_AUTH_amsc_ISSUER": "https://keycard.example.org", "IRI_AUTH_amsc_AUDIENCE": "https://iri.example.org",
		"IRI_AUTH_amsc_PROJECT_MAP": projects,
	}
	cfg, err := config.FromParams(htcconfigFromParams(t, knobs))
	if err != nil {
		t.Fatal(err)
	}
	s.started = cfg
	h, b, err := s.build(cfg, backends{})
	if err != nil {
		t.Fatal(err)
	}
	s.handler.Store(&h)
	s.backends = b
	s.cfg.Store(cfg)
	s.pending.Store(&[]string{})

	calls := 0
	old := dropTestKeys
	dropTestKeys = func(c *config.Config, chain *auth.Chain, log *slog.Logger) {
		calls++
		if s.cfg.Load().TestTokens || s.chain.Load() != chain {
			t.Error("test keys dropped before the new configuration and chain were in place")
		}
		old(c, chain, log)
	}
	t.Cleanup(func() { dropTestKeys = old })
	knobs["IRI_TEST_TOKENS"] = "false"
	hc := htcconfigFromParams(t, knobs)
	s.reload(hc)
	if calls != 1 {
		t.Errorf("dropTestKeys called %d times, want 1 (the chain was kept)", calls)
	}
}

// htcconfigFromParams is p as an HTCondor configuration.
func htcconfigFromParams(t *testing.T, p params) *htcconfig.Config {
	t.Helper()
	var b strings.Builder
	for k, v := range p {
		fmt.Fprintf(&b, "%s = %s\n", k, v)
	}
	hc, err := htcconfig.NewFromReader(strings.NewReader(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	return hc
}

func TestAdError(t *testing.T) {
	for in, want := range map[string]string{
		`failed to connect and authenticate to schedd at <172.25.0.2:9618?addrs=172.25.0.2-9618&sock=schedd_1>: refused`: `failed to connect and authenticate to schedd at <address>: refused`,
		"dial tcp 10.0.0.5:9618: connection refused":           "dial tcp <address>: connection refused",
		"dial tcp [2001:db8::1]:9618: no route":                "dial tcp <address>: no route",
		`open /etc/condor/passwords.d/POOL: permission denied`: `open <path>: permission denied`,
		"reading \"/var/lib/condor/spool/x\"\n\twith  spaces":  `reading "<path>" with spaces`,
		"the schedd does not answer":                           "the schedd does not answer",
	} {
		if got := adError(in); got != want {
			t.Errorf("adError(%q) = %q, want %q", in, got, want)
		}
	}
	if got := adError(strings.Repeat("x", 500)); len(got) != adErrorLimit {
		t.Errorf("long error is %d bytes", len(got))
	}
}
