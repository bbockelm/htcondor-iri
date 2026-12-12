package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/bbockelm/htcondor-iri/fsop"
)

// fakeQueue is a schedd queue and history in memory. Submitted jobs sit
// idle until run executes them, which it does with fsop.Run exactly as
// `htcondor-iri fsop` would, so the tests exercise the real operations.
type fakeQueue struct {
	mu      sync.Mutex
	next    int
	jobs    map[int]*fakeJob
	submits []string
	// failSubmit, when set, fails every Submit.
	failSubmit error
	// fetchErr, when set, fails every Fetch.
	fetchErr error
	fetches  int
	edits    []map[string]string
	removes  []int
}

type fakeJob struct {
	Job
	submit    string
	files     map[string][]byte
	leave     bool   // LeaveJobInQueue is true
	leaveExpr string // LeaveJobInQueue as last edited
	result    []byte
	exe       string
	args      string
}

func newFakeQueue() *fakeQueue {
	return &fakeQueue{next: 100, jobs: map[int]*fakeJob{}}
}

func (q *fakeQueue) Submit(_ context.Context, user, submitFile string, files map[string][]byte) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.failSubmit != nil {
		return 0, q.failSubmit
	}
	q.next++
	j := &fakeJob{submit: submitFile, files: files, leave: true}
	j.Cluster, j.Owner, j.Status, j.InQueue = q.next, user, 1, true
	for _, line := range strings.Split(submitFile, "\n") {
		k, v, ok := strings.Cut(line, " = ")
		if !ok {
			continue
		}
		unq := strings.Trim(v, `"`)
		switch k {
		case "executable":
			j.exe = v
		case "arguments":
			j.args = v
		case "MY." + AttrTask:
			j.Task = v == "true"
		case "MY." + AttrOp:
			j.Op = unq
		case "MY." + AttrResource:
			j.Resource = unq
		case "MY." + AttrNonce:
			j.Nonce = unq
		case "MY." + AttrArgs:
			j.Args = unq
		}
	}
	q.submits = append(q.submits, submitFile)
	q.jobs[j.Cluster] = j
	return j.Cluster, nil
}

// run executes job cluster as fsop would and completes it.
func (q *fakeQueue) run(cluster int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	j := q.jobs[cluster]
	op := strings.TrimPrefix(j.args, "fsop ")
	var req fsop.Request
	dec := json.NewDecoder(bytes.NewReader(j.files[fsop.RequestFile]))
	dec.DisallowUnknownFields()
	var res fsop.Result
	err := dec.Decode(&req)
	if err == nil && req.Op != fsop.Op(op) {
		err = fmt.Errorf("request is for %q, job runs %q", req.Op, op)
	}
	if err == nil {
		dir := req.RootDir
		if dir == "" {
			dir = req.Root
		}
		var root *os.Root
		if root, err = os.OpenRoot(dir); err == nil {
			if c, ok := j.files[fsop.UploadFile]; ok {
				req.Content = bytes.NewReader(c)
			}
			res, err = fsop.Run(root, req.Root, req)
			_ = root.Close()
		}
	}
	if err != nil {
		res = fsop.ErrorResult(err)
	}
	j.result, _ = json.Marshal(res)
	j.ExitCode = fsop.ExitCode(err)
	j.Status = 4
}

// leaveQueue moves job cluster to history, as the schedd does once
// LeaveJobInQueue is false (or the retention passes).
func (q *fakeQueue) leaveQueue(cluster int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.jobs[cluster].InQueue = false
	q.jobs[cluster].result = nil
}

func (q *fakeQueue) set(cluster int, f func(j *fakeJob)) {
	q.mu.Lock()
	defer q.mu.Unlock()
	f(q.jobs[cluster])
}

func (q *fakeQueue) get(cluster int) fakeJob {
	q.mu.Lock()
	defer q.mu.Unlock()
	return *q.jobs[cluster]
}

func (q *fakeQueue) Find(_ context.Context, _ string, cluster, proc int, nonce string) (*Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	j, ok := q.jobs[cluster]
	if !ok || proc != 0 || j.Nonce != nonce {
		return nil, nil
	}
	c := j.Job
	return &c, nil
}

func (q *fakeQueue) List(_ context.Context, user string, _ time.Time, limit int) ([]Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []Job
	for _, j := range q.jobs {
		if j.Owner == user && j.Task && !j.Deleted && len(out) < limit {
			out = append(out, j.Job)
		}
	}
	return out, nil
}

func (q *fakeQueue) Fetch(_ context.Context, user string, cluster, _ int, name string) ([]byte, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.fetches++
	if q.fetchErr != nil {
		return nil, q.fetchErr
	}
	j := q.jobs[cluster]
	if !j.InQueue || j.Owner != user {
		return nil, ErrGone
	}
	if name != fsop.ResultFile || j.result == nil {
		return nil, ErrNoFile
	}
	return j.result, nil
}

func (q *fakeQueue) Edit(_ context.Context, user string, cluster, _ int, attrs map[string]string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	j := q.jobs[cluster]
	if !j.InQueue {
		return ErrGone
	}
	if j.Owner != user {
		return errors.New("permission denied")
	}
	q.edits = append(q.edits, attrs)
	for k, v := range attrs {
		switch k {
		case "LeaveJobInQueue":
			j.leave, j.leaveExpr = v == "true", v
		case AttrResult:
			j.Result = strings.Trim(v, `"`)
		case AttrDeleted:
			j.Deleted = v == "true"
		default:
			return fmt.Errorf("unexpected edit of %s", k)
		}
	}
	return nil
}

func (q *fakeQueue) Remove(_ context.Context, user string, cluster, _ int, reason string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	j := q.jobs[cluster]
	if !j.InQueue {
		return ErrGone
	}
	if j.Owner != user {
		return errors.New("permission denied")
	}
	q.removes = append(q.removes, cluster)
	j.Status, j.RemoveReason = 3, reason
	return nil
}
