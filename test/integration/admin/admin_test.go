//go:build linux || darwin

// Package admin_test runs the admin actions end to end against a personal
// HTCondor (internal/condortest): through the API and the CLI, with the
// mode in htcondordb, seen by a second server process sharing it.
package admin_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htcondor-iri/internal/condortest"
)

func TestMain(m *testing.M) {
	os.Exit(condortest.Run(m, condortest.Options{}))
}

const (
	servicePath = "/x-htcondor/service"
	modePath    = "/x-htcondor/admin/mode"
)

// do calls the API and fails t on a transport error.
func do(ctx context.Context, t *testing.T, c *condortest.Client, method, path string, body any) *condortest.Response {
	t.Helper()
	r, err := c.Do(ctx, method, path, body, nil)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return r
}

func hello(env *condortest.Env, user string) map[string]any {
	return map[string]any{
		"name": "admin-tier1", "executable": "/bin/sh", "arguments": []string{"-c", "true"}, "directory": env.Home(user),
		"resources":  map[string]any{"node_count": 1, "process_count": 1, "memory": 64 << 20},
		"attributes": map[string]any{"duration": 60},
	}
}

// TestAdminThroughAPI: an administrator (alice) puts the service in
// read-only mode through the API; bob's changes are refused with 503 and
// Retry-After while his reads work; incidents, events and overrides
// reach the status group; a non-admin gets 403.
func TestAdminThroughAPI(t *testing.T) {
	env := condortest.Get(t)
	ctx := t.Context()
	checks := condortest.NewChecks(t)
	alice, bob, anon := env.Client("alice"), env.Client("bob"), env.Client("")
	home := env.Filesystems["home"]

	checks.Check("public read", do(ctx, t, anon, "GET", servicePath, nil).JSON()["mode"] == "normal", "the service starts normal")
	checks.Check("no token", do(ctx, t, anon, "PUT", modePath, map[string]any{"mode": "read-only"}).Status == 401, "")
	checks.Check("non-admin", do(ctx, t, bob, "PUT", modePath, map[string]any{"mode": "read-only"}).Status == 403, "bob is not in IRI_ADMINS")

	until := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	r := do(ctx, t, alice, "PUT", modePath, map[string]any{"mode": "read-only", "message": "tier-1 test", "until": until})
	if !checks.Check("set read-only", r.Status == 200 && r.JSON()["mode"] == "read-only", "%d %s", r.Status, r.Body) {
		t.FailNow()
	}
	defer func() {
		_ = do(context.Background(), t, alice, "PUT", modePath, map[string]any{"mode": "normal"})
	}()

	// Changes are refused, reads served.
	r = do(ctx, t, bob, "POST", "/compute/job/"+env.ComputeID, hello(env, "bob"))
	secs, _ := strconv.Atoi(r.Header.Get("Retry-After"))
	checks.Check("submit refused", r.Status == 503 && secs > 3500 && secs <= 3600 && strings.Contains(string(r.Body), "read-only: tier-1 test"),
		"%d Retry-After %q %s", r.Status, r.Header.Get("Retry-After"), r.Body)
	r = do(ctx, t, bob, "POST", "/filesystem/mkdir/"+home, map[string]any{"path": filepath.Join(env.Home("bob"), "admin-tier1")})
	checks.Check("mkdir refused", r.Status == 503, "%d %s", r.Status, r.Body)
	r = do(ctx, t, bob, "GET", "/account/whoami", nil)
	checks.Check("whoami served", r.Status == 200, "%d %s", r.Status, r.Body)
	r = do(ctx, t, bob, "POST", "/filesystem/ls/"+home, map[string]any{"path": env.Home("bob")})
	checks.Check("ls served", r.Status == 200, "%d %s", r.Status, r.Body)
	if r.Status == 200 {
		if id := condortest.Str(r.JSON(), "task_id"); id != "" {
			_, err := bob.WaitTask(ctx, id, 2*time.Minute)
			checks.Check("ls task ends", err == nil, "%v", err)
		}
	}

	// Resume: bob's submit is accepted again.
	r = do(ctx, t, alice, "PUT", modePath, map[string]any{"mode": "normal"})
	checks.Check("resume", r.Status == 200 && r.JSON()["mode"] == "normal", "%d %s", r.Status, r.Body)
	r = do(ctx, t, bob, "POST", "/compute/job/"+env.ComputeID, hello(env, "bob"))
	checks.Check("submit after resume", r.Status == 200, "%d %s", r.Status, r.Body)
	if id := condortest.Str(r.JSON(), "id"); id != "" {
		_, err := bob.WaitJob(ctx, env.ComputeID, id, 4*time.Minute)
		checks.Check("job ends", err == nil, "%v", err)
	}

	// An incident, an event and an override reach the public status group.
	r = do(ctx, t, alice, "POST", "/x-htcondor/admin/incidents", map[string]any{"name": "Tier-1 outage", "resources": []string{"pool"}, "status": "down"})
	inc := condortest.Str(r.JSON(), "id")
	checks.Check("open incident", r.Status == 201 && inc != "", "%d %s", r.Status, r.Body)
	r = do(ctx, t, anon, "GET", "/status/incidents/"+inc, nil)
	checks.Check("incident public", r.Status == 200 && r.JSON()["name"] == "Tier-1 outage", "%d %s", r.Status, r.Body)
	r = do(ctx, t, anon, "GET", "/status/resources/"+env.ComputeID, nil)
	checks.Check("resource down", r.JSON()["current_status"] == "down", "%s", r.Body)
	r = do(ctx, t, alice, "POST", "/x-htcondor/admin/events", map[string]any{"resource": "pool", "status": "degraded", "incident_id": inc})
	checks.Check("add event", r.Status == 201, "%d %s", r.Status, r.Body)
	r = do(ctx, t, alice, "POST", "/x-htcondor/admin/incidents/"+inc+"/resolve", map[string]any{})
	checks.Check("resolve", r.Status == 200 && r.JSON()["resolution"] == "completed", "%d %s", r.Status, r.Body)
	r = do(ctx, t, alice, "PUT", "/x-htcondor/admin/resources/"+home+"/status", map[string]any{"status": "degraded", "reason": "tier-1"})
	checks.Check("override", r.Status == 200, "%d %s", r.Status, r.Body)
	r = do(ctx, t, anon, "GET", "/status/resources/"+home, nil)
	checks.Check("override shows", r.JSON()["current_status"] == "degraded", "%s", r.Body)
	r = do(ctx, t, alice, "DELETE", "/x-htcondor/admin/resources/"+home+"/status", nil)
	checks.Check("clear", r.Status == 200, "%d %s", r.Status, r.Body)
	r = do(ctx, t, anon, "GET", "/status/resources/"+home, nil)
	checks.Check("override cleared", r.JSON()["current_status"] == "up", "%s", r.Body)
	r = do(ctx, t, bob, "POST", "/x-htcondor/admin/events", map[string]any{"resource": "pool", "status": "down"})
	checks.Check("non-admin event", r.Status == 403, "%d %s", r.Status, r.Body)
	checks.Done(22)
}

// TestTextRoundTrip: text with line breaks, through the API into
// htcondordb and back out of the status group and the service read,
// comes back with spaces in their place and nothing else changed.
func TestTextRoundTrip(t *testing.T) {
	env := condortest.Get(t)
	ctx := t.Context()
	checks := condortest.NewChecks(t)
	alice, anon := env.Client("alice"), env.Client("")
	text := "first line\nsecond \"line\"\r\n\tMode = \"normal\""
	want := "first line second \"line\"   Mode = \"normal\""

	r := do(ctx, t, alice, "POST", "/x-htcondor/admin/incidents", map[string]any{"name": "Text", "description": text, "resources": []string{"pool"}})
	inc := condortest.Str(r.JSON(), "id")
	checks.Check("open", r.Status == 201 && r.JSON()["description"] == want, "%d %s", r.Status, r.Body)
	r = do(ctx, t, anon, "GET", "/status/incidents/"+inc, nil)
	checks.Check("incident description", r.JSON()["description"] == want, "%s", r.Body)
	r = do(ctx, t, alice, "POST", "/x-htcondor/admin/events", map[string]any{"resource": "pool", "status": "up", "incident_id": inc, "description": text})
	ev := condortest.Str(r.JSON(), "id")
	checks.Check("event", r.Status == 201, "%d %s", r.Status, r.Body)
	r = do(ctx, t, anon, "GET", "/status/events/"+ev, nil)
	checks.Check("event description", r.JSON()["description"] == want, "%s", r.Body)
	r = do(ctx, t, alice, "PUT", "/x-htcondor/admin/resources/pool/status", map[string]any{"status": "degraded", "reason": text})
	checks.Check("override", r.Status == 200, "%d %s", r.Status, r.Body)
	r = do(ctx, t, alice, "PUT", modePath, map[string]any{"mode": "read-only", "message": text})
	checks.Check("mode", r.Status == 200, "%d %s", r.Status, r.Body)
	defer func() {
		_ = do(context.Background(), t, alice, "PUT", modePath, map[string]any{"mode": "normal"})
		_ = do(context.Background(), t, alice, "DELETE", "/x-htcondor/admin/resources/pool/status", nil)
		_ = do(context.Background(), t, alice, "POST", "/x-htcondor/admin/incidents/"+inc+"/resolve", map[string]any{})
	}()
	// Read back from htcondordb, not this process's copy.
	err := condortest.Poll(ctx, 30*time.Second, 200*time.Millisecond, func(context.Context) (bool, error) {
		out, err := cli(env, "mode", "show", "-json")
		return err == nil && strings.Contains(out, "read-only"), err
	})
	out, _ := cli(env, "mode", "show", "-json")
	var shown struct {
		Mode struct {
			Mode    string `json:"mode"`
			Message string `json:"message"`
		} `json:"mode"`
		Overrides []struct {
			Reason string `json:"reason"`
		} `json:"resource_status_overrides"`
	}
	jerr := json.Unmarshal([]byte(out[strings.Index(out, "{"):]), &shown)
	checks.Check("stored mode", err == nil && jerr == nil && shown.Mode.Mode == "read-only" && shown.Mode.Message == want, "%v %v %s", err, jerr, out)
	checks.Check("stored reason", len(shown.Overrides) == 1 && shown.Overrides[0].Reason == want, "%s", out)
	checks.Done(8)
}

// TestAdminThroughCLI: the CLI writes the mode to htcondordb; the running
// server and a second server process sharing htcondordb apply it, a
// second process started while it is set starts in it, and the CLI's
// audit events reach the running server's journal with Via cli.
func TestAdminThroughCLI(t *testing.T) {
	env := condortest.Get(t)
	ctx := t.Context()
	checks := condortest.NewChecks(t)
	second := startServer(t, env)
	anon := env.Client("")

	out, err := cli(env, "mode", "maintenance", "-message", "tier-1 cli", "-until", "+30m")
	if !checks.Check("cli maintenance", err == nil && strings.Contains(out, "incident:"), "%v\n%s", err, out) {
		t.FailNow()
	}
	defer func() { _, _ = cli(env, "mode", "normal") }()
	for name, base := range map[string]string{"server": env.URL, "second server": second.url} {
		err := condortest.Poll(ctx, 30*time.Second, 200*time.Millisecond, func(ctx context.Context) (bool, error) {
			m, err := getJSON(ctx, base+"/api/v2"+servicePath)
			return err == nil && m["mode"] == "maintenance", err
		})
		checks.Check(name+" sees maintenance", err == nil, "%v", err)
	}
	// The second server refuses bob's submit too.
	r, err := second.do(ctx, env.Token(t, "bob"), "POST", "/compute/job/"+env.ComputeID, hello(env, "bob"))
	checks.Check("second server refuses", err == nil && r.StatusCode == 503, "%v %v", r, err)
	// The maintenance incident is public.
	m, _ := getJSON(ctx, env.URL+"/api/v2"+servicePath)
	inc, _ := m["incident_id"].(string)
	ir := do(ctx, t, anon, "GET", "/status/incidents/"+inc, nil)
	checks.Check("maintenance incident", ir.Status == 200 && ir.JSON()["resolution"] == "unresolved", "%d %s", ir.Status, ir.Body)

	// A server started while the mode is set starts in it.
	second.stop(t)
	third := startServer(t, env)
	m, err = getJSON(ctx, third.url+"/api/v2"+servicePath)
	checks.Check("restart keeps the mode", err == nil && m["mode"] == "maintenance", "%v %v", m, err)

	out, err = cli(env, "mode", "normal")
	checks.Check("cli normal", err == nil, "%v\n%s", err, out)
	err = condortest.Poll(ctx, 30*time.Second, 200*time.Millisecond, func(ctx context.Context) (bool, error) {
		m, err := getJSON(ctx, third.url+"/api/v2"+servicePath)
		return err == nil && m["mode"] == "normal", err
	})
	checks.Check("restarted server resumes", err == nil, "%v", err)
	ir = do(ctx, t, anon, "GET", "/status/incidents/"+inc, nil)
	checks.Check("incident resolved", ir.JSON()["resolution"] == "completed", "%s", ir.Body)

	out, err = cli(env, "resource", "status", "pool", "degraded", "-reason", "tier-1 cli")
	checks.Check("cli override", err == nil, "%v\n%s", err, out)
	out, err = cli(env, "resource", "clear", "pool")
	checks.Check("cli clear", err == nil, "%v\n%s", err, out)
	out, err = cli(env, "mode", "normal", "-message", "x")
	checks.Check("cli refusal", err != nil && strings.Contains(out, "message: only read-only and maintenance"), "%v\n%s", err, out)

	// The CLI's events are in the running server's journal, Via cli,
	// with the same type and action the API records.
	var viaCLI []string
	err = condortest.Poll(ctx, 30*time.Second, 200*time.Millisecond, func(context.Context) (bool, error) {
		viaCLI = journalEvents(t, env, "cli")
		return len(viaCLI) >= 5, nil
	})
	checks.Check("journal", err == nil, "events via cli: %q", viaCLI)
	want := []string{"app.iri.mode/set/success", "app.iri.mode/set/success", "app.iri.resource.status/set/success",
		"app.iri.resource.status/clear/success", "app.iri.mode/set/failure"}
	checks.Check("journal events", strings.Join(viaCLI, " ") == strings.Join(want, " "), "got %q, want %q", viaCLI, want)
	checks.Done(14)
}

// cli runs htcondor-iri with args against the environment's configuration
// and returns its combined output.
func cli(env *condortest.Env, args ...string) (string, error) {
	cmd := exec.Command(env.Binary, args...)
	cmd.Env = env.CondorEnv()
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// server is a second htcondor-iri serve on the environment's
// configuration: its own HTTP port, address file and log, no web
// interface and no collector ad.
type server struct {
	url  string
	dir  string
	cmd  *exec.Cmd
	done chan struct{}
}

func startServer(t *testing.T, env *condortest.Env) *server {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	dir := t.TempDir()
	cmd := exec.Command(env.Binary, "serve", "-listen", addr)
	cmd.Env = append(env.CondorEnv(),
		"_CONDOR_IRI_ADDRESS_FILE="+filepath.Join(dir, "address"),
		"_CONDOR_IRI_LOG="+filepath.Join(dir, "IriLog"),
		"_CONDOR_IRI_AUDIT_LOG="+filepath.Join(dir, "IriAuditLog"),
		"_CONDOR_IRI_ADVERTISE=false",
		"_CONDOR_IRI_WEB_ENABLE=false",
		"_CONDOR_IRI_STATE_DIR="+filepath.Join(dir, "state"),
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	s := &server{url: "http://" + addr, dir: dir, cmd: cmd, done: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(s.done) }()
	t.Cleanup(func() { s.stop(t) })
	err = condortest.Poll(t.Context(), 60*time.Second, 200*time.Millisecond, func(ctx context.Context) (bool, error) {
		select {
		case <-s.done:
			return false, fmt.Errorf("exited: %s", stderr.String())
		default:
		}
		_, err := getJSON(ctx, s.url+"/api/v2/facility")
		return err == nil, err
	})
	if err != nil {
		log, _ := os.ReadFile(filepath.Join(dir, "IriLog"))
		t.Fatalf("second server: %v\n%s", err, log)
	}
	return s
}

func (s *server) stop(t *testing.T) {
	select {
	case <-s.done:
		return
	default:
	}
	_ = s.cmd.Process.Signal(os.Interrupt)
	select {
	case <-s.done:
	case <-time.After(30 * time.Second):
		_ = s.cmd.Process.Kill()
		<-s.done
		t.Error("the second server did not stop on SIGINT")
	}
}

func (s *server) do(ctx context.Context, token, method, path string, body any) (*http.Response, error) {
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, method, s.url+"/api/v2"+path, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp, nil
}

func getJSON(ctx context.Context, url string) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	var m map[string]any
	return m, json.NewDecoder(resp.Body).Decode(&m)
}

// journalEvents are the admin events in the running server's audit
// journal recorded with Via = via, as "type/action/outcome".
func journalEvents(t *testing.T, env *condortest.Env, via string) []string {
	t.Helper()
	paths, _ := filepath.Glob(filepath.Join(env.Dir, "log", "*Audit*"))
	return journalIn(paths, via)
}

// journalIn is journalEvents over the journals at paths.
func journalIn(paths []string, via string) []string {
	var out []string
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			ad, err := audit.ParseLine(sc.Bytes())
			if err != nil {
				continue
			}
			typ, _ := ad.EvaluateAttrString("Type")
			if !strings.HasPrefix(typ, "app.iri.mode") && !strings.HasPrefix(typ, "app.iri.resource") {
				continue
			}
			if v := detail(ad, "Via"); v != via {
				continue
			}
			action := detail(ad, "Action")
			outcome, _ := ad.EvaluateAttrString("Outcome")
			out = append(out, typ+"/"+action+"/"+outcome)
		}
		_ = f.Close()
	}
	return out
}

// detail is the string value of Details.<name> in a journal event.
func detail(ad *classad.ClassAd, name string) string {
	d, err := ad.EvaluateAttr("Details").ClassAdValue()
	if err != nil {
		return ""
	}
	s, _ := d.EvaluateAttrString(name)
	return s
}

// TestExpiryAcrossServers: a maintenance mode with an until-time ends then
// in both servers sharing htcondordb; one of them stores the end, resolves
// the incident and records one expire event.
func TestExpiryAcrossServers(t *testing.T) {
	env := condortest.Get(t)
	ctx := t.Context()
	checks := condortest.NewChecks(t)
	second := startServer(t, env)
	alice, anon := env.Client("alice"), env.Client("")
	until := time.Now().Add(6 * time.Second).UTC().Truncate(time.Second).Add(time.Second)
	r := do(ctx, t, alice, "PUT", modePath, map[string]any{"mode": "maintenance", "message": "short", "until": until.Format(time.RFC3339)})
	inc := condortest.Str(r.JSON(), "incident_id")
	if !checks.Check("maintenance", r.Status == 200 && inc != "", "%d %s", r.Status, r.Body) {
		t.FailNow()
	}
	err := condortest.Poll(ctx, 30*time.Second, 200*time.Millisecond, func(ctx context.Context) (bool, error) {
		m, err := getJSON(ctx, second.url+"/api/v2"+servicePath)
		return err == nil && m["mode"] == "maintenance", err
	})
	checks.Check("second server in maintenance", err == nil, "%v", err)
	resp, err := second.do(ctx, env.Token(t, "bob"), "POST", "/compute/job/"+env.ComputeID, hello(env, "bob"))
	secs := 0
	if err == nil {
		secs, _ = strconv.Atoi(resp.Header.Get("Retry-After"))
	}
	checks.Check("Retry-After counts down", err == nil && resp.StatusCode == 503 && secs >= 1 && secs <= 7, "%v %v", resp, err)
	// Both apply the until-time and one stores it.
	for name, base := range map[string]string{"server": env.URL, "second server": second.url} {
		err := condortest.Poll(ctx, 60*time.Second, 200*time.Millisecond, func(ctx context.Context) (bool, error) {
			m, err := getJSON(ctx, base+"/api/v2"+servicePath)
			return err == nil && m["mode"] == "normal", err
		})
		checks.Check(name+" normal at the until-time", err == nil, "%v", err)
	}
	err = condortest.Poll(ctx, 60*time.Second, 300*time.Millisecond, func(ctx context.Context) (bool, error) {
		_, _ = getJSON(ctx, env.URL+"/api/v2"+servicePath)
		_, _ = getJSON(ctx, second.url+"/api/v2"+servicePath)
		ir := do(ctx, t, anon, "GET", "/status/incidents/"+inc, nil)
		return ir.JSON()["resolution"] == "completed", nil
	})
	checks.Check("incident resolved", err == nil, "%v", err)
	ir := do(ctx, t, anon, "GET", "/status/incidents/"+inc, nil)
	end, _ := time.Parse(time.RFC3339, condortest.Str(ir.JSON(), "end"))
	checks.Check("resolved at the until-time", end.Equal(until), "end %v, until %v", end, until)
	out, err := cli(env, "mode", "show", "-json")
	checks.Check("stored normal", err == nil && strings.Contains(out, `"set_by": "htcondor-iri (until-time reached)"`), "%v %s", err, out)
	var expires []string
	paths, _ := filepath.Glob(filepath.Join(env.Dir, "log", "*Audit*"))
	paths = append(paths, filepath.Join(second.dir, "IriAuditLog"))
	err = condortest.Poll(ctx, 30*time.Second, 300*time.Millisecond, func(context.Context) (bool, error) {
		expires = nil
		for _, e := range journalIn(paths, "system") {
			if strings.Contains(e, "/expire/") {
				expires = append(expires, e)
			}
		}
		return len(expires) >= 1, nil
	})
	checks.Check("one expire event", err == nil && len(expires) == 1 && expires[0] == "app.iri.mode/expire/success", "%q", expires)
	checks.Done(9)
}
