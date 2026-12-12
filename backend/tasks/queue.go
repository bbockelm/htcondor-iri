package tasks

import (
	"context"
	"errors"
	"time"
)

// Job attributes a task job carries.
const (
	AttrTask     = "IriTask"        // true on every task job
	AttrOp       = "IriTaskOp"      // the operation id
	AttrResource = "IriResource"    // the filesystem resource id
	AttrNonce    = "IriTaskNonce"   // the random part of the task id
	AttrArgs     = "IriTaskArgs"    // the request body, JSON in standard base64
	AttrResult   = "IriTaskResult"  // result.json in standard base64, once read
	AttrDeleted  = "IriTaskDeleted" // true once the task is deleted
)

// Job is what Tasks reads from one task job's ad.
type Job struct {
	Cluster, Proc int
	Owner         string
	// Status is JobStatus: 1 idle, 2 running, 3 removed, 4 completed,
	// 5 held, 6 transferring output, 7 suspended.
	Status         int
	HoldReason     string
	HoldCode       int
	LastHoldReason string
	RemoveReason   string
	ExitCode       int
	ExitBySignal   bool
	ExitSignal     int

	Task     bool
	Op       string
	Resource string
	Nonce    string
	Args     string
	Result   string
	Deleted  bool

	// InQueue is true when the job was read from the queue, false when
	// from history.
	InQueue bool
}

// Queue is what Tasks needs from the schedd and its mirror. Every method
// acts as the local user named, except that reads may come from the
// htcondordb mirror under the server's own identity; the caller checks
// ownership.
type Queue interface {
	// Submit submits submitFile, spools files into the new job's
	// sandbox, and asks the schedd to start it promptly. It returns the
	// cluster id; the job is proc 0.
	Submit(ctx context.Context, user, submitFile string, files map[string][]byte) (cluster int, err error)

	// Find returns the task job cluster.proc whose IriTaskNonce is nonce,
	// from the queue or else from history, or nil when there is none.
	Find(ctx context.Context, user string, cluster, proc int, nonce string) (*Job, error)

	// List returns user's task jobs: those in the queue, and those in
	// history that were submitted after since. At most limit.
	List(ctx context.Context, user string, since time.Time, limit int) ([]Job, error)

	// Fetch returns the file name from the job's spooled sandbox. A job
	// that is no longer in the queue is ErrGone; a sandbox without the
	// file is ErrNoFile.
	Fetch(ctx context.Context, user string, cluster, proc int, name string) ([]byte, error)

	// Edit sets attributes, given as ClassAd expressions, on the job. A job
	// no longer in the queue is ErrGone.
	Edit(ctx context.Context, user string, cluster, proc int, attrs map[string]string) error

	// Remove removes the job from the queue.
	Remove(ctx context.Context, user string, cluster, proc int, reason string) error
}

// Errors a Queue returns.
var (
	// ErrGone is a job that has left the queue.
	ErrGone = errors.New("the job is no longer in the queue")
	// ErrNoFile is a sandbox without the file asked for.
	ErrNoFile = errors.New("the file is not in the job's sandbox")
)
