// Package tasks implements iri.Tasks: every filesystem operation runs as a
// local-universe job on the schedd's host, submitted as the requesting
// user, that executes `htcondor-iri fsop <op>`.
//
// The job is the task's only record. Its request travels in as a spooled
// request.json (and upload.bin for an upload); its result comes back as
// result.json, fetched from the spool over cedar. Once read, a result small
// enough is copied into the job ad (IriTaskResult) and the job is let go,
// so the result outlives the spool in the schedd's history and the
// htcondordb mirror. Nothing is kept in the server: a restarted server
// answers from the queue and the mirror alone.
//
// A task id is "<cluster>.<proc>-<nonce>", where nonce is 128 random bits
// stored in the job (IriTaskNonce). The nonce makes ids unguessable, and a
// cluster id the schedd hands out again after its queue is reset never
// answers to an old id.
package tasks

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/fsop"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
)

// Filesystem is a filesystem resource tasks act on.
type Filesystem struct {
	// ID is the resource id.
	ID string
	// Root is the absolute facility path of the root.
	Root string
	// RootDir, when set, is the directory on the schedd host opened as
	// the root (fsop.Request.RootDir). Empty means Root.
	RootDir string
}

// Options configures New.
type Options struct {
	// Queue reaches the schedd and its mirror. Required.
	Queue Queue
	// Filesystems are the filesystem resources.
	Filesystems []Filesystem
	// Executable is the htcondor-iri binary on the schedd's host.
	// Default /usr/sbin/htcondor-iri.
	Executable string
	// Limits bound the data an operation reads or writes. Limits.Upload
	// is also enforced here, before anything is submitted. New refuses
	// limits whose results could not be fetched (fsop.Limits.Check).
	Limits fsop.Limits
	// Retention is how long a finished task whose result stays in the
	// spool is kept in the queue, and how far back List reaches into
	// history. Default 24 hours.
	Retention time.Duration
	// Linger is how long a finished task stays in the queue after its
	// result has been read into the job ad, so that it can still be
	// deleted. Default 5 minutes. The schedd lets it go on its first
	// periodic pass after that.
	Linger time.Duration
	// Logger receives errors that do not fail a request. nil means
	// slog.Default().
	Logger *slog.Logger
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Tasks implements iri.Tasks.
type Tasks struct {
	q         Queue
	fs        map[string]Filesystem
	exe       string
	limits    fsop.Limits
	retention time.Duration
	linger    time.Duration
	log       *slog.Logger
	now       func() time.Time

	// deleted holds the tasks this process deleted in the last
	// deletedMemory, by id: the mirror shows IriTaskDeleted a moment
	// after the edit, and a read in between must not find the task.
	mu      sync.Mutex
	deleted map[string]time.Time
}

// deletedMemory is how long a deletion is remembered in the process,
// far longer than the mirror's lag.
const deletedMemory = time.Minute

var _ iri.Tasks = (*Tasks)(nil)

// InlineResultLimit is the largest result.json, in bytes, copied into the
// job ad once read. A larger result stays in the spool, and its job in the
// queue, until Retention passes.
const InlineResultLimit = 16 << 10

// DefaultLinger is Options.Linger's default.
const DefaultLinger = 5 * time.Minute

// ListLimit bounds the tasks List returns.
const ListLimit = 1000

// spoolHoldCode is HoldReasonCode 16, the hold a remote submit sits in
// until its input is spooled.
const spoolHoldCode = 16

// heldTaskLifetime is how long a held task job stays in the queue before
// the schedd removes it. A task that cannot run is reported failed while
// it is held and after it is removed.
const heldTaskLifetime = time.Hour

// New returns a Tasks.
func New(o Options) (*Tasks, error) {
	if o.Queue == nil {
		return nil, errors.New("tasks: Queue is required")
	}
	if err := o.Limits.Check(); err != nil {
		return nil, fmt.Errorf("tasks: %w", err)
	}
	t := &Tasks{
		q:         o.Queue,
		fs:        map[string]Filesystem{},
		exe:       o.Executable,
		limits:    o.Limits,
		retention: o.Retention,
		linger:    o.Linger,
		log:       o.Logger,
		now:       o.Now,
		deleted:   map[string]time.Time{},
	}
	if t.exe == "" {
		t.exe = "/usr/sbin/htcondor-iri"
	}
	if t.retention <= 0 {
		t.retention = 24 * time.Hour
	}
	if t.linger <= 0 {
		t.linger = DefaultLinger
	}
	if t.log == nil {
		t.log = slog.Default()
	}
	if t.now == nil {
		t.now = time.Now
	}
	for _, f := range o.Filesystems {
		if f.ID == "" || !strings.HasPrefix(f.Root, "/") {
			return nil, fmt.Errorf("tasks: filesystem %q: an id and an absolute root are required", f.ID)
		}
		t.fs[f.ID] = f
	}
	return t, nil
}

// Supports implements iri.Tasks. Every operation runs except chown, which
// a task running as the user could never perform for anyone else.
func (t *Tasks) Supports(op iri.FilesystemOp) bool {
	return op != iri.OpChown && fsop.Op(op).Valid()
}

// Submit implements iri.Tasks.
func (t *Tasks) Submit(ctx context.Context, p principal.Principal, resourceID string, op iri.FilesystemOp, request any) (string, error) {
	if !t.Supports(op) {
		return "", iri.NotImplemented("", fmt.Sprintf("The %s operation is not supported.", op))
	}
	fs, ok := t.fs[resourceID]
	if !ok {
		return "", iri.NotFound("No filesystem resource %s.", resourceID)
	}
	args, content, err := t.encodeArgs(op, request)
	if err != nil {
		return "", err
	}
	req := fsop.Request{Op: fsop.Op(op), Root: fs.Root, RootDir: fs.RootDir, Limits: t.limits, Args: args}
	reqJSON, err := json.Marshal(req)
	if err != nil {
		return "", fmt.Errorf("encoding %s: %w", fsop.RequestFile, err)
	}
	files := map[string][]byte{fsop.RequestFile: reqJSON}
	if content != nil {
		files[fsop.UploadFile] = content
	}
	nonce, err := newNonce()
	if err != nil {
		return "", err
	}
	cluster, err := t.q.Submit(ctx, p.LocalUser, t.submitFile(op, fs, nonce, args, content != nil), files)
	if err != nil {
		return "", &iri.Error{Status: http.StatusServiceUnavailable, Detail: "The schedd did not accept the task.", Err: err}
	}
	return FormatID(cluster, 0, nonce), nil
}

// encodeArgs turns the request body into fsop's args, and for an upload
// reads the content, refusing it beyond the upload limit.
func (t *Tasks) encodeArgs(op iri.FilesystemOp, request any) (json.RawMessage, []byte, error) {
	if op == iri.OpUpload {
		up, ok := request.(iri.UploadRequest)
		if !ok {
			return nil, nil, fmt.Errorf("tasks: upload request is %T", request)
		}
		limit := t.limits.Upload
		if limit <= 0 {
			limit = fsop.DefaultSizeLimit
		}
		var buf bytes.Buffer
		if up.Content != nil {
			if _, err := io.Copy(&buf, io.LimitReader(up.Content, limit+1)); err != nil {
				return nil, nil, iri.BadRequest("Unreadable file part: %v", err)
			}
		}
		if int64(buf.Len()) > limit {
			return nil, nil, iri.Unprocessable("file", fmt.Sprintf("larger than the upload limit of %d bytes; use the storage resource for larger files", limit))
		}
		args, err := json.Marshal(fsop.UploadRequest{Path: up.Path})
		return args, buf.Bytes(), err
	}
	if !expectedType(op, request) {
		return nil, nil, fmt.Errorf("tasks: %s request is %T", op, request)
	}
	args, err := json.Marshal(request)
	return args, nil, err
}

// expectedType reports whether request has the type iri documents for op.
func expectedType(op iri.FilesystemOp, request any) bool {
	var ok bool
	switch op {
	case iri.OpChmod:
		_, ok = request.(api.PutFileChmodRequest)
	case iri.OpChown:
		_, ok = request.(api.PutFileChownRequest)
	case iri.OpFile:
		_, ok = request.(api.PostFileRequest)
	case iri.OpStat:
		_, ok = request.(api.PostStatRequest)
	case iri.OpMkdir:
		_, ok = request.(api.PostMakeDirRequest)
	case iri.OpSymlink:
		_, ok = request.(api.PostFileSymlinkRequest)
	case iri.OpLs:
		_, ok = request.(api.PostLsRequest)
	case iri.OpHead:
		_, ok = request.(api.PostHeadRequest)
	case iri.OpView:
		_, ok = request.(api.PostViewRequest)
	case iri.OpTail:
		_, ok = request.(api.PostTailRequest)
	case iri.OpChecksum:
		_, ok = request.(api.PostChecksumRequest)
	case iri.OpRm:
		_, ok = request.(api.PostRmRequest)
	case iri.OpCompress:
		_, ok = request.(api.PostCompressRequest)
	case iri.OpExtract:
		_, ok = request.(api.PostExtractRequest)
	case iri.OpMv:
		_, ok = request.(api.PostMoveRequest)
	case iri.OpCp:
		_, ok = request.(api.PostCopyRequest)
	case iri.OpDownload:
		_, ok = request.(api.PostDownloadRequest)
	}
	return ok
}

// submitFile is the task job's submit description.
//
// The job stays in the queue after it completes so its result can be
// fetched from the spool: until the result is read and copied into the ad
// (Get then lets it go once Linger has passed), or until the retention
// passes.
// condor_submit's own remote default keys this on StageOutFinish, which a
// golang-htcondor sandbox download never sets. A held task is removed
// after heldTaskLifetime, including one whose input never arrived.
func (t *Tasks) submitFile(op iri.FilesystemOp, fs Filesystem, nonce string, args []byte, upload bool) string {
	inputs := fsop.RequestFile
	if upload {
		inputs += ", " + fsop.UploadFile
	}
	var b strings.Builder
	line := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	line("universe = local")
	line("executable = %s", t.exe)
	line("transfer_executable = false")
	line("arguments = fsop %s", op)
	line("should_transfer_files = YES")
	line("when_to_transfer_output = ON_EXIT")
	line("transfer_input_files = %s", inputs)
	line("transfer_output_files = %s", fsop.ResultFile)
	line("MY.%s = true", AttrTask)
	line("MY.%s = %q", AttrOp, string(op))
	line("MY.%s = %q", AttrResource, fs.ID)
	line("MY.%s = %q", AttrNonce, nonce)
	line("MY.%s = %q", AttrArgs, base64.StdEncoding.EncodeToString(args))
	line("leave_in_queue = JobStatus == 4 && (time() - ifThenElse(isUndefined(CompletionDate), time(), CompletionDate)) < %d",
		int64(t.retention/time.Second))
	line("periodic_remove = JobStatus == 5 && (time() - EnteredCurrentStatus) > %d", int64(heldTaskLifetime/time.Second))
	line("queue")
	return b.String()
}

// Get implements iri.Tasks.
func (t *Tasks) Get(ctx context.Context, p principal.Principal, taskID string) (api.Task, error) {
	j, err := t.find(ctx, p, taskID)
	if err != nil {
		return api.Task{}, err
	}
	status, res, needResult := state(j)
	if needResult {
		if res, err = t.result(ctx, p.LocalUser, j); err != nil {
			return api.Task{}, err
		}
	}
	return t.task(taskID, j, status, res), nil
}

// List implements iri.Tasks. Results appear only once they are in the job
// ad; a task whose result has not been read yet is listed without one.
func (t *Tasks) List(ctx context.Context, p principal.Principal) ([]api.Task, error) {
	jobs, err := t.q.List(ctx, p.LocalUser, t.now().Add(-t.retention), ListLimit)
	if err != nil {
		return nil, &iri.Error{Status: http.StatusServiceUnavailable, Detail: "Tasks cannot be listed right now.", Err: err}
	}
	jobs = slices.DeleteFunc(jobs, func(j Job) bool {
		return !j.Task || j.Deleted || j.Owner != p.LocalUser || j.Nonce == "" ||
			t.wasDeleted(FormatID(j.Cluster, j.Proc, j.Nonce))
	})
	slices.SortFunc(jobs, func(a, b Job) int {
		if a.Cluster != b.Cluster {
			return a.Cluster - b.Cluster
		}
		return a.Proc - b.Proc
	})
	out := make([]api.Task, 0, len(jobs))
	for i := range jobs {
		j := &jobs[i]
		status, res, needResult := state(j)
		if needResult {
			res = nil
			if j.Result != "" {
				res = decodeResult(j.Result)
			}
		}
		out = append(out, t.task(FormatID(j.Cluster, j.Proc, j.Nonce), j, status, res))
	}
	return out, nil
}

// Delete implements iri.Tasks. A task still in the queue is removed (or,
// once complete, let go) and marked deleted, so it is not found again. A
// task that has already left the queue cannot be changed: its record stays
// in the schedd's history and the message says so.
func (t *Tasks) Delete(ctx context.Context, p principal.Principal, taskID string) (string, error) {
	j, err := t.find(ctx, p, taskID)
	if err != nil {
		return "", err
	}
	if j.InQueue {
		err := t.q.Edit(ctx, p.LocalUser, j.Cluster, j.Proc, map[string]string{
			AttrDeleted:       "true",
			"LeaveJobInQueue": "false",
		})
		switch {
		case err == nil:
			if j.Status != 3 && j.Status != 4 {
				if err := t.q.Remove(ctx, p.LocalUser, j.Cluster, j.Proc, "deleted through the IRI API"); err != nil {
					return "", &iri.Error{Status: http.StatusServiceUnavailable, Detail: "The task could not be removed.", Err: err}
				}
			}
			t.noteDeleted(taskID)
			return fmt.Sprintf("Task %s deleted successfully", taskID), nil
		case !errors.Is(err, ErrGone):
			return "", &iri.Error{Status: http.StatusServiceUnavailable, Detail: "The task could not be deleted.", Err: err}
		}
	}
	return fmt.Sprintf("Task %s had already finished; its record stays in the schedd's history", taskID), nil
}

// find returns p's task taskID, or NotFound.
func (t *Tasks) find(ctx context.Context, p principal.Principal, taskID string) (*Job, error) {
	cluster, proc, nonce, ok := ParseID(taskID)
	if !ok {
		return nil, iri.NotFound("Task %s not found", taskID)
	}
	j, err := t.q.Find(ctx, p.LocalUser, cluster, proc, nonce)
	if err != nil {
		return nil, &iri.Error{Status: http.StatusServiceUnavailable, Detail: "The task cannot be read right now.", Err: err}
	}
	if j == nil || !j.Task || j.Deleted || j.Nonce != nonce || j.Owner != p.LocalUser || t.wasDeleted(taskID) {
		return nil, iri.NotFound("Task %s not found", taskID)
	}
	return j, nil
}

func (t *Tasks) noteDeleted(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	for k, at := range t.deleted {
		if now.Sub(at) > deletedMemory {
			delete(t.deleted, k)
		}
	}
	t.deleted[id] = now
}

func (t *Tasks) wasDeleted(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	at, ok := t.deleted[id]
	return ok && t.now().Sub(at) <= deletedMemory
}

// state maps a task job to the task's status. When the result must come
// from the job's output, needResult is true; otherwise res is the result,
// if there is one.
func state(j *Job) (status api.TaskStatus, res *map[string]any, needResult bool) {
	switch j.Status {
	case 1:
		return api.TaskStatusPending, nil, false
	case 2, 6, 7:
		return api.TaskStatusActive, nil, false
	case 5:
		if j.HoldCode == spoolHoldCode {
			return api.TaskStatusPending, nil, false
		}
		return api.TaskStatusFailed, output("Error: the task could not run: " + j.HoldReason), false
	case 3:
		if strings.Contains(j.RemoveReason, "PeriodicRemove") {
			why := j.HoldReason
			if why == "" {
				why = j.LastHoldReason
			}
			if why == "" {
				why = j.RemoveReason
			}
			return api.TaskStatusFailed, output("Error: the task could not run: " + why), false
		}
		return api.TaskStatusCanceled, nil, false
	case 4:
		if j.ExitBySignal {
			return api.TaskStatusFailed, output(fmt.Sprintf("Error: the task was killed by signal %d", j.ExitSignal)), false
		}
		if j.ExitCode == fsop.ExitOK {
			return api.TaskStatusCompleted, nil, true
		}
		return api.TaskStatusFailed, nil, true
	}
	return api.TaskStatusPending, nil, false
}

// result returns a finished task's result.json: from the ad if it is
// there, else from the spool, after which a small result is copied into
// the ad and the job is let go.
func (t *Tasks) result(ctx context.Context, user string, j *Job) (*map[string]any, error) {
	if j.Result != "" {
		return decodeResult(j.Result), nil
	}
	if !j.InQueue {
		return expired(j), nil
	}
	raw, err := t.q.Fetch(ctx, user, j.Cluster, j.Proc, fsop.ResultFile)
	switch {
	case errors.Is(err, ErrGone):
		// It left the queue after it was read; another request may have
		// copied the result into the ad on the way out.
		again, ferr := t.q.Find(ctx, user, j.Cluster, j.Proc, j.Nonce)
		if ferr == nil && again != nil && again.Result != "" {
			return decodeResult(again.Result), nil
		}
		return expired(j), nil
	case errors.Is(err, ErrNoFile):
		return output(fmt.Sprintf("Error: the task left no result (exit code %d)", j.ExitCode)), nil
	case err != nil:
		return nil, &iri.Error{Status: http.StatusServiceUnavailable, Detail: "The task's result cannot be read right now.", Err: err}
	}
	res := parseResult(raw)
	if len(raw) <= InlineResultLimit {
		err := t.q.Edit(ctx, user, j.Cluster, j.Proc, map[string]string{
			AttrResult:        `"` + base64.StdEncoding.EncodeToString(raw) + `"`,
			"LeaveJobInQueue": t.leaveAfterRead(),
		})
		if err != nil && !errors.Is(err, ErrGone) {
			t.log.WarnContext(ctx, "task result not copied into the job ad", "job", fmt.Sprintf("%d.%d", j.Cluster, j.Proc), "error", err)
		}
	}
	return res, nil
}

// leaveAfterRead is the LeaveJobInQueue expression set once a result is
// in the job ad: true until Linger has passed. The schedd re-evaluates it
// on each periodic pass.
func (t *Tasks) leaveAfterRead() string {
	return fmt.Sprintf("time() < %d", t.now().Add(t.linger).Unix())
}

func (t *Tasks) task(id string, j *Job, status api.TaskStatus, res *map[string]any) api.Task {
	args := map[string]any{}
	if raw, err := base64.StdEncoding.DecodeString(j.Args); err == nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			args = map[string]any{}
		}
	}
	return api.Task{
		Id:      id,
		Status:  &status,
		Result:  res,
		Command: &api.TaskCommand{Router: "filesystem", Command: j.Op, Args: args},
	}
}

func output(msg string) *map[string]any {
	m := map[string]any{"output": msg}
	return &m
}

func expired(j *Job) *map[string]any {
	return output(fmt.Sprintf("Error: the task's result is no longer available (exit code %d)", j.ExitCode))
}

func decodeResult(b64 string) *map[string]any {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return output("Error: the stored result is unreadable")
	}
	return parseResult(raw)
}

// parseResult reads result.json, which fsop always writes as an object
// with an "output" member.
func parseResult(raw []byte) *map[string]any {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return output("Error: the task wrote an unreadable result")
	}
	return &m
}

var idRE = regexp.MustCompile(`^([0-9]{1,10})\.([0-9]{1,10})-([0-9a-f]{32})$`)

// FormatID is the task id of job cluster.proc with the given nonce.
func FormatID(cluster, proc int, nonce string) string {
	return fmt.Sprintf("%d.%d-%s", cluster, proc, nonce)
}

// ParseID splits a task id; ok is false for anything FormatID would not
// produce.
func ParseID(id string) (cluster, proc int, nonce string, ok bool) {
	m := idRE.FindStringSubmatch(id)
	if m == nil {
		return 0, 0, "", false
	}
	c, err1 := strconv.Atoi(m[1])
	p, err2 := strconv.Atoi(m[2])
	if err1 != nil || err2 != nil || c <= 0 {
		return 0, 0, "", false
	}
	// One spelling per task: "012.0-..." is not an id for 12.0, so a
	// deletion remembered by id covers every request for the task.
	if FormatID(c, p, m[3]) != id {
		return 0, 0, "", false
	}
	return c, p, m[3], true
}

func newNonce() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("tasks: random nonce: %w", err)
	}
	return hex.EncodeToString(b), nil
}
