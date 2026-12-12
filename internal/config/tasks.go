package config

import (
	"path/filepath"
	"strconv"
	"time"

	"github.com/bbockelm/htcondor-iri/fsop"
)

// DefaultTaskSizeLimit is the IRI specification's limit for view, download
// and upload, in bytes.
const DefaultTaskSizeLimit int64 = 5 * 1024 * 1024

// Tasks configures the filesystem task jobs (IRI_TASK_*).
type Tasks struct {
	// Executable (IRI_TASK_EXECUTABLE) is the htcondor-iri binary as the
	// schedd host sees it; task jobs run `<Executable> fsop <op>`.
	// Default /usr/sbin/htcondor-iri.
	Executable string
	// Retention (IRI_TASK_RETENTION, seconds, default 86400) is how long a
	// finished task whose result has not been moved into its job ad stays
	// in the queue, and how far back the task listing reaches.
	Retention time.Duration
	// Linger (IRI_TASK_LINGER, seconds, default 300) is how long a
	// finished task stays in the queue once its result has been read
	// into the job ad, so that it can still be deleted.
	Linger time.Duration
	// Size limits in bytes. IRI_TASK_SIZE_LIMIT (default 5242880) sets
	// all five; IRI_TASK_<OP>_SIZE_LIMIT overrides one (OP is VIEW, HEAD,
	// TAIL, DOWNLOAD or UPLOAD).
	ViewLimit, HeadLimit, TailLimit, DownloadLimit, UploadLimit int64
	// LsEntries (IRI_TASK_LS_LIMIT, default 100000) bounds the entries
	// one ls returns.
	LsEntries int
}

func (r *reader) tasks() Tasks {
	t := Tasks{Executable: r.str("IRI_TASK_EXECUTABLE", "/usr/sbin/htcondor-iri")}
	if !filepath.IsAbs(t.Executable) {
		r.errf("IRI_TASK_EXECUTABLE", "%q is not an absolute path", t.Executable)
	}
	t.Retention = time.Duration(r.positive("IRI_TASK_RETENTION", 86400)) * time.Second
	t.Linger = time.Duration(r.positive("IRI_TASK_LINGER", 300)) * time.Second
	all := r.positive("IRI_TASK_SIZE_LIMIT", DefaultTaskSizeLimit)
	t.ViewLimit = r.positive("IRI_TASK_VIEW_SIZE_LIMIT", all)
	t.HeadLimit = r.positive("IRI_TASK_HEAD_SIZE_LIMIT", all)
	t.TailLimit = r.positive("IRI_TASK_TAIL_SIZE_LIMIT", all)
	t.DownloadLimit = r.positive("IRI_TASK_DOWNLOAD_SIZE_LIMIT", all)
	t.UploadLimit = r.positive("IRI_TASK_UPLOAD_SIZE_LIMIT", all)
	// A task's result is read back through a bounded spool fetch: the
	// content of view, head and tail (JSON-escaped) and of download
	// (base64) must fit fsop.MaxResultSize.
	for _, l := range []struct {
		op       string
		v, limit int64
	}{
		{"VIEW", t.ViewLimit, fsop.MaxContentLimit},
		{"HEAD", t.HeadLimit, fsop.MaxContentLimit},
		{"TAIL", t.TailLimit, fsop.MaxContentLimit},
		{"DOWNLOAD", t.DownloadLimit, fsop.MaxDownloadLimit},
	} {
		if l.v > l.limit {
			r.errf("IRI_TASK_"+l.op+"_SIZE_LIMIT", "%d is over %d, the most whose result a task can return (set through IRI_TASK_%s_SIZE_LIMIT or IRI_TASK_SIZE_LIMIT)", l.v, l.limit, l.op)
		}
	}
	t.LsEntries = int(r.positive("IRI_TASK_LS_LIMIT", 100000))
	return t
}

// positive reads a positive integer knob.
func (r *reader) positive(knob string, def int64) int64 {
	raw := r.str(knob, "")
	if raw == "" {
		return def
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		r.errf(knob, "must be a positive integer, not %q", raw)
		return def
	}
	return v
}
