package webui

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/golang-htcondor/webapi/ownerscope"

	"github.com/bbockelm/htcondor-iri/backend/jobspec"
	"github.com/bbockelm/htcondor-iri/backend/tasks"
	"github.com/bbockelm/htcondor-iri/internal/metrics"
)

// Hours supplies the hour-by-hour counts the server keeps of itself: the
// metrics persister.
type Hours interface {
	// Hours returns the buckets from since on, every server instance's
	// added together, oldest first.
	Hours(ctx context.Context, since time.Time) ([]metrics.Bucket, error)
	// Instances lists the server instances that keep counts.
	Instances(ctx context.Context) ([]metrics.InstanceInfo, error)
	// UserHours returns user's files moved through the API, hour by
	// hour from since on.
	UserHours(ctx context.Context, user string, since time.Time) ([]metrics.UserBucket, error)
}

// Dashboard windows and limits.
const (
	day  = 24 * time.Hour
	week = 7 * day
	// maxDashboardRows bounds each table read of a dashboard.
	maxDashboardRows = 50000
	// adminDashboardTTL is how long an admin dashboard is reused.
	adminDashboardTTL = 30 * time.Second
	// rateMinutes is the span of the admin dashboard's request rates.
	rateMinutes = 5
)

// dashboardAttrs is the projection of the dashboards' reads.
var dashboardAttrs = []string{
	"ClusterId", "ProcId", "QDate", "GlobalJobId", "Owner", "JobStatus", "EnteredCurrentStatus",
	"HoldReason", "HoldReasonCode", "HoldReasonSubCode", "ExitCode", "ExitBySignal", "ExitSignal",
	historyOrderAttr, "CompletionDate", "RemoteWallClockTime", "RequestCpus", "BytesSent", "BytesRecvd",
	jobspec.AttrIriJob, jobspec.AttrIriPending, jobspec.AttrIriResource, tasks.AttrTask, tasks.AttrOp, tasks.AttrDeleted,
}

// dashboardConstraint selects the API's jobs and tasks: no CE routed
// copies, no deleted tasks.
var dashboardConstraint = fmt.Sprintf("(%s =?= true || %s =?= true) && RoutedFromJobId =?= undefined && %s =!= true",
	jobspec.AttrIriJob, tasks.AttrTask, tasks.AttrDeleted)

// Now is what is happening at this moment.
type Now struct {
	JobsQueued    int `json:"jobs_queued"`
	JobsRunning   int `json:"jobs_running"`
	JobsHeld      int `json:"jobs_held"`
	TasksInFlight int `json:"tasks_in_flight"`
}

// Recent sums what finished in one window.
type Recent struct {
	Window         string  `json:"window"`
	Seconds        int64   `json:"seconds"`
	JobsCompleted  int     `json:"jobs_completed"`
	JobsFailed     int     `json:"jobs_failed"`
	JobsCanceled   int     `json:"jobs_canceled"`
	TasksCompleted int     `json:"tasks_completed"`
	TasksFailed    int     `json:"tasks_failed"`
	CoreHours      float64 `json:"core_hours"`
	NodeHours      float64 `json:"node_hours"`
	// InputBytes went to the jobs' sandboxes (BytesRecvd); OutputBytes
	// came back from them (BytesSent).
	InputBytes  float64 `json:"input_bytes"`
	OutputBytes float64 `json:"output_bytes"`
}

// Transfers are the files a user moved through the API's upload and
// download operations in one window.
type Transfers struct {
	Window          string  `json:"window"`
	Uploads         float64 `json:"uploads"`
	BytesUploaded   float64 `json:"bytes_uploaded"`
	Downloads       float64 `json:"downloads"`
	BytesDownloaded float64 `json:"bytes_downloaded"`
}

// Slot is one bar of a chart: what finished in [T, T+span).
type Slot struct {
	T         int64   `json:"t"`
	Completed int     `json:"completed"`
	Failed    int     `json:"failed"`
	CoreHours float64 `json:"core_hours"`
}

// UserDashboard is /web/api/dashboard.
type UserDashboard struct {
	User   string   `json:"user"`
	AsOf   int64    `json:"as_of"`
	Now    Now      `json:"now"`
	Recent []Recent `json:"recent"`
	// Hourly covers the last 24 hours, Daily the last 7 days.
	Hourly    []Slot `json:"hourly"`
	Daily     []Slot `json:"daily"`
	Truncated bool   `json:"truncated"`
	// Transfers are per window, as Recent; absent when they cannot be
	// read.
	Transfers []Transfers `json:"transfers,omitempty"`
}

// handleDashboard answers the logged-in user's own numbers.
func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request, sess *session) {
	if s.act.mirror == nil {
		s.activityError(w, r, errNoMirror)
		return
	}
	user := sess.p.LocalUser
	now := s.now()
	cons := "Owner == " + ownerscope.StringLit(user) + " && " + dashboardConstraint
	queue, hist, truncated, err := s.dashboardReads(r.Context(), cons, now)
	if err != nil {
		s.activityError(w, r, err)
		return
	}
	// The mirror is read as the server's account, which sees every user's
	// jobs, and ClassAd == compares without case: each ad is checked here.
	mine := func(ads []*classad.ClassAd) []*classad.ClassAd {
		out := ads[:0:0]
		for _, ad := range ads {
			if o, _ := ad.EvaluateAttrString("Owner"); o == user {
				out = append(out, ad)
			}
		}
		return out
	}
	queue, hist = mine(queue), mine(hist)
	d := UserDashboard{User: user, AsOf: now.Unix(), Now: nowCounts(queue, now), Truncated: truncated}
	for _, win := range []struct {
		name string
		span time.Duration
	}{{"24h", day}, {"7d", week}} {
		d.Recent = append(d.Recent, s.recent(hist, win.name, win.span, now))
	}
	d.Hourly = slots(hist, now, time.Hour, 24)
	d.Daily = slots(hist, now, day, 7)
	if s.o.Hours != nil {
		if ub, err := s.o.Hours.UserHours(r.Context(), user, now.Add(-week)); err == nil {
			d.Transfers = transfers(ub, now)
		} else {
			s.log.WarnContext(r.Context(), "web dashboard: transfer counts unavailable", "error", err)
		}
	}
	writeJSON(w, http.StatusOK, d)
}

// transfers sums the user's hour buckets over the last day and week; an
// hour counts in a window when it ends inside it.
func transfers(ub []metrics.UserBucket, now time.Time) []Transfers {
	var out []Transfers
	for _, win := range []struct {
		name string
		span time.Duration
	}{{"24h", day}, {"7d", week}} {
		t := Transfers{Window: win.name}
		floor := now.Add(-win.span).Unix()
		for _, b := range ub {
			if b.Hour+3600 <= floor {
				continue
			}
			t.Uploads += b.Uploads
			t.BytesUploaded += b.BytesUploaded
			t.Downloads += b.Downloads
			t.BytesDownloaded += b.BytesDownloaded
		}
		out = append(out, t)
	}
	return out
}

// dashboardReads reads the queue and the last week of history matching
// cons.
func (s *Server) dashboardReads(ctx context.Context, cons string, now time.Time) (queue, hist []*classad.ClassAd, truncated bool, err error) {
	floor := now.Add(-week).Unix()
	hcons := fmt.Sprintf("%s && ifThenElse(%s =!= undefined, %s, EnteredCurrentStatus) >= %d", cons, historyOrderAttr, historyOrderAttr, floor)
	var qerr, herr error
	var wg sync.WaitGroup
	wg.Go(func() { queue, qerr = s.act.mirror.Query(ctx, tableJobs, cons, dashboardAttrs, maxDashboardRows+1) })
	wg.Go(func() { hist, herr = s.act.mirror.Query(ctx, tableHistory, hcons, dashboardAttrs, maxDashboardRows+1) })
	wg.Wait()
	if qerr != nil || herr != nil {
		return nil, nil, false, fmt.Errorf("dashboard reads: %w", errors.Join(qerr, herr))
	}
	if len(queue) > maxDashboardRows {
		queue, truncated = queue[:maxDashboardRows], true
	}
	if len(hist) > maxDashboardRows {
		hist, truncated = hist[:maxDashboardRows], true
	}
	return queue, hist, truncated, nil
}

func isTask(ad *classad.ClassAd) bool {
	t, _ := ad.EvaluateAttrBool(tasks.AttrTask)
	return t
}

// nowCounts counts the queue's jobs by IRI state and its unfinished
// tasks.
func nowCounts(queue []*classad.ClassAd, now time.Time) Now {
	var n Now
	for _, ad := range queue {
		st, _ := ad.EvaluateAttrInt("JobStatus")
		if isTask(ad) {
			if st != jobspec.JobRemoved && st != jobspec.JobCompleted {
				n.TasksInFlight++
			}
			continue
		}
		switch jobspec.Status(ad, now, "").State {
		case "queued":
			n.JobsQueued++
		case "active":
			n.JobsRunning++
		case "held":
			n.JobsHeld++
		}
	}
	return n
}

// recent sums the history records that left the queue within span of
// now.
func (s *Server) recent(hist []*classad.ClassAd, name string, span time.Duration, now time.Time) Recent {
	r := Recent{Window: name, Seconds: int64(span.Seconds())}
	floor := now.Add(-span).Unix()
	for _, ad := range hist {
		if leftQueue(ad) < floor {
			continue
		}
		outcome := metrics.FinishedOutcome(ad)
		if isTask(ad) {
			switch outcome {
			case metrics.FinishedCompleted:
				r.TasksCompleted++
			case metrics.FinishedFailed:
				r.TasksFailed++
			}
			continue
		}
		switch outcome {
		case metrics.FinishedCompleted:
			r.JobsCompleted++
		case metrics.FinishedFailed:
			r.JobsFailed++
		case metrics.FinishedCanceled:
			r.JobsCanceled++
		}
		core := metrics.CoreSeconds(ad)
		r.CoreHours += core / 3600
		r.NodeHours += s.nodeHours(ad, core)
		r.InputBytes += bytesAttr(ad, "BytesRecvd")
		r.OutputBytes += bytesAttr(ad, "BytesSent")
	}
	r.CoreHours = round2(r.CoreHours)
	r.NodeHours = round2(r.NodeHours)
	return r
}

// nodeHours is a job's node-hours: core-hours over CoresPerNode, or its
// wall time when each job counts as one node.
func (s *Server) nodeHours(ad *classad.ClassAd, coreSeconds float64) float64 {
	if s.o.CoresPerNode > 0 {
		return coreSeconds / 3600 / float64(s.o.CoresPerNode)
	}
	wall, _ := ad.EvaluateAttrNumber("RemoteWallClockTime")
	if wall < 0 || math.IsNaN(wall) || math.IsInf(wall, 0) {
		return 0
	}
	return wall / 3600
}

func bytesAttr(ad *classad.ClassAd, attr string) float64 {
	v, ok := ad.EvaluateAttrNumber(attr)
	if !ok || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

func round2(f float64) float64 { return math.Round(f*100) / 100 }

// slots counts the jobs that finished in each of the n spans before now,
// oldest first.
func slots(hist []*classad.ClassAd, now time.Time, span time.Duration, n int) []Slot {
	out := make([]Slot, n)
	start := now.Add(-time.Duration(n) * span)
	for i := range out {
		out[i].T = start.Add(time.Duration(i) * span).Unix()
	}
	for _, ad := range hist {
		if isTask(ad) {
			continue
		}
		t := leftQueue(ad)
		i := int((t - start.Unix()) / int64(span.Seconds()))
		if t < start.Unix() || i < 0 || i >= n {
			continue
		}
		switch metrics.FinishedOutcome(ad) {
		case metrics.FinishedCompleted:
			out[i].Completed++
		case metrics.FinishedFailed:
			out[i].Failed++
		}
		out[i].CoreHours += metrics.CoreSeconds(ad) / 3600
	}
	for i := range out {
		out[i].CoreHours = round2(out[i].CoreHours)
	}
	return out
}

// AdminNow is the site at this moment.
type AdminNow struct {
	Now
	// Rates are over the last RateMinutes minutes, of this server
	// instance's requests.
	RateMinutes       int     `json:"rate_minutes"`
	RequestsPerMinute float64 `json:"requests_per_minute"`
	ErrorPercent      float64 `json:"error_percent"`
	RequestsInFlight  int64   `json:"requests_in_flight"`
	WebSessions       int64   `json:"web_sessions"`
	EventStreams      int64   `json:"event_streams"`
	UsersWithWork     int     `json:"users_with_work"`
}

// AdminRecent is one window's site-wide numbers: the request counts of
// every server instance, and what finished.
type AdminRecent struct {
	Recent
	Requests       float64 `json:"requests"`
	ServerErrors   float64 `json:"server_errors"`
	ClientErrors   float64 `json:"client_errors"`
	AuthRefused    float64 `json:"auth_refused"`
	RateLimited    float64 `json:"rate_limited"`
	JobsSubmitted  float64 `json:"jobs_submitted"`
	TasksSubmitted float64 `json:"tasks_submitted"`
	Logins         float64 `json:"logins"`
	TokensMinted   float64 `json:"tokens_minted"`
	ActiveUsers    int     `json:"active_users"`
}

// AdminHour is one hour of the admin dashboard's charts.
type AdminHour struct {
	T             int64   `json:"t"`
	Requests      float64 `json:"requests"`
	ServerErrors  float64 `json:"server_errors"`
	RateLimited   float64 `json:"rate_limited"`
	JobsSubmitted float64 `json:"jobs_submitted"`
	JobsCompleted int     `json:"jobs_completed"`
	JobsFailed    int     `json:"jobs_failed"`
}

// AdminDashboard is /web/api/admin/dashboard.
type AdminDashboard struct {
	AsOf      int64                          `json:"as_of"`
	Now       AdminNow                       `json:"now"`
	Backends  map[string]metrics.ProbeResult `json:"backends"`
	Recent    []AdminRecent                  `json:"recent"`
	Hourly    []AdminHour                    `json:"hourly"`
	Instances []metrics.InstanceInfo         `json:"instances"`
	Truncated bool                           `json:"truncated"`
	// Errors names the parts that could not be read: history, counts.
	Errors map[string]string `json:"errors"`
}

// adminCache keeps the last admin dashboard for adminDashboardTTL.
type adminCache struct {
	mu   sync.Mutex
	at   time.Time
	data *AdminDashboard
}

// handleAdminDashboard answers the site's numbers, read again at most
// every adminDashboardTTL. They are read apart from the request, so a
// browser that goes away does not cut the read short; one that could not
// read every part is not reused.
func (s *Server) handleAdminDashboard(w http.ResponseWriter, r *http.Request, _ *session) {
	now := s.now()
	s.adminDash.mu.Lock()
	defer s.adminDash.mu.Unlock()
	if s.adminDash.data != nil && now.Sub(s.adminDash.at) < adminDashboardTTL && now.Sub(s.adminDash.at) >= 0 {
		writeJSON(w, http.StatusOK, s.adminDash.data)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), adminTimeout)
	defer cancel()
	d := s.adminDashboard(ctx, now)
	if len(d.Errors) == 0 {
		s.adminDash.at, s.adminDash.data = now, d
	} else {
		s.adminDash.data = nil
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) adminDashboard(ctx context.Context, now time.Time) *AdminDashboard {
	d := &AdminDashboard{AsOf: now.Unix(), Errors: map[string]string{}, Backends: map[string]metrics.ProbeResult{}, Instances: []metrics.InstanceInfo{}}
	m := s.o.Metrics
	rates := m.Recent(rateMinutes)
	d.Now.RateMinutes = rates.Minutes
	d.Now.RequestsPerMinute = round2(float64(rates.Requests) / float64(rates.Minutes))
	if rates.Requests > 0 {
		d.Now.ErrorPercent = round2(100 * float64(rates.ServerErrors) / float64(rates.Requests))
	}
	if m != nil {
		served := m.Served()
		d.Now.RequestsInFlight = int64(served.Sum(metrics.Namespace + "_ratelimit_in_flight"))
		d.Now.WebSessions = int64(served.Sum(metrics.Namespace + "_web_sessions"))
		d.Now.EventStreams = int64(served.Sum(metrics.Namespace + "_web_event_streams"))
		d.Backends = m.Probes()
	}

	var queue, hist []*classad.ClassAd
	if s.act.mirror == nil {
		d.Errors["history"] = "unavailable"
	} else {
		var err error
		queue, hist, d.Truncated, err = s.dashboardReads(ctx, dashboardConstraint, now)
		if err != nil {
			s.log.WarnContext(ctx, "web admin dashboard: read failed", "error", err)
			d.Errors["history"] = "unavailable"
		}
	}
	d.Now.Now = nowCounts(queue, now)
	owners := map[string]bool{}
	for _, ad := range queue {
		if st, _ := ad.EvaluateAttrInt("JobStatus"); st != jobspec.JobRemoved && st != jobspec.JobCompleted {
			if o, _ := ad.EvaluateAttrString("Owner"); o != "" {
				owners[o] = true
			}
		}
	}
	d.Now.UsersWithWork = len(owners)

	var buckets []metrics.Bucket
	if s.o.Hours != nil {
		var err error
		if buckets, err = s.o.Hours.Hours(ctx, now.Add(-week)); err != nil {
			s.log.WarnContext(ctx, "web admin dashboard: hour counts unavailable", "error", err)
			d.Errors["counts"] = "unavailable"
		}
		if inst, err := s.o.Hours.Instances(ctx); err == nil {
			d.Instances = inst
		}
	}
	for _, win := range []struct {
		name string
		span time.Duration
	}{{"24h", day}, {"7d", week}} {
		ar := AdminRecent{Recent: s.recent(hist, win.name, win.span, now)}
		floor := now.Add(-win.span)
		for _, b := range buckets {
			// An hour counts in the window when it ends inside it.
			if b.Hour+3600 <= floor.Unix() {
				continue
			}
			ar.Requests += b.Requests
			ar.ServerErrors += b.ServerErrors
			ar.ClientErrors += b.ClientErrors
			ar.AuthRefused += b.AuthRefused
			ar.RateLimited += b.RateLimited
			ar.JobsSubmitted += b.JobsSubmitted
			ar.TasksSubmitted += b.TasksSubmitted
			ar.Logins += b.Logins
			ar.TokensMinted += b.TokensMinted
		}
		ar.ActiveUsers = activeUsers(queue, hist, floor.Unix())
		d.Recent = append(d.Recent, ar)
	}
	d.Hourly = adminHours(buckets, hist, now)
	return d
}

// activeUsers counts the owners of jobs and tasks submitted, or that
// left the queue, since floor.
func activeUsers(queue, hist []*classad.ClassAd, floor int64) int {
	owners := map[string]bool{}
	for _, set := range []struct {
		ads     []*classad.ClassAd
		history bool
	}{{queue, false}, {hist, true}} {
		for _, ad := range set.ads {
			q, _ := ad.EvaluateAttrInt("QDate")
			if q < floor && (!set.history || leftQueue(ad) < floor) {
				continue
			}
			if o, _ := ad.EvaluateAttrString("Owner"); o != "" {
				owners[o] = true
			}
		}
	}
	return len(owners)
}

// adminHours is the last week hour by hour: the hour buckets' counts and
// the jobs that finished.
func adminHours(buckets []metrics.Bucket, hist []*classad.ClassAd, now time.Time) []AdminHour {
	const n = 7 * 24
	cur := now.Unix() / 3600 * 3600
	first := cur - (n-1)*3600
	out := make([]AdminHour, n)
	for i := range out {
		out[i].T = first + int64(i)*3600
	}
	for _, b := range buckets {
		i := (b.Hour - first) / 3600
		if b.Hour < first || i >= n {
			continue
		}
		out[i].Requests += b.Requests
		out[i].ServerErrors += b.ServerErrors
		out[i].RateLimited += b.RateLimited
		out[i].JobsSubmitted += b.JobsSubmitted
	}
	for _, ad := range hist {
		if isTask(ad) {
			continue
		}
		t := leftQueue(ad)
		i := (t - first) / 3600
		if t < first || i >= n {
			continue
		}
		switch metrics.FinishedOutcome(ad) {
		case metrics.FinishedCompleted:
			out[i].JobsCompleted++
		case metrics.FinishedFailed:
			out[i].JobsFailed++
		}
	}
	return out
}
