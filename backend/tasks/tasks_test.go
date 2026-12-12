package tasks

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/fsop"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
)

const fsID = "6f1c2d6e-0000-5000-8000-000000000001"

var (
	alice = principal.Principal{LocalUser: "alice"}
	bob   = principal.Principal{LocalUser: "bob"}
)

type env struct {
	t    *testing.T
	q    *fakeQueue
	ts   *Tasks
	root string
}

func newEnv(t *testing.T, mod ...func(*Options)) *env {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	q := newFakeQueue()
	o := Options{Queue: q, Filesystems: []Filesystem{{ID: fsID, Root: root}}, Executable: "/usr/sbin/htcondor-iri"}
	for _, m := range mod {
		m(&o)
	}
	ts, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return &env{t: t, q: q, ts: ts, root: root}
}

func (e *env) path(rel string) string { return filepath.Join(e.root, rel) }

func (e *env) write(rel, content string) {
	e.t.Helper()
	if err := os.WriteFile(e.path(rel), []byte(content), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func ptr[T any](v T) *T { return &v }

// submit starts op as p and returns the task id and its cluster.
func (e *env) submit(p principal.Principal, op iri.FilesystemOp, req any) (string, int) {
	e.t.Helper()
	id, err := e.ts.Submit(context.Background(), p, fsID, op, req)
	if err != nil {
		e.t.Fatalf("Submit %s: %v", op, err)
	}
	c, _, _, ok := ParseID(id)
	if !ok {
		e.t.Fatalf("Submit returned an id ParseID refuses: %q", id)
	}
	return id, c
}

// do submits op as alice, runs it, and returns the task.
func (e *env) do(op iri.FilesystemOp, req any) api.Task {
	e.t.Helper()
	id, c := e.submit(alice, op, req)
	e.q.run(c)
	return e.get(alice, id)
}

func (e *env) get(p principal.Principal, id string) api.Task {
	e.t.Helper()
	task, err := e.ts.Get(context.Background(), p, id)
	if err != nil {
		e.t.Fatalf("Get %s: %v", id, err)
	}
	return task
}

func statusOf(t api.Task) api.TaskStatus {
	if t.Status == nil {
		return ""
	}
	return *t.Status
}

func outputOf(t *testing.T, task api.Task) any {
	t.Helper()
	if task.Result == nil {
		t.Fatalf("task %s has no result", task.Id)
	}
	out, ok := (*task.Result)["output"]
	if !ok {
		t.Fatalf("task %s result has no output: %v", task.Id, *task.Result)
	}
	return out
}

func wantStatus(t *testing.T, err error, status int) {
	t.Helper()
	var ie *iri.Error
	if !errors.As(err, &ie) || ie.Status != status {
		t.Fatalf("err = %v, want an iri.Error with status %d", err, status)
	}
}

func TestSupports(t *testing.T) {
	e := newEnv(t)
	n := 0
	for _, op := range iri.FilesystemOps {
		if e.ts.Supports(op) {
			n++
		} else if op != iri.OpChown {
			t.Errorf("%s is not supported", op)
		}
	}
	if n != len(iri.FilesystemOps)-1 || e.ts.Supports(iri.OpChown) {
		t.Errorf("supported %d of %d ops; chown %v", n, len(iri.FilesystemOps), e.ts.Supports(iri.OpChown))
	}
	_, err := e.ts.Submit(context.Background(), alice, fsID, iri.OpChown, api.PutFileChownRequest{Path: ptr("/x")})
	wantStatus(t, err, http.StatusNotImplemented)
	_, err = e.ts.Submit(context.Background(), alice, "no-such-resource", iri.OpLs, api.PostLsRequest{Path: "/x"})
	wantStatus(t, err, http.StatusNotFound)
	if len(e.q.submits) != 0 {
		t.Errorf("refused requests submitted %d jobs", len(e.q.submits))
	}
}

func TestSubmitFileAndRequest(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Limits = fsop.Limits{View: 123} })
	id, c := e.submit(alice, iri.OpLs, api.PostLsRequest{Path: e.root, ShowHidden: ptr(true)})
	j := e.q.get(c)
	for _, want := range []string{
		"universe = local\n",
		"executable = /usr/sbin/htcondor-iri\n",
		"transfer_executable = false\n",
		"arguments = fsop ls\n",
		"transfer_input_files = request.json\n",
		"transfer_output_files = result.json\n",
		"MY.IriTask = true\n",
		`MY.IriTaskOp = "ls"` + "\n",
		`MY.IriResource = "` + fsID + `"` + "\n",
		`MY.IriTaskNonce = "` + j.Nonce + `"` + "\n",
		"leave_in_queue = JobStatus == 4 && (time() - ifThenElse(isUndefined(CompletionDate), time(), CompletionDate)) < 86400\n",
		"periodic_remove = JobStatus == 5 && (time() - EnteredCurrentStatus) > 3600\n",
	} {
		if !strings.Contains(j.submit, want) {
			t.Errorf("submit file lacks %q:\n%s", want, j.submit)
		}
	}
	if !strings.HasSuffix(id, "-"+j.Nonce) || len(j.Nonce) != 32 {
		t.Errorf("id %q, nonce %q", id, j.Nonce)
	}
	var req fsop.Request
	dec := json.NewDecoder(bytes.NewReader(j.files[fsop.RequestFile]))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		t.Fatalf("request.json: %v", err)
	}
	if req.Op != fsop.OpLs || req.Root != e.root || req.Limits.View != 123 {
		t.Errorf("request.json = %+v", req)
	}
	a, err := req.DecodeArgs(fsop.OpLs)
	if err != nil || a.(*fsop.LsRequest).Path != e.root || !a.(*fsop.LsRequest).ShowHidden {
		t.Errorf("args = %+v %v", a, err)
	}
	if _, ok := j.files[fsop.UploadFile]; ok || len(j.files) != 1 {
		t.Errorf("spooled files = %d", len(j.files))
	}
}

func TestLifecycle(t *testing.T) {
	now := time.Unix(1797000000, 0)
	e := newEnv(t, func(o *Options) { o.Now = func() time.Time { return now } })
	e.write("a.txt", "one\ntwo\n")
	id, c := e.submit(alice, iri.OpStat, api.PostStatRequest{Path: e.path("a.txt")})

	if st := statusOf(e.get(alice, id)); st != api.TaskStatusPending {
		t.Errorf("idle: %s", st)
	}
	e.q.set(c, func(j *fakeJob) { j.Status, j.HoldCode = 5, spoolHoldCode })
	if st := statusOf(e.get(alice, id)); st != api.TaskStatusPending {
		t.Errorf("spool hold: %s", st)
	}
	e.q.set(c, func(j *fakeJob) { j.Status, j.HoldCode = 2, 0 })
	task := e.get(alice, id)
	if statusOf(task) != api.TaskStatusActive || task.Result != nil {
		t.Errorf("running: %s %v", statusOf(task), task.Result)
	}
	if task.Command == nil || task.Command.Router != "filesystem" || task.Command.Command != "stat" || task.Command.Args["path"] != e.path("a.txt") {
		t.Errorf("command = %+v", task.Command)
	}

	e.q.run(c)
	task = e.get(alice, id)
	if statusOf(task) != api.TaskStatusCompleted {
		t.Fatalf("completed: %s %v", statusOf(task), task.Result)
	}
	st, ok := outputOf(t, task).(map[string]any)
	if !ok || st["size"] != float64(8) {
		t.Errorf("stat output = %v", outputOf(t, task))
	}
	// Read once: the result is in the ad and the job may go.
	j := e.q.get(c)
	if want := fmt.Sprintf("time() < %d", now.Add(DefaultLinger).Unix()); j.Result == "" || j.leaveExpr != want {
		t.Errorf("after the read: result in ad %v, LeaveJobInQueue %q, want %q", j.Result != "", j.leaveExpr, want)
	}
	// Gone from the queue (and its spool), the task still answers, from
	// its record alone, as after a server restart.
	e.q.leaveQueue(c)
	fetches := e.q.fetches
	restarted, err := New(Options{Queue: e.q, Filesystems: []Filesystem{{ID: fsID, Root: e.root}}})
	if err != nil {
		t.Fatal(err)
	}
	again, err := restarted.Get(context.Background(), alice, id)
	if err != nil {
		t.Fatal(err)
	}
	if statusOf(again) != api.TaskStatusCompleted || again.Result == nil {
		t.Fatalf("from history: %s %v", statusOf(again), again.Result)
	}
	if b1, _ := json.Marshal(task); string(b1) != mustJSON(t, again) {
		t.Errorf("from history differs:\n%s\n%s", b1, mustJSON(t, again))
	}
	if e.q.fetches != fetches {
		t.Errorf("a result in the ad was fetched again")
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestNotFound(t *testing.T) {
	e := newEnv(t)
	id, c := e.submit(alice, iri.OpLs, api.PostLsRequest{Path: e.root})
	e.q.run(c)
	cl, pr, nonce, _ := ParseID(id)
	for name, tc := range map[string]struct {
		p  principal.Principal
		id string
	}{
		"another user":  {bob, id},
		"wrong nonce":   {alice, FormatID(cl, pr, strings.Repeat("0", 32))},
		"wrong cluster": {alice, FormatID(cl+1, pr, nonce)},
		"bare job id":   {alice, "101.0"},
		"garbage":       {alice, "../../etc"},
		"empty":         {alice, ""},
	} {
		_, err := e.ts.Get(context.Background(), tc.p, tc.id)
		wantStatus(t, err, http.StatusNotFound)
		_, err = e.ts.Delete(context.Background(), tc.p, tc.id)
		wantStatus(t, err, http.StatusNotFound)
		if t.Failed() {
			t.Fatalf("case %s", name)
		}
	}
	tasks, err := e.ts.List(context.Background(), bob)
	if err != nil || len(tasks) != 0 {
		t.Errorf("bob's list = %v %v", tasks, err)
	}
	if st := statusOf(e.get(alice, id)); st != api.TaskStatusCompleted {
		t.Errorf("alice's task after bob's attempts: %s", st)
	}
}

func TestFailures(t *testing.T) {
	e := newEnv(t)
	cases := []struct {
		name string
		op   iri.FilesystemOp
		req  any
		want string
	}{
		{"missing", iri.OpRm, api.PostRmRequest{Path: e.path("nope")}, "no such file"},
		{"escape", iri.OpView, api.PostViewRequest{Path: "/etc/passwd"}, "outside"},
		{"dotdot", iri.OpChecksum, api.PostChecksumRequest{Path: e.root + "/../../etc/passwd"}, ".."},
		{"relative", iri.OpStat, api.PostStatRequest{Path: "etc/passwd"}, "not absolute"},
	}
	for _, tc := range cases {
		task := e.do(tc.op, tc.req)
		out, _ := outputOf(t, task).(string)
		if statusOf(task) != api.TaskStatusFailed || !strings.HasPrefix(out, "Error: ") || !strings.Contains(out, tc.want) {
			t.Errorf("%s: %s %q", tc.name, statusOf(task), out)
		}
	}
}

func TestHeldAndRemoved(t *testing.T) {
	e := newEnv(t)
	id, c := e.submit(alice, iri.OpLs, api.PostLsRequest{Path: e.root})
	e.q.set(c, func(j *fakeJob) { j.Status, j.HoldCode, j.HoldReason = 5, 13, "Error from starter: cannot execute" })
	task := e.get(alice, id)
	if out, _ := outputOf(t, task).(string); statusOf(task) != api.TaskStatusFailed || !strings.Contains(out, "cannot execute") {
		t.Errorf("held: %s %q", statusOf(task), out)
	}
	e.q.set(c, func(j *fakeJob) {
		j.Status, j.RemoveReason = 3, "The job attribute PeriodicRemove expression 'JobStatus == 5' evaluated to TRUE"
	})
	task = e.get(alice, id)
	if out, _ := outputOf(t, task).(string); statusOf(task) != api.TaskStatusFailed || !strings.Contains(out, "cannot execute") {
		t.Errorf("removed while held: %s %q", statusOf(task), out)
	}
	e.q.set(c, func(j *fakeJob) { j.RemoveReason, j.HoldReason = "via condor_rm (by user alice)", "" })
	if task := e.get(alice, id); statusOf(task) != api.TaskStatusCanceled || task.Result != nil {
		t.Errorf("removed: %s %v", statusOf(task), task.Result)
	}
	e.q.set(c, func(j *fakeJob) { j.Status, j.ExitBySignal, j.ExitSignal = 4, true, 9 })
	if out, _ := outputOf(t, e.get(alice, id)).(string); !strings.Contains(out, "signal 9") {
		t.Errorf("killed: %q", out)
	}
	// Completed without a result.json.
	e.q.set(c, func(j *fakeJob) { j.ExitBySignal, j.ExitCode = false, 1 })
	task = e.get(alice, id)
	if out, _ := outputOf(t, task).(string); statusOf(task) != api.TaskStatusFailed || !strings.Contains(out, "no result") {
		t.Errorf("no result.json: %s %q", statusOf(task), out)
	}
}

func TestUploadDownload(t *testing.T) {
	e := newEnv(t)
	content := []byte("binary\x00\xffcontent\n")
	id, c := e.submit(alice, iri.OpUpload, iri.UploadRequest{Path: e.path("up.bin"), Filename: "x", Content: bytes.NewReader(content)})
	j := e.q.get(c)
	if !bytes.Equal(j.files[fsop.UploadFile], content) || !strings.Contains(j.submit, "transfer_input_files = request.json, upload.bin\n") {
		t.Fatalf("upload spool: %q\n%s", j.files[fsop.UploadFile], j.submit)
	}
	e.q.run(c)
	if task := e.get(alice, id); statusOf(task) != api.TaskStatusCompleted {
		t.Fatalf("upload: %s %v", statusOf(task), task.Result)
	}
	if got, err := os.ReadFile(e.path("up.bin")); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("uploaded file = %q %v", got, err)
	}
	task := e.do(iri.OpDownload, api.PostDownloadRequest{Path: e.path("up.bin")})
	out, _ := outputOf(t, task).(string)
	got, err := base64.StdEncoding.DecodeString(out)
	if statusOf(task) != api.TaskStatusCompleted || err != nil || !bytes.Equal(got, content) {
		t.Errorf("download: %s %q %v", statusOf(task), out, err)
	}
}

func TestUploadLimit(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Limits.Upload = 10 })
	_, err := e.ts.Submit(context.Background(), alice, fsID, iri.OpUpload,
		iri.UploadRequest{Path: e.path("big"), Content: strings.NewReader(strings.Repeat("x", 11))})
	wantStatus(t, err, http.StatusUnprocessableEntity)
	if len(e.q.submits) != 0 {
		t.Errorf("an oversized upload was submitted")
	}
	if _, c := e.submit(alice, iri.OpUpload, iri.UploadRequest{Path: e.path("ok"), Content: strings.NewReader(strings.Repeat("x", 10))}); len(e.q.get(c).files[fsop.UploadFile]) != 10 {
		t.Errorf("upload at the limit not spooled whole")
	}
}

func TestDownloadLimit(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Limits.Download = 4 })
	e.write("five", "12345")
	task := e.do(iri.OpDownload, api.PostDownloadRequest{Path: e.path("five")})
	if out, _ := outputOf(t, task).(string); statusOf(task) != api.TaskStatusFailed || !strings.Contains(out, "exceeds the limit") {
		t.Errorf("over the download limit: %s %q", statusOf(task), out)
	}
}

func TestLargeResultStaysInSpool(t *testing.T) {
	e := newEnv(t)
	e.write("big.txt", strings.Repeat("y", InlineResultLimit))
	id, c := e.submit(alice, iri.OpDownload, api.PostDownloadRequest{Path: e.path("big.txt")})
	e.q.run(c)
	for i := range 2 {
		task := e.get(alice, id)
		if out, _ := outputOf(t, task).(string); statusOf(task) != api.TaskStatusCompleted || len(out) < InlineResultLimit {
			t.Fatalf("read %d: %s len %d", i, statusOf(task), len(out))
		}
	}
	if j := e.q.get(c); j.Result != "" || !j.leave || e.q.fetches != 2 {
		t.Errorf("large result: in ad %v, LeaveJobInQueue %v, fetches %d", j.Result != "", j.leave, e.q.fetches)
	}
	// Past the retention it has left with its spool.
	e.q.leaveQueue(c)
	task := e.get(alice, id)
	if out, _ := outputOf(t, task).(string); statusOf(task) != api.TaskStatusCompleted || !strings.Contains(out, "no longer available") {
		t.Errorf("expired: %s %q", statusOf(task), out)
	}
}

func TestFetchErrors(t *testing.T) {
	e := newEnv(t)
	id, c := e.submit(alice, iri.OpLs, api.PostLsRequest{Path: e.root})
	e.q.run(c)
	e.q.fetchErr = errors.New("connection refused")
	_, err := e.ts.Get(context.Background(), alice, id)
	wantStatus(t, err, http.StatusServiceUnavailable)
	// Left the queue between the read and the fetch, with its result
	// already copied by another request.
	e.q.fetchErr = ErrGone
	e.q.set(c, func(j *fakeJob) { j.Result = base64.StdEncoding.EncodeToString([]byte(`{"output":[]}`)) })
	j := e.q.get(c)
	j.Result = ""
	if res, err := e.ts.result(context.Background(), "alice", &j.Job); err != nil || res == nil || (*res)["output"] == nil {
		t.Errorf("gone during the fetch: %v %v", res, err)
	}
	e.q.failSubmit = errors.New("schedd down")
	_, err = e.ts.Submit(context.Background(), alice, fsID, iri.OpLs, api.PostLsRequest{Path: e.root})
	wantStatus(t, err, http.StatusServiceUnavailable)
}

func TestDelete(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	// Not yet finished: removed and marked.
	id, c := e.submit(alice, iri.OpLs, api.PostLsRequest{Path: e.root})
	e.q.set(c, func(j *fakeJob) { j.Status = 2 })
	msg, err := e.ts.Delete(ctx, alice, id)
	if err != nil || msg != "Task "+id+" deleted successfully" {
		t.Errorf("delete running: %q %v", msg, err)
	}
	if j := e.q.get(c); !j.Deleted || j.leave || len(e.q.removes) != 1 {
		t.Errorf("running task after delete: deleted %v leave %v removes %v", j.Deleted, j.leave, e.q.removes)
	}
	_, err = e.ts.Get(ctx, alice, id)
	wantStatus(t, err, http.StatusNotFound)
	_, err = e.ts.Delete(ctx, alice, id)
	wantStatus(t, err, http.StatusNotFound)

	// Finished, still in the queue: let go and marked, not removed.
	id2, c2 := e.submit(alice, iri.OpLs, api.PostLsRequest{Path: e.root})
	e.q.run(c2)
	if _, err := e.ts.Delete(ctx, alice, id2); err != nil {
		t.Fatal(err)
	}
	if j := e.q.get(c2); !j.Deleted || j.leave || len(e.q.removes) != 1 {
		t.Errorf("finished task after delete: deleted %v leave %v removes %v", j.Deleted, j.leave, e.q.removes)
	}

	// Already in history: nothing to change, and the message says so.
	id3, c3 := e.submit(alice, iri.OpLs, api.PostLsRequest{Path: e.root})
	e.q.run(c3)
	e.get(alice, id3)
	e.q.leaveQueue(c3)
	msg, err = e.ts.Delete(ctx, alice, id3)
	if err != nil || !strings.Contains(msg, "already finished") {
		t.Errorf("delete in history: %q %v", msg, err)
	}

	tasks, err := e.ts.List(ctx, alice)
	if err != nil || len(tasks) != 1 || tasks[0].Id != id3 {
		t.Errorf("list after deletes = %v %v", tasks, err)
	}

	// The mirror shows the deletion a moment later; until it does, the
	// task is still not found.
	id4, c4 := e.submit(alice, iri.OpLs, api.PostLsRequest{Path: e.root})
	if _, err := e.ts.Delete(ctx, alice, id4); err != nil {
		t.Fatal(err)
	}
	e.q.set(c4, func(j *fakeJob) { j.Deleted = false })
	_, err = e.ts.Get(ctx, alice, id4)
	wantStatus(t, err, http.StatusNotFound)
	if tasks, _ := e.ts.List(ctx, alice); len(tasks) != 1 {
		t.Errorf("a lagging deletion is listed: %d tasks", len(tasks))
	}
}

func TestList(t *testing.T) {
	e := newEnv(t)
	var ids []string
	for i := range 3 {
		id, c := e.submit(alice, iri.OpMkdir, api.PostMakeDirRequest{Path: ptr(e.path("d" + string(rune('a'+i))))})
		ids = append(ids, id)
		if i < 2 {
			e.q.run(c)
		}
	}
	e.get(alice, ids[0]) // reads the result into the ad
	e.submit(bob, iri.OpLs, api.PostLsRequest{Path: e.root})
	tasks, err := e.ts.List(context.Background(), alice)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 3 {
		t.Fatalf("listed %d tasks, want 3", len(tasks))
	}
	for i, task := range tasks {
		if task.Id != ids[i] {
			t.Errorf("task %d = %s, want %s", i, task.Id, ids[i])
		}
		if task.Command == nil || task.Command.Command != "mkdir" {
			t.Errorf("task %d command %+v", i, task.Command)
		}
	}
	if statusOf(tasks[0]) != api.TaskStatusCompleted || tasks[0].Result == nil {
		t.Errorf("read task: %s %v", statusOf(tasks[0]), tasks[0].Result)
	}
	if statusOf(tasks[1]) != api.TaskStatusCompleted || tasks[1].Result != nil {
		t.Errorf("unread task lists its result: %s %v", statusOf(tasks[1]), tasks[1].Result)
	}
	if statusOf(tasks[2]) != api.TaskStatusPending {
		t.Errorf("idle task: %s", statusOf(tasks[2]))
	}
}

func TestIDsAreUnique(t *testing.T) {
	e := newEnv(t)
	seen := map[string]bool{}
	nonces := map[string]bool{}
	for range 200 {
		id, c := e.submit(alice, iri.OpLs, api.PostLsRequest{Path: e.root})
		if seen[id] || nonces[e.q.get(c).Nonce] {
			t.Fatalf("id %s repeated", id)
		}
		seen[id], nonces[e.q.get(c).Nonce] = true, true
	}
	if len(seen) != 200 {
		t.Fatalf("%d ids", len(seen))
	}
	// A schedd whose queue was reset hands the same cluster out again;
	// the old id must not reach the new job.
	id, c := e.submit(alice, iri.OpLs, api.PostLsRequest{Path: e.root})
	e.q.set(c, func(j *fakeJob) { j.Nonce = strings.Repeat("a", 32) })
	_, err := e.ts.Get(context.Background(), alice, id)
	wantStatus(t, err, http.StatusNotFound)
}

func TestParseID(t *testing.T) {
	for _, tc := range []struct {
		id string
		ok bool
	}{
		{"12.0-0123456789abcdef0123456789abcdef", true},
		{"12.3-0123456789abcdef0123456789abcdef", true},
		{"12.0-0123456789ABCDEF0123456789abcdef", false},
		{"12.0-0123456789abcdef0123456789abcde", false},
		{"0.0-0123456789abcdef0123456789abcdef", false},
		{"12-0123456789abcdef0123456789abcdef", false},
		{"12.0", false},
		{"12345678901.0-0123456789abcdef0123456789abcdef", false},
	} {
		c, p, n, ok := ParseID(tc.id)
		if ok != tc.ok {
			t.Errorf("ParseID(%q) ok = %v", tc.id, ok)
		}
		if ok && FormatID(c, p, n) != tc.id {
			t.Errorf("round trip of %q = %q", tc.id, FormatID(c, p, n))
		}
	}
}

// TestEveryOperation runs each supported operation once through the fake
// queue and real fsop, checking the result shape the specification's
// reference implementation returns.
func TestEveryOperation(t *testing.T) {
	e := newEnv(t)
	e.write("f.txt", "alpha\nbeta\ngamma\n")
	if err := os.Mkdir(e.path("dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.write("dir/inner.txt", "inner\n")
	steps := []struct {
		op    iri.FilesystemOp
		req   any
		check func(out any) bool
	}{
		{iri.OpLs, api.PostLsRequest{Path: e.root}, func(o any) bool { l, ok := o.([]any); return ok && len(l) == 2 }},
		{iri.OpStat, api.PostStatRequest{Path: e.path("f.txt")}, func(o any) bool { m, ok := o.(map[string]any); return ok && m["size"] == float64(17) }},
		{iri.OpFile, api.PostFileRequest{Path: e.path("f.txt")}, func(o any) bool { s, ok := o.(string); return ok && strings.Contains(s, "text") }},
		{iri.OpHead, api.PostHeadRequest{Path: e.path("f.txt"), Lines: ptr(1)}, func(o any) bool { m, ok := o.(map[string]any); return ok && m["content"] == "alpha\n" }},
		{iri.OpTail, api.PostTailRequest{Path: e.path("f.txt"), Lines: ptr(1)}, func(o any) bool { m, ok := o.(map[string]any); return ok && m["content"] == "gamma\n" }},
		{iri.OpView, api.PostViewRequest{Path: e.path("f.txt"), Size: ptr(4), Offset: ptr(6)}, func(o any) bool { m, ok := o.(map[string]any); return ok && m["content"] == "beta" }},
		{iri.OpChecksum, api.PostChecksumRequest{Path: e.path("f.txt")}, func(o any) bool { m, ok := o.(map[string]any); return ok && m["algorithm"] == "SHA-256" }},
		{iri.OpMkdir, api.PostMakeDirRequest{Path: ptr(e.path("new/sub")), Parent: ptr(true)}, isFile("sub", "directory")},
		{iri.OpSymlink, api.PostFileSymlinkRequest{Path: ptr(e.path("f.txt")), LinkPath: e.path("link")}, isFile("link", "symlink")},
		{iri.OpChmod, api.PutFileChmodRequest{Path: ptr(e.path("f.txt")), Mode: "600"}, func(o any) bool { m, ok := o.(map[string]any); return ok && m["permissions"] == "rw-------" }},
		{iri.OpCp, api.PostCopyRequest{Path: ptr(e.path("f.txt")), TargetPath: e.path("copy.txt")}, isFile("copy.txt", "file")},
		{iri.OpMv, api.PostMoveRequest{Path: ptr(e.path("copy.txt")), TargetPath: e.path("moved.txt")}, isFile("moved.txt", "file")},
		{iri.OpCompress, api.PostCompressRequest{Path: ptr(e.path("dir")), TargetPath: e.path("dir.tar.gz")}, isFile("dir.tar.gz", "file")},
		{iri.OpExtract, api.PostExtractRequest{Path: ptr(e.path("dir.tar.gz")), TargetPath: e.path("out")}, isFile("out", "directory")},
		{iri.OpDownload, api.PostDownloadRequest{Path: e.path("moved.txt")}, func(o any) bool {
			s, _ := o.(string)
			b, err := base64.StdEncoding.DecodeString(s)
			return err == nil && string(b) == "alpha\nbeta\ngamma\n"
		}},
		{iri.OpUpload, iri.UploadRequest{Path: e.path("up.txt"), Content: strings.NewReader("up")}, func(o any) bool { s, ok := o.(string); return ok && strings.Contains(s, "Uploaded 2 bytes") }},
		{iri.OpRm, api.PostRmRequest{Path: e.path("moved.txt")}, func(o any) bool { _, ok := o.(string); return ok }},
	}
	ran := map[iri.FilesystemOp]bool{}
	for _, s := range steps {
		task := e.do(s.op, s.req)
		if statusOf(task) != api.TaskStatusCompleted || !s.check(outputOf(t, task)) {
			t.Errorf("%s: %s %s", s.op, statusOf(task), mustJSON(t, task.Result))
		}
		ran[s.op] = true
	}
	for _, op := range iri.FilesystemOps {
		if e.ts.Supports(op) && !ran[op] {
			t.Errorf("%s was not exercised", op)
		}
	}
	if _, err := os.Stat(e.path("out/dir/inner.txt")); err != nil {
		t.Errorf("extract: %v", err)
	}
}

func isFile(name, typ string) func(any) bool {
	return func(o any) bool {
		m, ok := o.(map[string]any)
		return ok && m["name"] == name && m["type"] == typ
	}
}
