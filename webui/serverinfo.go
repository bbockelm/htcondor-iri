package webui

import (
	"context"
	"net/http"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"
)

// About is what the server info page reports beyond the web interface's
// own options.
type About struct {
	// Version is the server's release version.
	Version string
	// Started is when the server process started; zero: unknown.
	Started time.Time
	// Backend is AP or CE; Topology is COLOCATED or REMOTE.
	Backend  string
	Topology string
	// Schedd returns the schedd's name and its CondorVersion string; nil:
	// none is known.
	Schedd func(ctx context.Context) (name, version string, err error)
	// JobQueue returns htcondordb's report of how far its copy of the job
	// queue, which the activity pages read, trails the schedd; nil: there
	// is no htcondordb.
	JobQueue func(ctx context.Context) (Freshness, error)
	// BehindAfter is the lag above which the job list is reported behind
	// (default 30 seconds).
	BehindAfter time.Duration
}

// Freshness is htcondordb's own report of its copy of the schedd, as of
// the advertisement the server last read.
type Freshness struct {
	// Name and Address are htcondordb's.
	Name    string
	Address string
	// Schedd and ScheddAddress are the schedd it mirrors; empty when it
	// does not say.
	Schedd        string
	ScheddAddress string
	// JobQueueReported: htcondordb reports mirroring a schedd's job queue
	// at all; without it the rest of the job queue fields mean nothing.
	JobQueueReported bool
	// CaughtUp: it had read the whole job queue log at its last poll.
	CaughtUp bool
	// SecondsSinceSync is the job queue's lag at its last advertisement.
	SecondsSinceSync int64
	// LagBytes is the unread tail of the job queue log; LagReported says
	// whether htcondordb reported it.
	LagBytes    int64
	LagReported bool
	// The same for the history of jobs that left the queue.
	HistoryReported         bool
	HistorySecondsSinceSync int64
	HistoryLagBytes         int64
	HistoryLagReported      bool
	// HistoryGap: htcondordb reports history it may have missed.
	HistoryGap bool
}

// Job list states the info page reports.
const (
	jobListCurrent     = "current"
	jobListBehind      = "behind"
	jobListUnknown     = "unknown"
	jobListUnavailable = "unavailable"
	jobListNone        = "none"
)

// defaultBehindAfter is About.BehindAfter's default.
const defaultBehindAfter = 30 * time.Second

// aboutTimeout bounds the info page's reads of the schedd and htcondordb.
const aboutTimeout = 10 * time.Second

// buildInfo is what the binary records of its own build.
type buildInfo struct {
	version    string
	revision   string
	commitTime time.Time
	modified   bool
	goVersion  string
}

var readBuild = sync.OnceValue(func() buildInfo {
	b := buildInfo{goVersion: runtime.Version()}
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return b
	}
	b.version = bi.Main.Version
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			b.revision = s.Value
		case "vcs.time":
			b.commitTime, _ = time.Parse(time.RFC3339, s.Value)
		case "vcs.modified":
			b.modified = s.Value == "true"
		}
	}
	return b
})

// ServerInfo is the answer of /web/api/server.
type ServerInfo struct {
	Version       string `json:"version"`
	Commit        string `json:"commit,omitempty"`
	CommitTime    int64  `json:"commit_time,omitempty"`
	Modified      bool   `json:"modified,omitempty"`
	GoVersion     string `json:"go_version"`
	StartedAt     int64  `json:"started_at,omitempty"`
	UptimeSeconds int64  `json:"uptime_seconds,omitempty"`

	Facility string `json:"facility"`
	Backend  string `json:"backend,omitempty"`
	Topology string `json:"topology,omitempty"`
	// Schedd is the schedd's name and HTCondor version; nil when unknown.
	Schedd  *ScheddInfo `json:"schedd,omitempty"`
	JobList JobList     `json:"job_list"`
	// Mirror is htcondordb's report in full, for administrators only.
	Mirror *MirrorDetail `json:"mirror,omitempty"`
	// Errors names the parts that could not be read: "unavailable".
	Errors map[string]string `json:"errors"`
}

// ScheddInfo is the schedd the server submits to.
type ScheddInfo struct {
	Name            string `json:"name,omitempty"`
	HTCondorVersion string `json:"htcondor_version,omitempty"`
}

// JobList is how current the job lists of the activity pages are.
type JobList struct {
	// State is current, behind, unknown (htcondordb does not report it),
	// unavailable (cannot be read now) or none (no htcondordb).
	State string `json:"state"`
	// SecondsBehind is the lag htcondordb last reported.
	SecondsBehind *int64 `json:"seconds_behind,omitempty"`
	// BehindAfter is the lag above which State is behind.
	BehindAfter int64 `json:"behind_after_seconds"`
}

// MirrorDetail is htcondordb's report for administrators.
type MirrorDetail struct {
	Name          string `json:"name,omitempty"`
	Address       string `json:"address,omitempty"`
	Schedd        string `json:"schedd,omitempty"`
	ScheddAddress string `json:"schedd_address,omitempty"`
	// OtherSchedd: it mirrors a schedd other than the server's.
	OtherSchedd bool `json:"other_schedd,omitempty"`
	// BytesBehind is the unread tail of the job queue log, when reported.
	BytesBehind *int64        `json:"bytes_behind,omitempty"`
	History     *MirrorTables `json:"history,omitempty"`
	// Error is why htcondordb could not be read.
	Error string `json:"error,omitempty"`
}

// MirrorTables is htcondordb's report of one copied table.
type MirrorTables struct {
	SecondsBehind int64  `json:"seconds_behind"`
	BytesBehind   *int64 `json:"bytes_behind,omitempty"`
	Gap           bool   `json:"gap,omitempty"`
}

// jobListState is the state of the job list for f.
func jobListState(f Freshness, behindAfter time.Duration) string {
	switch {
	case !f.JobQueueReported:
		return jobListUnknown
	case !f.CaughtUp && f.LagReported && f.LagBytes > 0:
		return jobListBehind
	case time.Duration(f.SecondsSinceSync)*time.Second > behindAfter:
		return jobListBehind
	default:
		return jobListCurrent
	}
}

// condorVersion is the version in a CondorVersion string
// ("$CondorVersion: 25.0.1 2025-06-01 BuildID: 1 $" gives
// "25.0.1 2025-06-01 BuildID: 1"), or s as it is.
func condorVersion(s string) string {
	s = strings.TrimSpace(s)
	if rest, ok := strings.CutPrefix(s, "$CondorVersion:"); ok {
		return strings.TrimSpace(strings.TrimSuffix(rest, "$"))
	}
	return s
}

// handleServer answers what the server info page shows: the build, the
// facility, the schedd and how current the job lists are; and, for an
// administrator, htcondordb's report in full.
func (s *Server) handleServer(w http.ResponseWriter, r *http.Request, sess *session) {
	a := s.o.About
	b := readBuild()
	now := s.now()
	out := ServerInfo{
		Version:   a.Version,
		Commit:    b.revision,
		Modified:  b.modified,
		GoVersion: b.goVersion,
		Facility:  s.o.Facility,
		Backend:   a.Backend,
		Topology:  a.Topology,
		Errors:    map[string]string{},
	}
	if out.Version == "" {
		out.Version = b.version
	}
	if !b.commitTime.IsZero() {
		out.CommitTime = b.commitTime.Unix()
	}
	if !a.Started.IsZero() {
		out.StartedAt = a.Started.Unix()
		out.UptimeSeconds = max(0, int64(now.Sub(a.Started)/time.Second))
	}
	behindAfter := a.BehindAfter
	if behindAfter <= 0 {
		behindAfter = defaultBehindAfter
	}
	out.JobList = JobList{State: jobListNone, BehindAfter: int64(behindAfter / time.Second)}
	admin := s.isAdmin(sess.p.LocalUser)

	ctx, cancel := context.WithTimeout(r.Context(), aboutTimeout)
	defer cancel()
	var wg sync.WaitGroup
	var fresh Freshness
	var freshErr error
	if a.Schedd != nil {
		wg.Go(func() {
			name, version, err := a.Schedd(ctx)
			if err != nil {
				s.log.WarnContext(ctx, "web server info: schedd read failed", "error", err)
				out.Errors["schedd"] = "unavailable"
			}
			if name != "" || version != "" {
				out.Schedd = &ScheddInfo{Name: name, HTCondorVersion: condorVersion(version)}
			}
		})
	}
	if a.JobQueue != nil {
		wg.Go(func() { fresh, freshErr = a.JobQueue(ctx) })
	}
	wg.Wait()

	if a.JobQueue == nil {
		writeJSON(w, http.StatusOK, out)
		return
	}
	var detail *MirrorDetail
	if admin {
		detail = &MirrorDetail{}
	}
	if freshErr != nil {
		s.log.WarnContext(ctx, "web server info: htcondordb read failed", "error", freshErr)
		out.JobList.State = jobListUnavailable
		out.Errors["job_list"] = "unavailable"
		if detail != nil {
			detail.Error = freshErr.Error()
		}
	} else {
		out.JobList.State = jobListState(fresh, behindAfter)
		if fresh.JobQueueReported {
			lag := fresh.SecondsSinceSync
			out.JobList.SecondsBehind = &lag
		}
		if detail != nil {
			detail.Name, detail.Address = fresh.Name, fresh.Address
			detail.Schedd, detail.ScheddAddress = fresh.Schedd, fresh.ScheddAddress
			if out.Schedd != nil && out.Schedd.Name != "" && fresh.Schedd != "" {
				detail.OtherSchedd = !strings.EqualFold(out.Schedd.Name, fresh.Schedd)
			}
			if fresh.JobQueueReported && fresh.LagReported {
				n := fresh.LagBytes
				detail.BytesBehind = &n
			}
			if fresh.HistoryReported {
				h := &MirrorTables{SecondsBehind: fresh.HistorySecondsSinceSync, Gap: fresh.HistoryGap}
				if fresh.HistoryLagReported {
					n := fresh.HistoryLagBytes
					h.BytesBehind = &n
				}
				detail.History = h
			}
		}
	}
	out.Mirror = detail
	writeJSON(w, http.StatusOK, out)
}
