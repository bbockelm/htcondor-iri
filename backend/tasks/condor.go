package tasks

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"testing/fstest"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/dbmirror"

	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/fsop"
	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
)

// Tables of htcondordb in ScheddSync mode.
const (
	tableJobs    = "jobs"
	tableHistory = "history"
)

// maxSandbox bounds a task's downloaded spool: result.json, at most
// fsop.MaxResultSize (New refuses limits whose results could be larger),
// plus room for the job's output and error files.
const maxSandbox = fsop.MaxResultSize + 4<<20

// jobAttrs is the projection every read uses.
var jobAttrs = []string{
	"ClusterId", "ProcId", "Owner", "JobStatus", "HoldReason", "HoldReasonCode", "LastHoldReason",
	"RemoveReason", "ExitCode", "ExitBySignal", "ExitSignal",
	AttrTask, AttrOp, AttrResource, AttrNonce, AttrArgs, AttrResult, AttrDeleted,
}

// CondorQueue is a Queue on a condor.Conn: schedd operations as the user,
// reads from the htcondordb mirror when there is one, and from the schedd
// for a job the mirror has not seen yet.
type CondorQueue struct {
	conn *condor.Conn
	log  *slog.Logger
}

// NewCondorQueue returns a CondorQueue. log nil means slog.Default().
func NewCondorQueue(conn *condor.Conn, log *slog.Logger) *CondorQueue {
	if log == nil {
		log = slog.Default()
	}
	return &CondorQueue{conn: conn, log: log}
}

var _ Queue = (*CondorQueue)(nil)

// schedd waits for room for one schedd operation (EnterSchedd) and
// returns the user's context, the schedd and the function that ends the
// operation.
func (c *CondorQueue) schedd(ctx context.Context, user string) (context.Context, *htcondor.Schedd, func(), error) {
	done, err := c.conn.EnterSchedd(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	uctx, err := c.conn.AsUser(ctx, user)
	if err == nil {
		var s *htcondor.Schedd
		if s, err = c.conn.Schedd(ctx); err == nil {
			return uctx, s, done, nil
		}
	}
	done()
	return nil, nil, nil, err
}

// Submit implements Queue with SubmitRemote, spooling the files, then a
// reschedule so the local-universe job starts without waiting for the
// schedd's next cycle.
func (c *CondorQueue) Submit(ctx context.Context, user, submitFile string, files map[string][]byte) (int, error) {
	uctx, s, done, err := c.schedd(ctx, user)
	if err != nil {
		return 0, err
	}
	defer done()
	cluster, procAds, err := s.SubmitRemote(uctx, submitFile)
	if err != nil {
		return 0, fmt.Errorf("submit: %w", err)
	}
	mfs := fstest.MapFS{}
	for name, data := range files {
		mfs[name] = &fstest.MapFile{Data: data, Mode: 0o644}
	}
	if err := s.SpoolJobFilesFromFS(uctx, procAds, mfs); err != nil {
		if _, rerr := s.RemoveJobsByID(uctx, []string{fmt.Sprintf("%d.0", cluster)}, "task input could not be spooled"); rerr != nil {
			c.log.WarnContext(ctx, "task job left held after a failed spool", "job", fmt.Sprintf("%d.0", cluster), "error", rerr)
		}
		return 0, fmt.Errorf("spooling the input of %d.0: %w", cluster, err)
	}
	if err := s.RescheduleWithOptions(uctx, &htcondor.RescheduleOptions{Force: true}); err != nil {
		c.log.WarnContext(ctx, "reschedule after a task submit failed; the task starts on the schedd's next cycle", "error", err)
	}
	return cluster, nil
}

// Find implements Queue. A task the mirror shows settled (finished, or
// held for a reason other than spooling) is answered from the mirror. One
// it does not have yet, or shows still pending or running, is read from
// the schedd: the mirror trails the schedd's status changes by seconds,
// which a task lasting about one second would otherwise spend waiting.
func (c *CondorQueue) Find(ctx context.Context, user string, cluster, proc int, nonce string) (*Job, error) {
	cons := fmt.Sprintf(`ClusterId == %d && ProcId == %d && %s == %q`, cluster, proc, AttrNonce, nonce)
	var mirrorErr error
	var unsettled *Job
	if m := c.conn.Mirror(); m != nil {
		for _, table := range []string{tableJobs, tableHistory} {
			ads, err := mirrorQuery(ctx, m, c.conn.MirrorGate(), table, cons, jobAttrs, 1)
			if err != nil {
				mirrorErr = err
				break
			}
			if len(ads) > 0 {
				j := jobOf(ads[0], table == tableJobs)
				if !j.InQueue || settled(j) {
					return j, nil
				}
				unsettled = j
				break
			}
		}
	}
	uctx, s, done, err := c.schedd(ctx, user)
	if err != nil {
		return nil, err
	}
	defer done()
	ads, _, err := s.QueryWithOptions(uctx, cons, &htcondor.QueryOptions{Projection: jobAttrs, Limit: 1})
	if err != nil {
		return nil, fmt.Errorf("schedd query: %w", errors.Join(err, mirrorErr))
	}
	if len(ads) > 0 {
		return jobOf(ads[0], true), nil
	}
	if unsettled != nil {
		// It left the queue after the mirror read; the mirror's history
		// will have it on a later read.
		return unsettled, nil
	}
	if c.conn.Mirror() == nil {
		hist, err := s.QueryHistoryWithOptions(uctx, cons, &htcondor.HistoryQueryOptions{Projection: jobAttrs, Limit: 1, Backwards: true})
		if err != nil {
			return nil, fmt.Errorf("schedd history: %w", err)
		}
		if len(hist) > 0 {
			return jobOf(hist[0], false), nil
		}
		return nil, nil
	}
	if mirrorErr != nil {
		return nil, fmt.Errorf("htcondordb: %w", mirrorErr)
	}
	return nil, nil
}

// List implements Queue.
func (c *CondorQueue) List(ctx context.Context, user string, since time.Time, limit int) ([]Job, error) {
	cons := fmt.Sprintf(`Owner == %q && %s == true && %s =!= true`, user, AttrTask, AttrDeleted)
	hcons := fmt.Sprintf(`%s && QDate > %d`, cons, since.Unix())
	var queue, hist []*classad.ClassAd
	if m := c.conn.Mirror(); m != nil {
		var err error
		if queue, err = mirrorQuery(ctx, m, c.conn.MirrorGate(), tableJobs, cons, jobAttrs, limit); err != nil {
			return nil, fmt.Errorf("htcondordb: %w", err)
		}
		if hist, err = mirrorQuery(ctx, m, c.conn.MirrorGate(), tableHistory, hcons, jobAttrs, limit); err != nil {
			return nil, fmt.Errorf("htcondordb: %w", err)
		}
	} else {
		uctx, s, done, err := c.schedd(ctx, user)
		if err != nil {
			return nil, err
		}
		defer done()
		if queue, _, err = s.QueryWithOptions(uctx, cons, &htcondor.QueryOptions{Projection: jobAttrs, Limit: limit}); err != nil {
			return nil, fmt.Errorf("schedd query: %w", err)
		}
		if hist, err = s.QueryHistoryWithOptions(uctx, hcons, &htcondor.HistoryQueryOptions{Projection: jobAttrs, Limit: limit, Backwards: true}); err != nil {
			return nil, fmt.Errorf("schedd history: %w", err)
		}
	}
	seen := map[[2]int]bool{}
	var out []Job
	add := func(ads []*classad.ClassAd, inQueue bool) {
		for _, ad := range ads {
			j := jobOf(ad, inQueue)
			k := [2]int{j.Cluster, j.Proc}
			if seen[k] || len(out) >= limit {
				continue
			}
			seen[k] = true
			out = append(out, *j)
		}
	}
	add(queue, true)
	add(hist, false)
	return out, nil
}

// Fetch implements Queue: the job's spool over cedar (TRANSFER_DATA).
func (c *CondorQueue) Fetch(ctx context.Context, user string, cluster, proc int, name string) ([]byte, error) {
	uctx, s, done, err := c.schedd(ctx, user)
	if err != nil {
		return nil, err
	}
	defer done()
	var buf bytes.Buffer
	jobs := -1
	cons := fmt.Sprintf(`ClusterId == %d && ProcId == %d && Owner == %q`, cluster, proc, user)
	errc := s.ReceiveJobSandboxWithOptions(uctx, cons, &buf, htcondor.SandboxOptions{
		OnJobCount: func(n int) error {
			jobs = n
			if n == 0 {
				return ErrGone
			}
			return nil
		},
		OnPreamble: func(size int64, known bool) error {
			if known && size > maxSandbox {
				return fmt.Errorf("sandbox of %d bytes is larger than %d", size, maxSandbox)
			}
			return nil
		},
	})
	if err := <-errc; err != nil {
		if errors.Is(err, ErrGone) {
			return nil, ErrGone
		}
		return nil, fmt.Errorf("receiving the sandbox of %d.%d: %w", cluster, proc, err)
	}
	if jobs != 1 {
		return nil, fmt.Errorf("sandbox constraint matched %d jobs", jobs)
	}
	tr := tar.NewReader(&buf)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil, ErrNoFile
		}
		if err != nil {
			return nil, fmt.Errorf("reading the sandbox of %d.%d: %w", cluster, proc, err)
		}
		if path.Base(h.Name) == name && h.Typeflag == tar.TypeReg {
			return io.ReadAll(io.LimitReader(tr, maxSandbox))
		}
	}
}

// Edit implements Queue.
func (c *CondorQueue) Edit(ctx context.Context, user string, cluster, proc int, attrs map[string]string) error {
	uctx, s, done, err := c.schedd(ctx, user)
	if err != nil {
		return err
	}
	defer done()
	if err := s.EditJob(uctx, cluster, proc, attrs, nil); err != nil {
		if c.gone(uctx, s, cluster, proc) {
			return ErrGone
		}
		return err
	}
	return nil
}

// Remove implements Queue. A job already removed or completed is not an
// error.
func (c *CondorQueue) Remove(ctx context.Context, user string, cluster, proc int, reason string) error {
	uctx, s, done, err := c.schedd(ctx, user)
	if err != nil {
		return err
	}
	defer done()
	res, err := s.RemoveJobsByID(uctx, []string{fmt.Sprintf("%d.%d", cluster, proc)}, reason)
	if err != nil {
		return err
	}
	switch {
	case res.Success > 0, res.AlreadyDone > 0, res.BadStatus > 0:
		return nil
	case res.NotFound > 0:
		return ErrGone
	case res.PermissionDenied > 0:
		return fmt.Errorf("the schedd refused to remove %d.%d: permission denied", cluster, proc)
	}
	return fmt.Errorf("the schedd did not remove %d.%d (%+v)", cluster, proc, *res)
}

// settled reports whether a job's state no longer changes by itself.
func settled(j *Job) bool {
	return j.Status == 3 || j.Status == 4 || (j.Status == 5 && j.HoldCode != spoolHoldCode)
}

// gone reports whether the job is certainly not in the queue.
func (c *CondorQueue) gone(ctx context.Context, s *htcondor.Schedd, cluster, proc int) bool {
	ads, _, err := s.QueryWithOptions(ctx, fmt.Sprintf("ClusterId == %d && ProcId == %d", cluster, proc),
		&htcondor.QueryOptions{Projection: []string{"ClusterId"}, Limit: 1})
	return err == nil && len(ads) == 0
}

// mirrorQuery reads rows of one htcondordb table. Both tables answer
// QueryRawProject with rows in old ClassAd syntax.
// gate bounds the call (nil: no bound).
func mirrorQuery(ctx context.Context, loc *dbmirror.Locator, gate *ratelimit.Gate, table, constraint string, attrs []string, limit int) ([]*classad.ClassAd, error) {
	done, err := gate.Enter(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	dbc, release, _, err := loc.Client(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rows, err := dbc.QueryRawProject(ctx, table, constraint, attrs, limit)
	if err != nil {
		return nil, err
	}
	ads := make([]*classad.ClassAd, 0, len(rows))
	for _, r := range rows {
		ad, err := classad.ParseOld(r)
		if err != nil {
			return nil, fmt.Errorf("parsing a %s row: %w", table, err)
		}
		ads = append(ads, ad)
	}
	return ads, nil
}

// jobOf reads a Job from an ad.
func jobOf(ad *classad.ClassAd, inQueue bool) *Job {
	str := func(a string) string { v, _ := ad.EvaluateAttrString(a); return v }
	num := func(a string) int { v, _ := ad.EvaluateAttrInt(a); return int(v) }
	flag := func(a string) bool { v, ok := ad.EvaluateAttrBool(a); return ok && v }
	return &Job{
		Cluster:        num("ClusterId"),
		Proc:           num("ProcId"),
		Owner:          str("Owner"),
		Status:         num("JobStatus"),
		HoldReason:     str("HoldReason"),
		HoldCode:       num("HoldReasonCode"),
		LastHoldReason: str("LastHoldReason"),
		RemoveReason:   str("RemoveReason"),
		ExitCode:       num("ExitCode"),
		ExitBySignal:   flag("ExitBySignal"),
		ExitSignal:     num("ExitSignal"),
		Task:           flag(AttrTask),
		Op:             str(AttrOp),
		Resource:       str(AttrResource),
		Nonce:          str(AttrNonce),
		Args:           str(AttrArgs),
		Result:         str(AttrResult),
		Deleted:        flag(AttrDeleted),
		InQueue:        inQueue,
	}
}
