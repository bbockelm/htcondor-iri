//go:build iriintegration

// Package tasks_test drives filesystem tasks end to end: htcondor-iri serve
// co-located on the `ap` environment's AP, every operation over HTTP as
// alice, each one a local-universe job run as alice by the schedd. Run it
// with run.sh, which brings the environment up and sets:
//
//	IRI_BASE_URL    the server, without /api/v2
//	IRI_ISSUER_URL  the test issuer (POST /test/mint)
//	IRI_CONTAINER   the AP container, for docker exec
//	IRI_RESULTS     optional: where to write the latency numbers as JSON
package tasks_test

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strings"
	"testing"
	"time"
)

type client struct {
	t      *testing.T
	base   string
	tokens map[string]string
	fsID   string
	ctr    string
}

func env(t *testing.T, k string) string {
	t.Helper()
	v := os.Getenv(k)
	if v == "" {
		t.Fatalf("%s is not set: run test/integration/tasks/run.sh", k)
	}
	return v
}

func newClient(t *testing.T) *client {
	c := &client{t: t, base: strings.TrimRight(env(t, "IRI_BASE_URL"), "/") + "/api/v2", ctr: env(t, "IRI_CONTAINER"), tokens: map[string]string{}}
	issuer := env(t, "IRI_ISSUER_URL")
	for _, u := range []string{"alice", "bob"} {
		body, _ := json.Marshal(map[string]any{"sub": u, "aud": []string{"https://iri.test"}, "lifetime_seconds": 7200})
		resp, err := http.Post(issuer+"/test/mint", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		tok, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("mint %s: %d %s", u, resp.StatusCode, tok)
		}
		c.tokens[u] = strings.TrimSpace(string(tok))
	}
	var res []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if code := c.json("alice", http.MethodPost, "/filesystem/resources", nil, &res); code != 200 {
		t.Fatalf("getFilesystemResources: %d", code)
	}
	for _, r := range res {
		if r.Name == "home" {
			c.fsID = r.ID
		}
	}
	if c.fsID == "" {
		t.Fatalf("no filesystem resource named home in %+v", res)
	}
	return c
}

// do sends one request and returns the status and body.
func (c *client) do(user, method, path, contentType string, body []byte) (int, []byte) {
	c.t.Helper()
	req, err := http.NewRequest(method, c.base+path, bytes.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.tokens[user])
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

func (c *client) json(user, method, path string, in, out any) int {
	c.t.Helper()
	var body []byte
	ct := ""
	if in != nil {
		body, _ = json.Marshal(in)
		ct = "application/json"
	}
	code, data := c.do(user, method, path, ct, body)
	if out != nil && code/100 == 2 {
		if err := json.Unmarshal(data, out); err != nil {
			c.t.Fatalf("%s %s: %v: %s", method, path, err, data)
		}
	}
	return code
}

type task struct {
	ID      string         `json:"id"`
	Status  string         `json:"status"`
	Result  map[string]any `json:"result"`
	Command struct {
		Command string         `json:"command"`
		Args    map[string]any `json:"args"`
	} `json:"command"`
}

func (t task) output() any { return t.Result["output"] }

// submit starts op and returns the task id.
func (c *client) submit(op string, body any) string {
	c.t.Helper()
	var sub struct {
		TaskID  string `json:"task_id"`
		TaskURI string `json:"task_uri"`
	}
	code := c.json("alice", http.MethodPost, "/filesystem/"+op+"/"+c.fsID, body, &sub)
	if code/100 != 2 || sub.TaskID == "" || !strings.HasSuffix(sub.TaskURI, "/task/"+sub.TaskID) {
		c.t.Fatalf("%s: %d %+v", op, code, sub)
	}
	return sub.TaskID
}

func (c *client) upload(path string, content []byte) string {
	c.t.Helper()
	var mp bytes.Buffer
	w := multipart.NewWriter(&mp)
	fw, _ := w.CreateFormFile("file", "upload.bin")
	_, _ = fw.Write(content)
	_ = w.Close()
	code, data := c.do("alice", http.MethodPost, "/filesystem/upload/"+c.fsID+"?path="+url.QueryEscape(path), w.FormDataContentType(), mp.Bytes())
	var sub struct {
		TaskID string `json:"task_id"`
	}
	if code != 200 || json.Unmarshal(data, &sub) != nil || sub.TaskID == "" {
		c.t.Fatalf("upload: %d %s", code, data)
	}
	return sub.TaskID
}

func (c *client) get(user, id string) (int, task) {
	c.t.Helper()
	var tk task
	code := c.json(user, http.MethodGet, "/task/"+url.PathEscape(id), nil, &tk)
	return code, tk
}

// wait polls the task every 20 ms until it is terminal, with a deadline.
func (c *client) wait(id string) (task, time.Duration) {
	c.t.Helper()
	start := time.Now()
	deadline := start.Add(90 * time.Second)
	for {
		code, tk := c.get("alice", id)
		if code != 200 {
			c.t.Fatalf("getTask %s: %d", id, code)
		}
		switch tk.Status {
		case "completed", "failed", "canceled":
			return tk, time.Since(start)
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("task %s still %s after 90s", id, tk.Status)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// run submits op, waits, and returns the finished task.
func (c *client) run(op string, body any) task {
	c.t.Helper()
	tk, _ := c.wait(c.submit(op, body))
	return tk
}

func (c *client) exec(args ...string) string {
	c.t.Helper()
	out, err := exec.Command("docker", append([]string{"exec", c.ctr}, args...)...).CombinedOutput()
	if err != nil {
		c.t.Fatalf("docker exec %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func TestTasksEndToEnd(t *testing.T) {
	c := newClient(t)
	dir := "/home/alice/iri-it-" + randHex(4)
	ids := map[string]string{}
	note := func(op, id string) {
		if prev, ok := ids[id]; ok {
			t.Fatalf("task id %s answered both %s and %s", id, prev, op)
		}
		ids[id] = op
	}
	expectOK := func(op string, body any, check func(task) bool) task {
		t.Helper()
		id := c.submit(op, body)
		note(op, id)
		tk, _ := c.wait(id)
		if tk.Status != "completed" || !check(tk) {
			t.Errorf("%s: %s %v", op, tk.Status, tk.Result)
		}
		if tk.Command.Command != op {
			t.Errorf("%s: command %+v", op, tk.Command)
		}
		return tk
	}
	isFile := func(name, typ string) func(task) bool {
		return func(tk task) bool {
			m, _ := tk.output().(map[string]any)
			return m["name"] == name && m["type"] == typ && m["user"] == "alice"
		}
	}
	content := []byte("hello from the iri integration test\nsecond line\n\x00\xff binary tail")

	// Every operation but chown, as alice.
	mkdir := expectOK("mkdir", map[string]any{"path": dir + "/sub", "parent": true}, isFile("sub", "directory"))
	upID := c.upload(dir+"/hello.bin", content)
	note("upload", upID)
	if up, _ := c.wait(upID); up.Status != "completed" || !strings.Contains(fmt.Sprint(up.output()), fmt.Sprintf("Uploaded %d bytes", len(content))) {
		t.Fatalf("upload: %s %v", up.Status, up.Result)
	}
	if owner := c.exec("stat", "-c", "%U %s", dir+"/hello.bin"); owner != fmt.Sprintf("alice %d", len(content)) {
		t.Errorf("uploaded file on the AP: %q, want owned by alice", owner)
	}
	expectOK("ls", map[string]any{"path": dir}, func(tk task) bool { l, _ := tk.output().([]any); return len(l) == 2 })
	expectOK("stat", map[string]any{"path": dir + "/hello.bin"}, func(tk task) bool {
		m, _ := tk.output().(map[string]any)
		return m["size"] == float64(len(content)) && m["uid"] == float64(2001)
	})
	expectOK("file", map[string]any{"path": dir + "/hello.bin"}, func(tk task) bool { _, ok := tk.output().(string); return ok })
	expectOK("head", map[string]any{"path": dir + "/hello.bin", "lines": 1}, func(tk task) bool {
		m, _ := tk.output().(map[string]any)
		return m["content"] == "hello from the iri integration test\n"
	})
	expectOK("tail", map[string]any{"path": dir + "/hello.bin", "bytes": 4}, func(tk task) bool {
		m, _ := tk.output().(map[string]any)
		return m["content"] == "tail"
	})
	expectOK("view", map[string]any{"path": dir + "/hello.bin", "size": 5, "offset": 6}, func(tk task) bool {
		m, _ := tk.output().(map[string]any)
		return m["content"] == "from "
	})
	expectOK("checksum", map[string]any{"path": dir + "/hello.bin"}, func(tk task) bool {
		m, _ := tk.output().(map[string]any)
		return m["algorithm"] == "SHA-256" && len(fmt.Sprint(m["checksum"])) == 64
	})
	dl := expectOK("download", map[string]any{"path": dir + "/hello.bin"}, func(tk task) bool { _, ok := tk.output().(string); return ok })
	if got, err := base64.StdEncoding.DecodeString(fmt.Sprint(dl.output())); err != nil || !bytes.Equal(got, content) {
		t.Errorf("download round trip: %q %v", got, err)
	}
	expectOK("chmod", map[string]any{"path": dir + "/hello.bin", "mode": "640"}, func(tk task) bool {
		m, _ := tk.output().(map[string]any)
		return m["permissions"] == "rw-r-----"
	})
	expectOK("cp", map[string]any{"path": dir + "/hello.bin", "target_path": dir + "/copy.bin"}, isFile("copy.bin", "file"))
	expectOK("mv", map[string]any{"path": dir + "/copy.bin", "target_path": dir + "/moved.bin"}, isFile("moved.bin", "file"))
	expectOK("symlink", map[string]any{"path": dir + "/hello.bin", "link_path": dir + "/link"}, isFile("link", "symlink"))
	expectOK("compress", map[string]any{"path": dir + "/sub", "target_path": dir + "/sub.tar.gz"}, isFile("sub.tar.gz", "file"))
	expectOK("extract", map[string]any{"path": dir + "/sub.tar.gz", "target_path": dir + "/x"}, isFile("x", "directory"))
	rmTask := expectOK("rm", map[string]any{"path": dir + "/moved.bin"}, func(tk task) bool { _, ok := tk.output().(string); return ok })
	// Delete, soon after the result was read: the specification's
	// message, then not found.
	var msg string
	if code := c.json("alice", http.MethodDelete, "/task/"+rmTask.ID, nil, &msg); code != 200 || msg != "Task "+rmTask.ID+" deleted successfully" {
		t.Errorf("deleteTask: %d %q", code, msg)
	}
	if code, _ := c.get("alice", rmTask.ID); code != 404 {
		t.Errorf("deleted task: %d", code)
	}
	delete(ids, rmTask.ID) // no longer listed

	if len(ids) != 16 {
		t.Errorf("ran %d operations besides the deleted rm, want 16", len(ids))
	}
	if code, _ := c.do("alice", http.MethodPost, "/filesystem/chown/"+c.fsID, "application/json", []byte(`{"path":"`+dir+`","owner":"bob"}`)); code != 501 {
		t.Errorf("chown: %d, want 501", code)
	}

	// Confinement: out of the root by path, by "..", and by a symlink
	// planted inside it; and into bob's home, which the kernel refuses.
	c.exec("ln", "-s", "/etc/passwd", dir+"/escape")
	c.exec("chown", "-h", "alice:alice", dir+"/escape")
	c.exec("bash", "-c", "install -o bob -g bob -m 600 /dev/null /home/bob/secret && echo s3cret > /home/bob/secret")
	for name, tc := range map[string]struct {
		op   string
		body map[string]any
		want string
	}{
		"absolute":   {"view", map[string]any{"path": "/etc/passwd"}, "outside"},
		"dotdot":     {"checksum", map[string]any{"path": dir + "/../../../etc/passwd"}, ".."},
		"symlink":    {"view", map[string]any{"path": dir + "/escape"}, "escapes"},
		"other user": {"download", map[string]any{"path": "/home/bob/secret"}, "permission denied"},
		"cp escape":  {"cp", map[string]any{"path": dir + "/hello.bin", "target_path": "/tmp/stolen"}, "outside"},
	} {
		id := c.submit(tc.op, tc.body)
		note(tc.op+" "+name, id)
		tk, _ := c.wait(id)
		out := fmt.Sprint(tk.output())
		if tk.Status != "failed" || !strings.HasPrefix(out, "Error: ") || !strings.Contains(out, tc.want) {
			t.Errorf("confinement %s: %s %q", name, tk.Status, out)
		}
	}
	if out := c.exec("bash", "-c", "ls /tmp/stolen 2>&1 || true"); !strings.Contains(out, "No such file") {
		t.Errorf("cp escape left %q", out)
	}

	// A foreign user's task is not found, for reading, deleting and listing.
	if code, _ := c.get("bob", mkdir.ID); code != 404 {
		t.Errorf("bob reads alice's task: %d", code)
	}
	if code, _ := c.do("bob", http.MethodDelete, "/task/"+mkdir.ID, "", nil); code != 404 {
		t.Errorf("bob deletes alice's task: %d", code)
	}
	var bobs []task
	c.json("bob", http.MethodGet, "/task", nil, &bobs)
	for _, tk := range bobs {
		if _, mine := ids[tk.ID]; mine {
			t.Errorf("bob's list holds alice's task %s", tk.ID)
		}
	}

	// alice's listing holds her tasks once each.
	var mine []task
	if code := c.json("alice", http.MethodGet, "/task", nil, &mine); code != 200 {
		t.Fatalf("getTasks: %d", code)
	}
	listed := map[string]int{}
	for _, tk := range mine {
		listed[tk.ID]++
	}
	for id, op := range ids {
		if listed[id] != 1 {
			t.Errorf("task %s (%s) listed %d times", id, op, listed[id])
		}
	}


	// Once read, the result rides in the job ad and the job leaves the
	// queue; the task still answers from history, and from a restarted
	// server.
	cluster := strings.SplitN(dl.ID, ".", 2)[0]
	deadline := time.Now().Add(150 * time.Second)
	for c.exec("condor_q", "-allusers", "-af", "ClusterId", "-constraint", "ClusterId == "+cluster) != "" {
		if time.Now().After(deadline) {
			t.Fatalf("task job %s still in the queue after its result was read", cluster)
		}
		time.Sleep(time.Second)
	}
	restartServer(t, c)
	code, again := c.get("alice", dl.ID)
	if code != 200 || again.Status != "completed" || again.output() != dl.output() {
		t.Errorf("download task from history after a restart: %d %s", code, again.Status)
	}
	if hist := c.exec("condor_history", "-af", "IriTask", "Owner", "-limit", "1", "-constraint", "ClusterId == "+cluster); hist != "true alice" {
		t.Errorf("history record: %q", hist)
	}
	t.Logf("%d tasks ran; every id distinct", len(ids))
}

// restartServer stops htcondor-iri serve in the container and starts it
// again, waiting until it answers.
func restartServer(t *testing.T, c *client) {
	t.Helper()
	c.exec("bash", "-c", "pkill -x htcondor-iri; while pgrep -x htcondor-iri >/dev/null; do sleep 0.1; done")
	if out, err := exec.Command("docker", "exec", "-d", c.ctr, "bash", "-c", "exec /usr/sbin/htcondor-iri serve >>/var/log/condor/IriLog 2>&1").CombinedOutput(); err != nil {
		t.Fatalf("restart: %v %s", err, out)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		resp, err := http.Get(c.base + "/openapi.json")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("server not back after a restart: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestTaskLatency measures one filesystem operation end to end through the
// HTTP API: POST stat, then getTask every 20 ms until it is complete with
// its result.
func TestTaskLatency(t *testing.T) {
	c := newClient(t)
	n := 30
	if v := os.Getenv("IRI_LATENCY_N"); v != "" {
		fmt.Sscan(v, &n)
	}
	var ms []float64
	for i := 0; i < n; i++ {
		start := time.Now()
		id := c.submit("stat", map[string]any{"path": "/home/alice"})
		tk, _ := c.wait(id)
		d := time.Since(start)
		if tk.Status != "completed" || tk.Result == nil {
			t.Fatalf("stat %d: %s %v", i, tk.Status, tk.Result)
		}
		ms = append(ms, float64(d.Microseconds())/1000)
	}
	sorted := append([]float64(nil), ms...)
	sort.Float64s(sorted)
	pct := func(p float64) float64 { return sorted[int(math.Ceil(p/100*float64(len(sorted))))-1] }
	stats := map[string]any{"n": len(ms), "median_ms": pct(50), "p95_ms": pct(95), "min_ms": sorted[0], "max_ms": sorted[len(sorted)-1], "all_ms": ms}
	b, _ := json.Marshal(stats)
	t.Logf("LATENCY %s", b)
	if f := os.Getenv("IRI_RESULTS"); f != "" {
		_ = os.WriteFile(f, b, 0o644)
	}
	if len(ms) < 30 {
		t.Errorf("measured %d tasks, want at least 30", len(ms))
	}
}
