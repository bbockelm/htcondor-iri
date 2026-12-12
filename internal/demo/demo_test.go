//go:build linux || darwin

package demo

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
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/internal/demo/idp"
)

// TestDemo runs `htcondor-iri demo -seed` against the HTCondor on PATH:
// a token for alice from the demo's provider, a job through the API that
// completes with Owner alice, a filesystem task, bob kept out, a restart
// after SIGKILL that keeps the history, and a SIGTERM that leaves no
// process behind. With IRI_DEMO_BROWSER=1 it also runs the Playwright
// login test, web/e2e/demo.spec.ts, against it.
//
// IRI_DEMO_BINARY (else IRI_TEST_BINARY) and IRI_DEMO_HTCONDORDB (else
// IRI_TEST_HTCONDORDB) name the binaries; otherwise the test builds
// htcondor-iri and takes htcondordb from PATH, else builds it. With
// IRI_REQUIRE_CONDOR=1 a missing condor_master fails the test.
func TestDemo(t *testing.T) {
	if testing.Short() {
		t.Skip("-short")
	}
	if _, err := exec.LookPath("condor_master"); err != nil {
		if os.Getenv("IRI_REQUIRE_CONDOR") == "1" {
			t.Fatal("IRI_REQUIRE_CONDOR=1 and condor_master is not on PATH")
		}
		t.Skip("condor_master is not on PATH")
	}
	checks := 0
	check := func(ok bool, format string, args ...any) {
		t.Helper()
		checks++
		if !ok {
			t.Fatalf(format, args...)
		}
	}
	bin := demoBinary(t)
	db := htcondordbBinary(t)
	dir := t.TempDir()
	port := testPort(t)
	base := "http://localhost:" + strconv.Itoa(port)

	d := startDemo(t, bin, "-dir", dir, "-port", strconv.Itoa(port), "-htcondordb", db, "-seed")
	check(strings.Contains(d.output(), "Seeded 3 jobs and 3 tasks for each of 2 users"), "no seeding in the output:\n%s", d.output())

	alice, bob := demoToken(t, bin, dir, "alice"), demoToken(t, bin, dir, "bob")
	_, err := exec.Command(bin, "demo", "token", "-dir", dir, "-user", "mallory").Output()
	check(err != nil, "a token for a user not in the demo")
	c := &client{base: base, http: &http.Client{Timeout: 30 * time.Second}, token: func(u string) (string, error) {
		return map[string]string{"alice": alice, "bob": bob}[u], nil
	}}
	ctx := context.Background()

	var who struct {
		Username   string            `json:"username"`
		Attributes map[string]string `json:"attributes"`
	}
	_, err = c.callJSON(ctx, "alice", http.MethodGet, "/account/whoami", nil, &who)
	check(err == nil && who.Username == "alice" && who.Attributes["subject"] == idp.Subject("alice"), "whoami: %+v %v", who, err)

	var info Info
	check(readyOnce(ctx, c, "alice", &info) == nil, "the demo is not ready after its banner")
	home := filepath.Join(dir, "fs", "home", "alice")
	var job struct {
		ID string `json:"id"`
	}
	_, err = c.callJSON(ctx, "alice", http.MethodPost, "/compute/job/"+info.ComputeID, map[string]any{
		"name": "demo-test", "executable": "/bin/sh", "arguments": []string{"-c", "echo demo-test-output"},
		"directory": home, "stdout_path": "demo-test.out",
		"resources": map[string]any{"exclusive_node_use": false},
	}, &job)
	check(err == nil && job.ID != "", "submit: %+v %v", job, err)
	state := waitJob(t, c, info.ComputeID, job.ID)
	check(state == "completed", "job %s ended %s", job.ID, state)
	out, _ := os.ReadFile(filepath.Join(home, "demo-test.out"))
	check(strings.TrimSpace(string(out)) == "demo-test-output", "job output %q", out)
	// The schedd saw alice, not the account the demo runs as.
	cluster, _, _ := strings.Cut(job.ID, ".")
	owner := condorAttr(t, dir, cluster, "Owner")
	check(owner == "alice", "job %s Owner = %q, want alice", job.ID, owner)
	code, _, _ := c.call(ctx, "bob", http.MethodGet, "/compute/status/"+info.ComputeID+"/"+job.ID, nil, nil)
	check(code == http.StatusNotFound, "bob reading alice's job: %d", code)

	var task struct {
		TaskID string `json:"task_id"`
	}
	_, err = c.callJSON(ctx, "alice", http.MethodPost, "/filesystem/ls/"+info.Filesystems["home"], map[string]any{"path": home}, &task)
	check(err == nil && task.TaskID != "", "ls: %+v %v", task, err)
	result := waitTask(t, c, task.TaskID)
	check(strings.Contains(result, "demo-test.out"), "ls result: %s", result)
	taskCluster, _, _ := strings.Cut(task.TaskID, ".")
	owner = condorAttr(t, dir, taskCluster, "Owner")
	check(owner == "alice", "task %s Owner = %q, want alice", task.TaskID, owner)

	if os.Getenv("IRI_DEMO_BROWSER") == "1" {
		pw, err := os.ReadFile(filepath.Join(dir, "idp", "password"))
		check(err == nil, "password: %v", err)
		runPlaywright(t, base, strings.TrimSpace(string(pw)))
		checks++
	} else {
		t.Log("IRI_DEMO_BROWSER is not 1: the browser login test did not run")
	}

	// SIGKILL: the next start in the same directory stops whatever the
	// killed demo left, and keeps the job history.
	d.kill()
	d = startDemo(t, bin, "-dir", dir, "-htcondordb", db)
	check(strings.Contains(d.output(), "http://localhost:"+strconv.Itoa(port)+"/"), "the restart did not keep port %d:\n%s", port, d.output())
	alice = demoToken(t, bin, dir, "alice")
	var hist []struct {
		ID string `json:"id"`
	}
	_, err = c.callJSON(ctx, "alice", http.MethodPost, "/compute/status/"+info.ComputeID+"?historical=true", map[string]any{}, &hist)
	found := false
	for _, j := range hist {
		found = found || j.ID == job.ID
	}
	check(err == nil && found, "job %s is not in alice's history after the restart: %+v %v", job.ID, hist, err)

	pids := append(startedPids(dir), d.masterPid(t))
	check(len(pids) >= 7, "MasterLog names %d daemons, want at least 6 and the master", len(pids)-1)
	d.stop(t)
	for _, pid := range pids {
		check(!alive(pid), "process %d is still running after the demo stopped", pid)
	}
	_, err = net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
	check(err != nil, "port %d still answers", port)
	want := 16 + len(pids)
	if os.Getenv("IRI_DEMO_BROWSER") == "1" {
		want += 2
	}
	if checks != want {
		t.Fatalf("made %d checks, want %d", checks, want)
	}
	t.Logf("%d checks passed", checks)
}

// demo is a running `htcondor-iri demo`.
type demo struct {
	cmd  *exec.Cmd
	dir  string
	mu   sync.Mutex
	out  bytes.Buffer
	done chan struct{}
}

func (d *demo) output() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.out.String()
}

// startDemo starts the demo and returns once it prints that it is ready.
func startDemo(t *testing.T, bin string, args ...string) *demo {
	t.Helper()
	d := &demo{done: make(chan struct{})}
	for i, a := range args {
		if a == "-dir" {
			d.dir = args[i+1]
		}
	}
	d.cmd = exec.Command(bin, append([]string{"demo"}, args...)...)
	pr, pw := io.Pipe()
	d.cmd.Stdout, d.cmd.Stderr = pw, pw
	if err := d.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(pr)
		signalled := false
		for sc.Scan() {
			d.mu.Lock()
			d.out.WriteString(sc.Text() + "\n")
			d.mu.Unlock()
			if !signalled && strings.Contains(sc.Text(), "htcondor-iri demo is ready.") {
				signalled = true
				close(ready)
			}
		}
	}()
	go func() {
		_ = d.cmd.Wait()
		_ = pw.Close()
		close(d.done)
	}()
	t.Cleanup(func() {
		select {
		case <-d.done:
		default:
			_ = d.cmd.Process.Signal(syscall.SIGTERM)
			<-d.done
		}
	})
	select {
	case <-ready:
	case <-d.done:
		t.Fatalf("the demo exited before it was ready:\n%s", d.output())
	case <-time.After(4 * time.Minute):
		t.Fatalf("the demo was not ready after 4 minutes:\n%s", d.output())
	}
	// The banner follows the line; let it finish.
	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(d.output(), "Stop with Ctrl-C.") && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	return d
}

func (d *demo) kill() {
	_ = d.cmd.Process.Kill()
	<-d.done
}

func (d *demo) stop(t *testing.T) {
	t.Helper()
	_ = d.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-d.done:
	case <-time.After(2 * time.Minute):
		t.Fatalf("the demo did not stop within 2 minutes of SIGTERM:\n%s", d.output())
	}
	if code := d.cmd.ProcessState.ExitCode(); code != 0 {
		t.Fatalf("the demo exited %d:\n%s", code, d.output())
	}
}

func (d *demo) masterPid(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile(pidFile(d.dir))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

func demoToken(t *testing.T, bin, dir, user string) string {
	t.Helper()
	out, err := exec.Command(bin, "demo", "token", "-dir", dir, "-user", user).Output()
	if err != nil {
		t.Fatalf("demo token -user %s: %v", user, err)
	}
	return strings.TrimSpace(string(out))
}

func waitJob(t *testing.T, c *client, rid, id string) string {
	t.Helper()
	var st struct {
		Status struct {
			State string `json:"state"`
		} `json:"status"`
	}
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		if _, err := c.callJSON(context.Background(), "alice", http.MethodGet, "/compute/status/"+rid+"/"+id, nil, &st); err != nil {
			continue
		}
		switch st.Status.State {
		case "completed", "failed", "canceled":
			return st.Status.State
		}
	}
	t.Fatalf("job %s still %q after 2 minutes", id, st.Status.State)
	return ""
}

// waitTask returns the task's result once it has completed.
func waitTask(t *testing.T, c *client, id string) string {
	t.Helper()
	var tk struct {
		Status string          `json:"status"`
		Result json.RawMessage `json:"result"`
	}
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if _, err := c.callJSON(context.Background(), "alice", http.MethodGet, "/task/"+id, nil, &tk); err != nil {
			continue
		}
		switch tk.Status {
		case "completed":
			return string(tk.Result)
		case "failed", "canceled":
			t.Fatalf("task %s %s: %s", id, tk.Status, tk.Result)
		}
	}
	t.Fatalf("task %s still %q after 2 minutes", id, tk.Status)
	return ""
}

// condorAttr reads one attribute of a cluster's first job from the
// demo's queue, else its history.
func condorAttr(t *testing.T, dir, cluster, attr string) string {
	t.Helper()
	for _, tool := range [][]string{{"condor_q", cluster, "-af", attr}, {"condor_history", cluster, "-af", attr, "-limit", "1"}} {
		cmd := exec.Command(tool[0], tool[1:]...)
		cmd.Env, _ = conditionEnv(os.Environ(), filepath.Join(dir, "condor_config"))
		out, err := cmd.Output()
		if s := strings.TrimSpace(string(out)); err == nil && s != "" {
			return s
		}
	}
	return ""
}

func testPort(t *testing.T) int {
	t.Helper()
	p, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// repoRoot is the module's root directory.
func repoRoot(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Dir(strings.TrimSpace(string(out)))
}

func demoBinary(t *testing.T) string {
	t.Helper()
	for _, v := range []string{"IRI_DEMO_BINARY", "IRI_TEST_BINARY"} {
		if p := os.Getenv(v); p != "" {
			return p
		}
	}
	out := filepath.Join(t.TempDir(), "htcondor-iri")
	cmd := exec.Command("go", "build", "-o", out, "./cmd/htcondor-iri")
	cmd.Dir = repoRoot(t)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building htcondor-iri: %v\n%s", err, b)
	}
	return out
}

// htcondordbBinary is IRI_DEMO_HTCONDORDB, else IRI_TEST_HTCONDORDB, else
// htcondordb on PATH, else one built at the version test/deps pins.
func htcondordbBinary(t *testing.T) string {
	t.Helper()
	for _, v := range []string{"IRI_DEMO_HTCONDORDB", "IRI_TEST_HTCONDORDB"} {
		if p := os.Getenv(v); p != "" {
			return p
		}
	}
	if p, err := exec.LookPath("htcondordb"); err == nil {
		return p
	}
	out := filepath.Join(t.TempDir(), "htcondordb")
	cmd := exec.Command("go", "build", "-o", out, "github.com/htcondor/htcondordb/cmd/htcondordb")
	cmd.Dir = filepath.Join(repoRoot(t), "test", "deps")
	cmd.Env = append(os.Environ(), "GOWORK=off")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building htcondordb: %v\n%s", err, b)
	}
	return out
}

// runPlaywright runs web/e2e/demo.spec.ts against the demo at base, in
// the browsers IRI_DEMO_BROWSERS names (default chromium,webkit), and
// requires every one of its tests to pass in each.
func runPlaywright(t *testing.T, base, password string) {
	t.Helper()
	web := filepath.Join(repoRoot(t), "web")
	if _, err := os.Stat(filepath.Join(web, "node_modules", "@playwright", "test")); err != nil {
		t.Fatalf("IRI_DEMO_BROWSER=1 but web/node_modules has no Playwright (make web-install): %v", err)
	}
	browsers := os.Getenv("IRI_DEMO_BROWSERS")
	if browsers == "" {
		browsers = "chromium,webkit"
	}
	cmd := exec.Command("npx", "playwright", "test", "e2e/demo.spec.ts", "--reporter=line")
	cmd.Dir = web
	cmd.Env = append(os.Environ(), "BASE_URL="+base, "DEMO_PASSWORD="+password, "DEMO_USER=bob", "DEMO_ADMIN=alice",
		"PLAYWRIGHT_BROWSERS="+browsers)
	out, err := cmd.CombinedOutput()
	t.Logf("playwright:\n%s", out)
	if err != nil {
		t.Fatalf("playwright: %v", err)
	}
	// demo.spec.ts's tests, in each browser.
	const specTests = 7
	want := fmt.Sprintf("%d passed", specTests*len(strings.Split(browsers, ",")))
	if !strings.Contains(string(out), want) {
		t.Fatalf("playwright did not report %s (%s)", want, browsers)
	}
}
