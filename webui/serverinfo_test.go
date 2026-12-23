package webui

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// aboutFixture is an About whose schedd and htcondordb answer fresh, or
// fail with the errors given.
func aboutFixture(fresh Freshness, scheddErr, mirrorErr error) About {
	return About{
		Version:  "v1.2.3",
		Started:  time.Unix(1700001000-3700, 0),
		Backend:  "AP",
		Topology: "REMOTE",
		Schedd: func(context.Context) (string, string, error) {
			if scheddErr != nil {
				return "", "", scheddErr
			}
			return "ap.example.org", "$CondorVersion: 25.0.1 2025-06-01 BuildID: 1 $", nil
		},
		JobQueue: func(context.Context) (Freshness, error) {
			if mirrorErr != nil {
				return Freshness{}, mirrorErr
			}
			return fresh, nil
		},
	}
}

// caughtUp is htcondordb on the schedd's host, 3 seconds behind.
var caughtUp = Freshness{
	Name: "htcondordb@ap.example.org", Address: "<192.0.2.7:9618?sock=htcondordb>",
	Schedd: "ap.example.org", ScheddAddress: "<192.0.2.7:9618?sock=schedd>",
	JobQueueReported: true, CaughtUp: true, SecondsSinceSync: 3, LagReported: true,
	HistoryReported: true, HistorySecondsSinceSync: 40, HistoryLagBytes: 512, HistoryLagReported: true,
}

// serverInfo fetches /web/api/server as b, returning the status, the
// decoded answer and the raw body.
func serverInfo(t *testing.T, b *browser) (int, ServerInfo, string) {
	t.Helper()
	resp := b.do("GET", "/web/api/server", nil)
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var out ServerInfo
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("/web/api/server: %v", err)
		}
	}
	return resp.StatusCode, out, string(raw)
}

// The server info needs a login; a user sees the build, the facility,
// the schedd and how current the job list is, and nothing of htcondordb's
// addresses; an administrator sees htcondordb's report in full.
func TestServerInfo(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.About = aboutFixture(caughtUp, nil, nil) })
	checks := 0
	check := func(name string, ok bool, format string, args ...any) {
		t.Helper()
		checks++
		if !ok {
			t.Errorf(name+": "+format, args...)
		}
	}

	code, _, _ := serverInfo(t, e.browser())
	check("logged out", code == http.StatusUnauthorized, "%d", code)

	alice := e.browser()
	alice.login("alice-sub", "")
	code, si, raw := serverInfo(t, alice)
	check("alice status", code == http.StatusOK, "%d", code)
	check("version", si.Version == "v1.2.3", "%q", si.Version)
	check("go version", strings.HasPrefix(si.GoVersion, "go"), "%q", si.GoVersion)
	check("started", si.StartedAt == 1700001000-3700 && si.UptimeSeconds == 3700, "%d %d", si.StartedAt, si.UptimeSeconds)
	check("facility", si.Facility == "Test Facility" && si.Backend == "AP" && si.Topology == "REMOTE", "%q %q %q", si.Facility, si.Backend, si.Topology)
	check("schedd", si.Schedd != nil && si.Schedd.Name == "ap.example.org" && si.Schedd.HTCondorVersion == "25.0.1 2025-06-01 BuildID: 1", "%+v", si.Schedd)
	check("job list", si.JobList.State == jobListCurrent && si.JobList.SecondsBehind != nil && *si.JobList.SecondsBehind == 3 && si.JobList.BehindAfter == 30, "%+v", si.JobList)
	check("no mirror detail", si.Mirror == nil, "%+v", si.Mirror)
	check("no addresses", !strings.Contains(raw, "192.0.2.7") && !strings.Contains(raw, "htcondordb@"), "%s", raw)
	check("no errors", len(si.Errors) == 0, "%v", si.Errors)

	var sess map[string]any
	alice.getJSON("/web/api/session", &sess)
	check("session version", sess["version"] == "v1.2.3", "%v", sess["version"])

	ops := e.browser()
	ops.login("ops-sub", "")
	code, si, _ = serverInfo(t, ops)
	check("ops status", code == http.StatusOK, "%d", code)
	m := si.Mirror
	check("mirror detail", m != nil && m.Name == caughtUp.Name && m.Address == caughtUp.Address &&
		m.Schedd == "ap.example.org" && m.ScheddAddress == caughtUp.ScheddAddress && !m.OtherSchedd, "%+v", m)
	if m != nil {
		check("bytes behind", m.BytesBehind != nil && *m.BytesBehind == 0, "%v", m.BytesBehind)
		check("history", m.History != nil && m.History.SecondsBehind == 40 && m.History.BytesBehind != nil && *m.History.BytesBehind == 512, "%+v", m.History)
	}
	if checks != 16 {
		t.Fatalf("%d checks ran", checks)
	}
}

// When the schedd or htcondordb cannot be read, the page says so; only an
// administrator sees why.
func TestServerInfoUnavailable(t *testing.T) {
	e := newEnv(t, func(o *Options) {
		o.About = aboutFixture(Freshness{}, errors.New("collector at 192.0.2.1 refused"), errors.New("htcondordb at 192.0.2.7 refused"))
	})
	alice := e.browser()
	alice.login("alice-sub", "")
	_, si, raw := serverInfo(t, alice)
	if si.JobList.State != jobListUnavailable || si.JobList.SecondsBehind != nil {
		t.Errorf("job list: %+v", si.JobList)
	}
	if si.Errors["schedd"] != "unavailable" || si.Errors["job_list"] != "unavailable" || si.Schedd != nil {
		t.Errorf("errors %v, schedd %+v", si.Errors, si.Schedd)
	}
	if strings.Contains(raw, "192.0.2") {
		t.Errorf("a user sees the error: %s", raw)
	}
	ops := e.browser()
	ops.login("ops-sub", "")
	_, si, _ = serverInfo(t, ops)
	if si.Mirror == nil || si.Mirror.Error != "htcondordb at 192.0.2.7 refused" {
		t.Errorf("admin mirror: %+v", si.Mirror)
	}
}

// Without htcondordb the job list is none, and no build field is
// required of the options.
func TestServerInfoNoMirror(t *testing.T) {
	e := newEnv(t)
	alice := e.browser()
	alice.login("alice-sub", "")
	code, si, _ := serverInfo(t, alice)
	if code != http.StatusOK || si.JobList.State != jobListNone || si.Schedd != nil || si.StartedAt != 0 || si.GoVersion == "" {
		t.Errorf("%d %+v", code, si)
	}
	ops := e.browser()
	ops.login("ops-sub", "")
	if _, si, _ = serverInfo(t, ops); si.Mirror != nil {
		t.Errorf("admin mirror without htcondordb: %+v", si.Mirror)
	}
}

// htcondordb that mirrors another schedd is flagged for administrators.
func TestServerInfoOtherSchedd(t *testing.T) {
	f := caughtUp
	f.Schedd = "other.example.org"
	e := newEnv(t, func(o *Options) { o.About = aboutFixture(f, nil, nil) })
	ops := e.browser()
	ops.login("ops-sub", "")
	if _, si, _ := serverInfo(t, ops); si.Mirror == nil || !si.Mirror.OtherSchedd {
		t.Errorf("%+v", si.Mirror)
	}
}

func TestJobListState(t *testing.T) {
	cases := []struct {
		name string
		f    Freshness
		want string
	}{
		{"not reported", Freshness{CaughtUp: true}, jobListUnknown},
		{"caught up", Freshness{JobQueueReported: true, CaughtUp: true, SecondsSinceSync: 30}, jobListCurrent},
		{"bytes behind", Freshness{JobQueueReported: true, LagReported: true, LagBytes: 4096, SecondsSinceSync: 1}, jobListBehind},
		{"not caught up, no bytes", Freshness{JobQueueReported: true, LagReported: true, SecondsSinceSync: 2}, jobListCurrent},
		{"old sync", Freshness{JobQueueReported: true, CaughtUp: true, SecondsSinceSync: 31}, jobListBehind},
	}
	for _, c := range cases {
		if got := jobListState(c.f, 30*time.Second); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
	if len(cases) != 5 {
		t.Fatal("cases")
	}
}

func TestCondorVersion(t *testing.T) {
	for in, want := range map[string]string{
		"$CondorVersion: 25.0.1 2025-06-01 BuildID: 1 $": "25.0.1 2025-06-01 BuildID: 1",
		"25.0.1": "25.0.1",
		"":       "",
	} {
		if got := condorVersion(in); got != want {
			t.Errorf("condorVersion(%q) = %q, want %q", in, got, want)
		}
	}
}
