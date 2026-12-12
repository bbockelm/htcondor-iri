package cecompute

import (
	"testing"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/bbockelm/htcondor-iri/api"
)

func mustAd(t testing.TB, text string) *classad.ClassAd {
	t.Helper()
	a, err := classad.Parse(text)
	if err != nil {
		t.Fatalf("parse %s: %v", text, err)
	}
	return a
}

func TestBatchJobID(t *testing.T) {
	for _, tc := range []struct{ in, sys, id string }{
		{"batch slurm ce.iri.test_9619_ce.iri.test#4.0#1797000000 slurm/20261211/2", "slurm", "2"},
		{"batch pbs sandbox pbs/20261211/123.server", "pbs", "123.server"},
		{"condor ce.iri.test ce.iri.test 4.0", "", ""},
		{"", "", ""},
	} {
		sys, id := BatchJobID(tc.in)
		if sys != tc.sys || id != tc.id {
			t.Errorf("BatchJobID(%q) = %q, %q; want %q, %q", tc.in, sys, id, tc.sys, tc.id)
		}
	}
}

// TestStatus is the table of source (and routed) job states to IRI states.
func TestStatus(t *testing.T) {
	const base = `ClusterId = 3; ProcId = 0; QDate = 100; EnteredCurrentStatus = 200; `
	cases := []struct {
		name   string
		src    string
		routed string
		state  api.JobState
		msg    string
		exit   *int
		meta   map[string]any
		time   float64
	}{
		{name: "idle, not routed yet", src: `JobStatus = 1`, state: api.JobStateQueued, msg: "Waiting in the queue", time: 200},
		{name: "idle, routed", src: `JobStatus = 1; RoutedToJobId = "4.0"`, state: api.JobStateQueued, msg: "Waiting in the batch queue",
			meta: map[string]any{"routed_job_id": "4.0"}},
		{name: "idle, routed job held by the batch system", src: `JobStatus = 1`,
			routed: `[ClusterId = 4; ProcId = 0; JobStatus = 5; HoldReason = "Invalid account"; HoldReasonCode = 3; EnteredCurrentStatus = 250]`,
			state:  api.JobStateHeld, msg: "Invalid account", meta: map[string]any{"hold_reason_code": int64(3)}, time: 250},
		{name: "spooling input", src: `JobStatus = 5; HoldReasonCode = 16`, state: api.JobStateQueued, msg: "Waiting for input files"},
		{name: "held", src: `JobStatus = 5; HoldReason = "by admin"; HoldReasonCode = 1; HoldReasonSubCode = 0`, state: api.JobStateHeld, msg: "by admin",
			meta: map[string]any{"hold_reason_code": int64(1), "hold_reason_subcode": int64(0)}},
		{name: "running", src: `JobStatus = 2`, state: api.JobStateActive, msg: "Running"},
		{name: "running, routed held", src: `JobStatus = 2`, routed: `[ClusterId = 4; ProcId = 0; JobStatus = 5]`, state: api.JobStateHeld, msg: "Held"},
		{name: "transferring output", src: `JobStatus = 6`, state: api.JobStateActive},
		{name: "suspended", src: `JobStatus = 7`, state: api.JobStateActive, msg: "Suspended", meta: map[string]any{"suspended": true}},
		{name: "removed", src: `JobStatus = 3; RemoveReason = "canceled through the IRI API"`, state: api.JobStateCanceled,
			msg: "Canceled: canceled through the IRI API"},
		{name: "completed", src: `JobStatus = 4; ExitCode = 0; CompletionDate = 900`, state: api.JobStateCompleted, exit: new(0), time: 900},
		{name: "completed, no CompletionDate", src: `JobStatus = 4; ExitCode = 0; CompletionDate = 0`, state: api.JobStateCompleted, exit: new(0), time: 200},
		{name: "failed", src: `JobStatus = 4; ExitCode = 3`, state: api.JobStateFailed, msg: "Exited with code 3", exit: new(3)},
		{name: "signal", src: `JobStatus = 4; ExitBySignal = true; ExitSignal = 9`, state: api.JobStateFailed, msg: "Killed by signal 9",
			meta: map[string]any{"signal": int64(9)}},
		{name: "no exit code", src: `JobStatus = 4`, state: api.JobStateFailed},
		{name: "routed into Slurm", src: `JobStatus = 2; IriNotes = "a, b; c"`,
			routed: `[ClusterId = 4; ProcId = 0; JobStatus = 2; RouteName = "Slurm_debug"; GridJobId = "batch slurm sb slurm/20261211/17"]`,
			state:  api.JobStateActive,
			meta:   map[string]any{"route": "Slurm_debug", "batch_system": "slurm", "batch_job_id": "17", "routed_job_id": "4.0", "cluster_id": int64(3), "schedd": "ce"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := mustAd(t, "["+base+tc.src+"]")
			var routed *classad.ClassAd
			if tc.routed != "" {
				routed = mustAd(t, tc.routed)
			}
			st := Status(src, routed, "ce")
			if st.State != tc.state {
				t.Errorf("state = %s, want %s", st.State, tc.state)
			}
			if tc.msg != "" && (st.Message == nil || *st.Message != tc.msg) {
				t.Errorf("message = %v, want %q", deref(st.Message), tc.msg)
			}
			if (tc.exit == nil) != (st.ExitCode == nil) || tc.exit != nil && *tc.exit != *st.ExitCode {
				t.Errorf("exit_code = %v, want %v", st.ExitCode, tc.exit)
			}
			if tc.time != 0 && (st.Time == nil || *st.Time != tc.time) {
				t.Errorf("time = %v, want %v", st.Time, tc.time)
			}
			meta := *st.MetaData
			for k, v := range tc.meta {
				if meta[k] != v {
					t.Errorf("meta_data.%s = %#v, want %#v", k, meta[k], v)
				}
			}
			if tc.name == "routed into Slurm" {
				if n, _ := meta["notes"].([]string); len(n) != 2 || n[0] != "a, b" {
					t.Errorf("notes = %#v", meta["notes"])
				}
			}
			if Terminal(st.State) != (tc.state == api.JobStateCompleted || tc.state == api.JobStateFailed || tc.state == api.JobStateCanceled) {
				t.Error("Terminal disagrees")
			}
		})
	}
}

func TestJobFromAdsSpec(t *testing.T) {
	spec := specOf(t, `{"executable":"/bin/date","name":"n"}`)
	enc := EncodeSpec(spec)
	src := mustAd(t, `[ClusterId = 5; ProcId = 0; JobStatus = 1]`)
	src.InsertAttrString(AttrIriJobSpec, enc)
	j, ok := JobFromAds(src, nil, "", true)
	if !ok || j.Id != "5.0" || j.JobSpec == nil || *j.JobSpec.Name != "n" {
		t.Fatalf("job = %+v", j)
	}
	if j, _ := JobFromAds(src, nil, "", false); j.JobSpec != nil {
		t.Error("job_spec returned without being asked for")
	}
	if _, ok := JobFromAds(mustAd(t, `[ClusterId = 5; ProcId = -1]`), nil, "", false); ok {
		t.Error("a cluster ad made a job")
	}
}
