package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/auth/testtoken"
	"github.com/bbockelm/htcondor-iri/internal/admin"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/iriaudit"
	"github.com/bbockelm/htcondor-iri/store"
	"github.com/bbockelm/htcondor-iri/test/tokenissuer"
)

func TestModeCommands(t *testing.T) {
	st := memoryStore(t)
	reported := reports(t)
	conf := exampleConfig(t)
	ctx := context.Background()

	code, out, errs := runCmd("mode", "read-only", "-config", conf, "-message", "Moving the spool", "-until", "+2h")
	if code != 0 || !strings.Contains(out, "read-only") || !strings.Contains(out, "Moving the spool") {
		t.Fatalf("mode read-only: %d %q %s", code, out, errs)
	}
	ss, _ := st.ServiceState(ctx)
	if ss.Mode.Mode != store.ModeReadOnly || ss.Mode.Until == nil || ss.Mode.Until.Sub(ss.Mode.Since) != 2*time.Hour || ss.Mode.SetBy == "" {
		t.Errorf("stored %+v", ss.Mode)
	}
	code, out, _ = runCmd("mode", "show", "-config", conf)
	if code != 0 || !strings.Contains(out, "mode:") || !strings.Contains(out, "until:") {
		t.Errorf("mode show: %d %q", code, out)
	}
	code, out, _ = runCmd("mode", "maintenance", "-config", conf, "-message", "Kernel upgrades")
	if code != 0 || !strings.Contains(out, "incident:") {
		t.Fatalf("mode maintenance: %d %q", code, out)
	}
	ss, _ = st.ServiceState(ctx)
	inc, err := st.Incident(ctx, ss.Mode.IncidentID)
	if err != nil || inc.Name != admin.MaintenanceIncidentName || len(inc.ResourceIDs) != 3 {
		t.Errorf("maintenance incident %+v %v", inc, err)
	}
	code, out, _ = runCmd("mode", "show", "-config", conf, "-json")
	var shown struct {
		Mode store.Mode `json:"mode"`
	}
	if err := json.Unmarshal([]byte(out), &shown); code != 0 || err != nil || shown.Mode.Mode != "maintenance" {
		t.Errorf("mode show -json: %d %v %q", code, err, out)
	}
	if code, _, errs = runCmd("mode", "normal", "-config", conf); code != 0 {
		t.Fatalf("mode normal: %d %s", code, errs)
	}
	inc, _ = st.Incident(ctx, inc.ID)
	if inc.Resolution != "completed" {
		t.Errorf("maintenance incident not resolved: %+v", inc)
	}

	// Refusals: the layer's validation, the CLI's usage.
	for _, c := range []struct {
		args []string
		code int
		msg  string
	}{
		{[]string{"mode", "normal", "-config", conf, "-message", "back"}, 1, "message: only read-only and maintenance"},
		{[]string{"mode", "read-only", "-config", conf, "-until", "-1h"}, 1, "until: is not in the future"},
		{[]string{"mode", "read-only", "-config", conf, "-until", "tomorrow"}, 1, "tomorrow"},
		{[]string{"mode", "off"}, 2, "is not show"},
		{[]string{"mode"}, 2, "usage"},
		{[]string{"mode", "read-only", "extra"}, 2, "usage"},
	} {
		code, _, errs := runCmd(c.args...)
		if code != c.code || !strings.Contains(errs, c.msg) {
			t.Errorf("%v: %d %q, want %d and %q", c.args, code, errs, c.code, c.msg)
		}
	}

	// Each change was reported once with the type every surface uses,
	// leaving Via to the server; the refused ones as failures.
	var kinds []string
	for _, e := range *reported {
		if _, ok := e.Details["Via"]; ok {
			t.Errorf("the CLI sent Via: %+v", e)
		}
		kinds = append(kinds, e.Type+"/"+e.Outcome)
	}
	want := []string{"app.iri.mode/success", "app.iri.mode/success", "app.iri.mode/success", "app.iri.mode/failure", "app.iri.mode/failure"}
	if !slices.Equal(kinds, want) {
		t.Errorf("reported %q, want %q", kinds, want)
	}
	if e := (*reported)[3]; e.Reason != "invalid" || !strings.Contains(e.Error, "message") {
		t.Errorf("refusal reported as %+v", e)
	}
}

func TestResourceCommands(t *testing.T) {
	st := memoryStore(t)
	reported := reports(t)
	conf := exampleConfig(t)
	ctx := context.Background()
	if code, out, errs := runCmd("resource", "status", "pool", "down", "-config", conf, "-reason", "drained"); code != 0 || !strings.Contains(out, "pool: down") {
		t.Fatalf("resource status: %d %q %s", code, out, errs)
	}
	if code, out, errs := runCmd("resource", "status", "-config", conf, "home", "degraded"); code != 0 {
		t.Fatalf("resource status: %d %q %s", code, out, errs)
	}
	code, out, _ := runCmd("resource", "list", "-config", conf)
	if code != 0 || !strings.Contains(out, "drained") || strings.Count(out, "\n") != 4 {
		t.Errorf("resource list: %d\n%s", code, out)
	}
	if code, _, errs := runCmd("resource", "clear", "pool", "-config", conf); code != 0 {
		t.Fatalf("resource clear: %d %s", code, errs)
	}
	ss, _ := st.ServiceState(ctx)
	if len(ss.Overrides) != 1 || ss.Overrides[0].Status != "degraded" {
		t.Errorf("overrides %+v", ss.Overrides)
	}
	var rows []map[string]any
	code, out, _ = runCmd("resource", "list", "-config", conf, "-json")
	if err := json.Unmarshal([]byte(out), &rows); code != 0 || err != nil || len(rows) != 3 {
		t.Errorf("resource list -json: %d %v %s", code, err, out)
	}
	for _, c := range []struct {
		args []string
		code int
		msg  string
	}{
		{[]string{"resource", "status", "nope", "down", "-config", conf}, 1, `no resource "nope"`},
		{[]string{"resource", "status", "pool", "sideways", "-config", conf}, 1, "status"},
		{[]string{"resource", "status", "pool", "-config", conf}, 2, "usage"},
		{[]string{"resource", "clear", "-config", conf}, 2, "usage"},
		{[]string{"resource", "drop"}, 2, "usage"},
	} {
		code, _, errs := runCmd(c.args...)
		if code != c.code || !strings.Contains(errs, c.msg) {
			t.Errorf("%v: %d %q, want %d and %q", c.args, code, errs, c.code, c.msg)
		}
	}
	if n := len(*reported); n != 5 {
		t.Errorf("%d events reported (3 changes, 2 refused), want 5", n)
	}
	for _, e := range *reported {
		if e.Type != iriaudit.ResourceStatus {
			t.Errorf("reported %+v", e)
		}
	}
}

func TestCLIRefusesMemoryStore(t *testing.T) {
	t.Setenv("_CONDOR_IRI_STATE_DIR", t.TempDir()) // ids.json
	conf := writeConfig(t, "IRI_STATUS_STORE = memory")
	code, _, errs := runCmd("mode", "read-only", "-config", conf)
	if code != 1 || !strings.Contains(errs, "IRI_STATUS_STORE = memory") {
		t.Errorf("mode with a memory store: %d %q", code, errs)
	}
}

// journalRecorder collects the server's audit events.
type journalRecorder struct {
	mu  sync.Mutex
	evs []audit.AppEvent
}

func (j *journalRecorder) RecordApp(_ context.Context, e audit.AppEvent) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.evs = append(j.evs, e)
}

func (j *journalRecorder) ofType(typ string) []audit.AppEvent {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []audit.AppEvent
	for _, e := range j.evs {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

// adminServer is the server's API handler built from a configuration
// with IRI_ADMINS = ops, over db, with tokens from a test issuer.
type adminServer struct {
	t       *testing.T
	h       http.Handler
	chain   *auth.Chain
	iss     *tokenissuer.Server
	journal *journalRecorder
}

func newAdminServer(t *testing.T, db *store.Memory) *adminServer {
	t.Helper()
	iss := tokenissuer.Start(t, tokenissuer.Options{}, true)
	dir := t.TempDir()
	mf := filepath.Join(dir, "users.map")
	if err := os.WriteFile(mf, fmt.Appendf(nil, "SCITOKENS \"%[1]s,ops-sub\" ops\nSCITOKENS \"%[1]s,alice-sub\" alice\n", iss.URL()), 0o600); err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(ca, iss.CertPEM(), 0o600); err != nil {
		t.Fatal(err)
	}
	old := statusStore
	statusStore = func(*conditionalConn) (*store.Store, error) { return store.New(db), nil }
	t.Cleanup(func() { statusStore = old })
	// No compute or filesystem resource: their backends need a schedd.
	t.Setenv("CONDOR_CONFIG", "ONLY_ENV")
	file := filepath.Join(dir, "condor_config")
	if err := os.WriteFile(file, []byte(strings.Join([]string{
		"IRI_FACILITY_NAME = Test", "IRI_FACILITY_SHORT_NAME = test",
		"IRI_ADMINS = ops",
		"IRI_AUTH_PROVIDERS = idp",
		"IRI_AUTH_idp_TYPE = oidc",
		"IRI_AUTH_idp_ISSUER = " + iss.URL(),
		"IRI_AUTH_idp_AUDIENCE = https://iri.example.org",
		"IRI_AUTH_idp_MAPFILE = " + mf,
		"IRI_AUTH_idp_CA_FILE = " + ca,
	}, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	j := &journalRecorder{}
	rec := iriaudit.New()
	rec.Attach(j)
	s := &server{rp: &rootParts{conn: &conditionalConn{err: errors.New("no schedd in this test")}}, rec: rec, log: quiet, httpLog: quiet}
	h, b, err := s.build(cfg, backends{})
	if err != nil {
		t.Fatal(err)
	}
	return &adminServer{t: t, h: h, chain: b.chain, iss: iss, journal: j}
}

func (a *adminServer) token(sub string) string {
	a.t.Helper()
	tok, err := a.iss.Mint(tokenissuer.Token{Subject: sub, Audience: []string{"https://iri.example.org"}})
	if err != nil {
		a.t.Fatal(err)
	}
	return tok
}

func (a *adminServer) do(method, path, token, body string) (int, map[string]any) {
	a.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	r := httptest.NewRequest(method, path, rd)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	a.h.ServeHTTP(rec, r)
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	return rec.Code, m
}

// TestServerAdminAPI: the server's handler serves the admin operations
// to the accounts in IRI_ADMINS only, records them, keeps the mode in the
// store across a restart, and picks up a change the CLI makes.
func TestServerAdminAPI(t *testing.T) {
	db := store.NewMemory()
	a := newAdminServer(t, db)
	ops, alice := a.token("ops-sub"), a.token("alice-sub")
	mode := admin.AdminPrefix + "/mode"
	body := `{"mode":"read-only","message":"Moving the spool"}`
	if code, _ := a.do("PUT", mode, "", body); code != http.StatusUnauthorized {
		t.Errorf("no token: %d", code)
	}
	if code, _ := a.do("PUT", mode, alice, body); code != http.StatusForbidden {
		t.Errorf("alice: %d", code)
	}
	if code, m := a.do("PUT", mode, ops, body); code != http.StatusOK || m["mode"] != "read-only" {
		t.Fatalf("ops: %d %v", code, m)
	}
	if code, m := a.do("GET", admin.ServicePath, "", ""); code != http.StatusOK || m["mode"] != "read-only" || m["message"] != "Moving the spool" {
		t.Errorf("public read: %d %v", code, m)
	}
	evs := a.journal.ofType(iriaudit.Mode)
	if len(evs) != 2 || evs[0].Outcome != audit.OutcomeDenied || evs[0].Actor != "alice" ||
		evs[1].Outcome != audit.OutcomeSuccess || evs[1].Actor != "ops" || evs[1].Details["Via"] != "api" || evs[1].Details["Provider"] != "idp" {
		t.Errorf("audit %+v", evs)
	}

	// A test token never acts as an administrator: one for ops is
	// refused (IRI_ADMINS accounts are privileged for test keys).
	priv, err := testtoken.GenerateKey("ES256")
	if err != nil {
		t.Fatal(err)
	}
	exp := time.Now().Add(5 * time.Minute)
	if _, err := a.chain.InstallTemporaryKey(context.Background(), "idp", priv.Public(), exp, "ops-sub", "test"); err != nil {
		t.Fatal(err)
	}
	testTok, err := testtoken.Mint(priv, testtoken.Claims{Issuer: a.iss.URL(), Subject: "ops-sub", Audience: []string{"https://iri.example.org"}, Expires: exp}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := a.do("PUT", mode, testTok, `{"mode":"normal"}`); code != http.StatusUnauthorized {
		t.Errorf("a test token for ops: %d, want 401", code)
	}

	// A restarted server (a new build over the same store) starts in the
	// stored mode.
	b := newAdminServer(t, db)
	if code, m := b.do("GET", admin.ServicePath, "", ""); code != http.StatusOK || m["mode"] != "read-only" {
		t.Fatalf("after a restart: %d %v", code, m)
	}

	// A change the CLI makes reaches the running server within the
	// mode's TTL.
	st := memoryStoreOn(t, db)
	t.Setenv("_CONDOR_IRI_STATE_DIR", t.TempDir()) // ids.json
	conf := exampleConfig(t)
	if code, _, errs := runCmd("mode", "normal", "-config", conf); code != 0 {
		t.Fatalf("mode normal: %d %s", code, errs)
	}
	if ss, _ := st.ServiceState(context.Background()); ss.Mode.Mode != store.ModeNormal {
		t.Fatalf("the CLI stored %+v", ss.Mode)
	}
	deadline := time.Now().Add(admin.DefaultModeTTL + 10*time.Second)
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		_, m := b.do("GET", admin.ServicePath, "", "")
		if m["mode"] == "normal" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the server still reports %v", m)
		}
		<-tick.C
	}
}

// memoryStoreOn points the CLI at db, as memoryStore does at a new one.
func memoryStoreOn(t *testing.T, db *store.Memory) *store.Store {
	t.Helper()
	st := store.New(db)
	old := openStore
	openStore = func(*config.Config) (*store.Store, error) { return st, nil }
	t.Cleanup(func() { openStore = old })
	reports(t)
	return st
}

// TestAdminSymmetry: every admin operation has a REST endpoint in the
// served document, a CLI command, and a control in the web interface,
// and web/lib/adminOps.ts lists exactly the registry's operations.
func TestAdminSymmetry(t *testing.T) {
	a := newAdminServer(t, store.NewMemory())
	code, doc := a.do("GET", "/openapi.json", "", "")
	if code != http.StatusOK {
		t.Fatalf("openapi.json: %d", code)
	}
	paths := doc["paths"].(map[string]any)

	webOps := readWebOps(t)
	controls := webControls(t)
	checks := 0
	for _, op := range admin.Operations {
		// REST: the endpoint is in the served document under its id.
		item, _ := paths[op.Path].(map[string]any)
		served, _ := item[strings.ToLower(op.Method)].(map[string]any)
		if served == nil || served["operationId"] != op.ID {
			t.Errorf("%s: %s %s is not in /openapi.json as %s", op.Name, op.Method, op.Path, op.ID)
		}
		// CLI: the command parses its own flags (-h prints them).
		args := make([]string, 0, len(op.CLI)+1)
		for _, w := range op.CLI {
			args = append(args, strings.Split(w, "|")[0])
		}
		code, _, errs := runCmd(append(args, "-h")...)
		if code != 2 || !strings.Contains(errs, "-config") {
			t.Errorf("%s: htcondor-iri %s -h: %d %q", op.Name, strings.Join(args, " "), code, errs)
		}
		// Web: the operation list the pages call, and a control.
		if w, ok := webOps[op.Name]; !ok || w != op.Method+" "+op.Path {
			t.Errorf("%s: web/lib/adminOps.ts has %q, want %q", op.Name, w, op.Method+" "+op.Path)
		}
		if !controls[op.Name] {
			t.Errorf("%s: no web control carries data-admin-op=%q", op.Name, op.Name)
		}
		checks += 4
	}
	if len(webOps) != len(admin.Operations) {
		t.Errorf("web/lib/adminOps.ts lists %d operations, the registry %d", len(webOps), len(admin.Operations))
	}
	if checks != 4*len(admin.Operations) || len(admin.Operations) < 7 {
		t.Fatalf("%d checks", checks)
	}
	t.Logf("%d operations checked on 3 surfaces", len(admin.Operations))
}

// readWebOps parses web/lib/adminOps.ts: entries of the form
// { name: 'x', method: 'PUT', path: '/api/...' }.
func readWebOps(t *testing.T) map[string]string {
	t.Helper()
	b, err := os.ReadFile("../../web/lib/adminOps.ts")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`name:\s*'([^']+)',\s*method:\s*'([A-Z]+)',\s*path:\s*'([^']+)'`)
	out := map[string]string{}
	for _, m := range re.FindAllStringSubmatch(string(b), -1) {
		out[m[1]] = m[2] + " " + m[3]
	}
	return out
}

// webControls finds the data-admin-op attributes in the pages' sources.
func webControls(t *testing.T) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	re := regexp.MustCompile(`data-admin-op="([^"]+)"`)
	for _, dir := range []string{"../../web/app", "../../web/components"} {
		err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".tsx") {
				return err
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			for _, m := range re.FindAllStringSubmatch(string(b), -1) {
				out[m[1]] = true
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// TestReconfigKeepsMode: a reconfig that rebuilds the status backend (new
// resources) keeps the mode the running server knows when htcondordb
// cannot be read, and, in memory, keeps the store and takes the new
// resources.
func TestReconfigKeepsMode(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	knobs := params{"IRI_FACILITY_NAME": "Test", "IRI_FACILITY_SHORT_NAME": "test"}
	load := func() *config.Config {
		t.Helper()
		cfg, err := config.FromParams(knobs)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	ctx := context.Background()
	caller := admin.Caller{Surface: admin.SurfaceCLI, User: "root"}

	// htcondordb: the second build cannot read it.
	db := store.NewMemory()
	old := statusStore
	statusStore = func(*conditionalConn) (*store.Store, error) { return store.New(db), nil }
	t.Cleanup(func() { statusStore = old })
	s := &server{rp: &rootParts{conn: &conditionalConn{err: errors.New("no schedd in this test")}}, rec: iriaudit.New(), log: quiet, httpLog: quiet}
	_, first, err := s.build(load(), backends{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.status.admin.SetMode(ctx, caller, admin.ModeInput{Mode: "read-only"}); err != nil {
		t.Fatal(err)
	}
	db.Fail = errors.New("htcondordb is down")
	knobs["IRI_PELICAN_FEDERATION_URL"] = "pelican://federation.example.com"
	_, second, err := s.build(load(), first)
	if err != nil {
		t.Fatal(err)
	}
	if second.status.admin == first.status.admin {
		t.Fatal("new resources did not rebuild the admin operations")
	}
	if second.status.admin.WriteGate(ctx) == nil || second.status.admin.Mode().Mode != "read-only" {
		t.Errorf("the rebuilt server forgot the mode: %+v", second.status.admin.Mode())
	}

	// In memory: the store and its mode carry over; the new resources apply.
	statusStore = old
	db.Fail = nil
	knobs = params{"IRI_FACILITY_NAME": "Test", "IRI_FACILITY_SHORT_NAME": "test", "IRI_STATUS_STORE": "memory"}
	s = &server{rp: &rootParts{conn: &conditionalConn{err: errors.New("no schedd in this test")}}, rec: iriaudit.New(), log: quiet, httpLog: quiet}
	_, m1, err := s.build(load(), backends{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m1.status.admin.SetMode(ctx, caller, admin.ModeInput{Mode: "maintenance"}); err != nil {
		t.Fatal(err)
	}
	knobs["IRI_PELICAN_FEDERATION_URL"] = "pelican://federation.example.com"
	_, m2, err := s.build(load(), m1)
	if err != nil {
		t.Fatal(err)
	}
	if m2.status.store != m1.status.store || m2.status.admin.Mode().Mode != "maintenance" {
		t.Errorf("the memory store or its mode did not carry over: %+v", m2.status.admin.Mode())
	}
	if _, err := m2.status.admin.SetResourceStatus(ctx, caller, config.PelicanResourceName, "down", ""); err != nil {
		t.Errorf("the new resource: %v", err)
	}
}
