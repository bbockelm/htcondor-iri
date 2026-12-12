package webui

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/internal/metrics"
)

// fakeHours is an Hours with fixed buckets; fail makes Hours fail that
// many times first.
type fakeHours struct {
	buckets []metrics.Bucket
	users   map[string][]metrics.UserBucket
	fail    *int
	calls   *int
}

func (f fakeHours) UserHours(_ context.Context, user string, _ time.Time) ([]metrics.UserBucket, error) {
	return f.users[user], nil
}

func (f fakeHours) Hours(_ context.Context, since time.Time) ([]metrics.Bucket, error) {
	if f.calls != nil {
		*f.calls++
	}
	if f.fail != nil && *f.fail > 0 {
		*f.fail--
		return nil, errors.New("htcondordb is away")
	}
	var out []metrics.Bucket
	for _, b := range f.buckets {
		if b.Hour >= since.Unix()/3600*3600 {
			out = append(out, b)
		}
	}
	return out, nil
}

func (f fakeHours) Instances(context.Context) ([]metrics.InstanceInfo, error) {
	return []metrics.InstanceInfo{{Instance: "a"}, {Instance: "b"}}, nil
}

// usageAd is a finished job of owner with wall time, cores and transfers.
func usageAd(owner string, cluster int) string {
	return jobAd(owner, cluster, 4, 0, "usage") + "\nRemoteWallClockTime = 7200\nRequestCpus = 4\nBytesSent = 1000\nBytesRecvd = 2000"
}

// TestDashboardScoping: a user's dashboard counts only their own jobs and
// tasks, whatever the mirror returns; it needs a login.
func TestDashboardScoping(t *testing.T) {
	e := newEnv(t)
	e.mirror.ads[tableHistory] = append(e.mirror.ads[tableHistory], usageAd("alice", 95), usageAd("bob", 96), usageAd("Alice", 97))
	if code := e.browser().getJSON("/web/api/dashboard", nil); code != http.StatusUnauthorized {
		t.Fatalf("logged out: %d", code)
	}
	checks := 0
	check := func(name string, ok bool, format string, args ...any) {
		t.Helper()
		checks++
		if !ok {
			t.Errorf(name+": "+format, args...)
		}
	}

	alice := e.browser()
	alice.login("alice-sub", "")
	var d UserDashboard
	if code := alice.getJSON("/web/api/dashboard", &d); code != http.StatusOK {
		t.Fatalf("alice: %d", code)
	}
	check("user", d.User == "alice", "%q", d.User)
	check("now", d.Now == Now{JobsRunning: 1, TasksInFlight: 1}, "%+v", d.Now)
	check("windows", len(d.Recent) == 2 && d.Recent[0].Window == "24h" && d.Recent[1].Window == "7d", "%+v", d.Recent)
	r := d.Recent[0]
	check("jobs", r.JobsCompleted == 1 && r.JobsFailed == 1 && r.JobsCanceled == 0, "%+v", r)
	check("tasks", r.TasksCompleted == 1 && r.TasksFailed == 0, "%+v", r)
	check("core-hours", r.CoreHours == 8 && r.NodeHours == 2, "%+v", r)
	check("bytes", r.InputBytes == 2000 && r.OutputBytes == 1000, "%+v", r)
	check("hourly", len(d.Hourly) == 24 && len(d.Daily) == 7, "%d %d", len(d.Hourly), len(d.Daily))
	var done int
	for _, s := range d.Hourly {
		done += s.Completed + s.Failed
	}
	check("hourly sums", done == 2, "%d", done)

	bob := e.browser()
	bob.login("bob-sub", "")
	d = UserDashboard{}
	bob.getJSON("/web/api/dashboard", &d)
	check("bob now", d.Now == Now{JobsQueued: 1}, "%+v", d.Now)
	r = d.Recent[1]
	check("bob jobs", r.JobsCompleted == 2 && r.JobsFailed == 0 && r.TasksCompleted == 1 && r.TasksFailed == 1, "%+v", r)

	if checks != 11 {
		t.Fatalf("%d checks ran, want 11", checks)
	}
}

// TestAdminDashboard: administrators only; the site's numbers, with the
// hour counts of every instance.
func TestAdminDashboard(t *testing.T) {
	now := time.Unix(1700001000, 0)
	cur := now.Unix() / 3600 * 3600
	m := metrics.New(metrics.BuildInfo{})
	e := newEnv(t, func(o *Options) {
		o.Metrics = m
		o.Hours = fakeHours{buckets: []metrics.Bucket{
			{Hour: cur, Requests: 10, ServerErrors: 1, JobsSubmitted: 2},
			{Hour: cur - 3*3600, Requests: 5, RateLimited: 3},
			{Hour: cur - 3*86400, Requests: 100},
			{Hour: cur - 30*86400, Requests: 1000}, // older than a week: not read
		}}
	})
	e.mirror.ads[tableHistory] = append(e.mirror.ads[tableHistory], usageAd("alice", 95))
	alice := e.browser()
	alice.login("alice-sub", "")
	if code := alice.getJSON("/web/api/admin/dashboard", nil); code != http.StatusForbidden {
		t.Fatalf("non-admin: %d", code)
	}
	if code := e.browser().getJSON("/web/api/admin/dashboard", nil); code != http.StatusUnauthorized {
		t.Fatalf("logged out: %d", code)
	}
	ops := e.browser()
	ops.login("ops-sub", "")
	var d AdminDashboard
	if code := ops.getJSON("/web/api/admin/dashboard", &d); code != http.StatusOK {
		t.Fatalf("admin: %d", code)
	}
	if d.Now.Now != (Now{JobsQueued: 2, JobsRunning: 1, TasksInFlight: 1}) || d.Now.UsersWithWork != 3 {
		t.Errorf("now %+v", d.Now)
	}
	if len(d.Recent) != 2 {
		t.Fatalf("recent %+v", d.Recent)
	}
	day, week := d.Recent[0], d.Recent[1]
	if day.Requests != 15 || day.ServerErrors != 1 || day.RateLimited != 3 || day.JobsSubmitted != 2 || week.Requests != 115 {
		t.Errorf("request counts: day %+v week %+v", day, week)
	}
	if day.JobsCompleted != 2 || day.JobsFailed != 1 || day.CoreHours != 8 || day.ActiveUsers != 3 {
		t.Errorf("finished: %+v", day)
	}
	if len(d.Hourly) != 168 || d.Hourly[167].T != cur || d.Hourly[167].Requests != 10 || d.Hourly[164].RateLimited != 3 {
		t.Errorf("hourly: %d entries, last %+v", len(d.Hourly), d.Hourly[len(d.Hourly)-1])
	}
	if len(d.Instances) != 2 || len(d.Errors) != 0 {
		t.Errorf("instances %+v errors %+v", d.Instances, d.Errors)
	}
}

// TestDashboardTransfers: the user's uploads and downloads through the
// API, per window, and only theirs.
func TestDashboardTransfers(t *testing.T) {
	now := time.Unix(1700001000, 0)
	cur := now.Unix() / 3600 * 3600
	e := newEnv(t, func(o *Options) {
		o.Hours = fakeHours{users: map[string][]metrics.UserBucket{
			"alice": {
				{Hour: cur, Uploads: 2, BytesUploaded: 3000, Downloads: 1, BytesDownloaded: 500},
				{Hour: cur - 3*86400, Uploads: 1, BytesUploaded: 7000},
			},
			"bob": {{Hour: cur, Uploads: 9, BytesUploaded: 9}},
		}}
	})
	alice := e.browser()
	alice.login("alice-sub", "")
	var d UserDashboard
	alice.getJSON("/web/api/dashboard", &d)
	want := []Transfers{
		{Window: "24h", Uploads: 2, BytesUploaded: 3000, Downloads: 1, BytesDownloaded: 500},
		{Window: "7d", Uploads: 3, BytesUploaded: 10000, Downloads: 1, BytesDownloaded: 500},
	}
	if len(d.Transfers) != 2 || d.Transfers[0] != want[0] || d.Transfers[1] != want[1] {
		t.Errorf("transfers %+v, want %+v", d.Transfers, want)
	}
}

// TestAdminDashboardNotCachedDegraded: a dashboard missing a part is not
// reused; a whole one is.
func TestAdminDashboardNotCachedDegraded(t *testing.T) {
	fail, calls := 1, 0
	e := newEnv(t, func(o *Options) { o.Hours = fakeHours{fail: &fail, calls: &calls} })
	ops := e.browser()
	ops.login("ops-sub", "")
	var d AdminDashboard
	ops.getJSON("/web/api/admin/dashboard", &d)
	if d.Errors["counts"] == "" {
		t.Fatalf("errors %+v", d.Errors)
	}
	for range 2 {
		d = AdminDashboard{}
		ops.getJSON("/web/api/admin/dashboard", &d)
		if len(d.Errors) != 0 {
			t.Errorf("errors %+v after htcondordb came back", d.Errors)
		}
	}
	if calls != 2 {
		t.Errorf("hour counts read %d times, want 2 (the degraded one not reused, the whole one reused)", calls)
	}
}
