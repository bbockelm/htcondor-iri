package jobspec

import (
	"strconv"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/bbockelm/htcondor-iri/api"
)

func ad(t *testing.T, text string) *classad.ClassAd {
	t.Helper()
	a, err := classad.Parse(text)
	if err != nil {
		t.Fatalf("parse %s: %v", text, err)
	}
	return a
}

func TestStatusMapping(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	recent := now.Add(-10 * time.Second).Unix()
	stale := now.Add(-PendingGrace - time.Second).Unix()
	cases := []struct {
		name    string
		ad      string
		state   api.JobState
		message string
		exit    *int
		meta    map[string]any
	}{
		{"idle", `[ClusterId=5; ProcId=0; JobStatus=1; EnteredCurrentStatus=100]`, api.JobStateQueued, "Waiting in the queue", nil, nil},
		{"spooling hold", `[ClusterId=5; ProcId=0; JobStatus=5; HoldReasonCode=16; HoldReason="Spooling input data files"]`, api.JobStateQueued, "Waiting for input files", nil,
			map[string]any{"hold_reason_code": int64(16)}},
		{"held", `[ClusterId=5; ProcId=0; JobStatus=5; HoldReasonCode=13; HoldReasonSubCode=2; HoldReason="Error from slot1: failed to open input"]`,
			api.JobStateHeld, "Error from slot1: failed to open input", nil, map[string]any{"hold_reason_code": int64(13), "hold_reason_subcode": int64(2)}},
		{"held no reason", `[ClusterId=5; ProcId=0; JobStatus=5]`, api.JobStateHeld, "Held", nil, nil},
		{"pending, recent", `[ClusterId=5; ProcId=0; JobStatus=5; HoldReasonCode=15; IriPending=true; EnteredCurrentStatus=` + itoa(recent) + `]`,
			api.JobStateQueued, "Being submitted", nil, nil},
		{"pending, stale", `[ClusterId=5; ProcId=0; JobStatus=5; HoldReasonCode=15; IriPending=true; EnteredCurrentStatus=` + itoa(stale) + `]`,
			api.JobStateHeld, "The submission of this job did not finish; cancel it and submit again", nil, nil},
		{"pending cleared, release in flight", `[ClusterId=5; ProcId=0; JobStatus=5; HoldReasonCode=15; HoldReason="submitted on hold at user's request"; IriPending=false; EnteredCurrentStatus=` + itoa(recent) + `]`,
			api.JobStateQueued, "Being submitted", nil, map[string]any{"hold_reason_code": int64(15)}},
		{"pending cleared, release never came", `[ClusterId=5; ProcId=0; JobStatus=5; HoldReasonCode=15; IriPending=false; EnteredCurrentStatus=` + itoa(stale) + `]`,
			api.JobStateHeld, "The submission of this job did not finish; cancel it and submit again", nil, map[string]any{"hold_reason_code": int64(15)}},
		{"submitted on hold outside the API", `[ClusterId=5; ProcId=0; JobStatus=5; HoldReasonCode=15; HoldReason="submitted on hold at user's request"; EnteredCurrentStatus=` + itoa(recent) + `]`,
			api.JobStateHeld, "submitted on hold at user's request", nil, map[string]any{"hold_reason_code": int64(15)}},
		{"pending cleared", `[ClusterId=5; ProcId=0; JobStatus=5; HoldReasonCode=1; HoldReason="via condor_hold"; IriPending=false; EnteredCurrentStatus=` + itoa(recent) + `]`,
			api.JobStateHeld, "via condor_hold", nil, nil},
		{"running", `[ClusterId=5; ProcId=0; JobStatus=2]`, api.JobStateActive, "Running", nil, nil},
		{"transferring", `[ClusterId=5; ProcId=0; JobStatus=6]`, api.JobStateActive, "Transferring output", nil, nil},
		{"suspended", `[ClusterId=5; ProcId=0; JobStatus=7]`, api.JobStateActive, "Suspended", nil, map[string]any{"suspended": true}},
		{"removed", `[ClusterId=5; ProcId=0; JobStatus=3; RemoveReason="Canceled through the IRI API"]`, api.JobStateCanceled, "Canceled: Canceled through the IRI API", nil, nil},
		{"removed no reason", `[ClusterId=5; ProcId=0; JobStatus=3]`, api.JobStateCanceled, "Canceled", nil, nil},
		{"exit 0", `[ClusterId=5; ProcId=0; JobStatus=4; ExitCode=0; ExitBySignal=false]`, api.JobStateCompleted, "Exited with code 0", ptr(0), nil},
		{"exit 3", `[ClusterId=5; ProcId=0; JobStatus=4; ExitCode=3; ExitBySignal=false]`, api.JobStateFailed, "Exited with code 3", ptr(3), nil},
		{"signal", `[ClusterId=5; ProcId=0; JobStatus=4; ExitBySignal=true; ExitSignal=9]`, api.JobStateFailed, "Killed by signal 9", nil, map[string]any{"signal": int64(9)}},
		{"signal without number", `[ClusterId=5; ProcId=0; JobStatus=4; ExitBySignal=true]`, api.JobStateFailed, "Killed by a signal", nil, nil},
		{"no exit code", `[ClusterId=5; ProcId=0; JobStatus=4]`, api.JobStateFailed, "Finished without an exit code", nil, nil},
		{"unknown status", `[ClusterId=5; ProcId=0; JobStatus=42]`, api.JobStateQueued, "Unknown HTCondor job status 42", nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := Status(ad(t, c.ad), now, "ap.example")
			if st.State != c.state {
				t.Errorf("state = %s, want %s", st.State, c.state)
			}
			if st.Message == nil || *st.Message != c.message {
				t.Errorf("message = %v, want %q", st.Message, c.message)
			}
			if (st.ExitCode == nil) != (c.exit == nil) || (c.exit != nil && *st.ExitCode != *c.exit) {
				t.Errorf("exit_code = %v, want %v", st.ExitCode, c.exit)
			}
			meta := *st.MetaData
			if meta["cluster_id"] != int64(5) || meta["proc_id"] != int64(0) || meta["schedd"] != "ap.example" {
				t.Errorf("meta ids = %v", meta)
			}
			for k, v := range c.meta {
				if meta[k] != v {
					t.Errorf("meta_data.%s = %v, want %v", k, meta[k], v)
				}
			}
		})
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestStatusTimeAndNotes(t *testing.T) {
	st := Status(ad(t, `[ClusterId=1; ProcId=0; JobStatus=1; EnteredCurrentStatus=1700000000; QDate=1600000000; IriNotes="a: ignored; b: ignored"]`), time.Now(), "")
	if st.Time == nil || *st.Time != 1700000000 {
		t.Errorf("time = %v", st.Time)
	}
	notes, _ := (*st.MetaData)["notes"].([]string)
	if len(notes) != 2 || notes[0] != "a: ignored" {
		t.Errorf("notes = %v", (*st.MetaData)["notes"])
	}
	if _, ok := (*st.MetaData)["schedd"]; ok {
		t.Error("an empty schedd name is reported")
	}
	st = Status(ad(t, `[ClusterId=1; ProcId=0; JobStatus=1; QDate=1600000000]`), time.Now(), "")
	if st.Time == nil || *st.Time != 1600000000 {
		t.Errorf("time without EnteredCurrentStatus = %v, want QDate", st.Time)
	}
}

func TestJobFromAd(t *testing.T) {
	spec := toolkitSpec()
	a := ad(t, `[ClusterId=12; ProcId=3; JobStatus=2]`)
	a.InsertAttrString(AttrIriJobSpec, EncodeSpec(spec))
	j, ok := JobFromAd(a, time.Now(), "", true)
	if !ok || j.Id != "12.3" || j.Status.State != api.JobStateActive || j.JobSpec == nil || *j.JobSpec.Executable != "/bin/echo" {
		t.Errorf("job = %+v", j)
	}
	j, _ = JobFromAd(a, time.Now(), "", false)
	if j.JobSpec != nil {
		t.Error("job_spec returned without include_spec")
	}
	if _, ok := JobFromAd(ad(t, `[ClusterId=12; ProcId=-1]`), time.Now(), "", false); ok {
		t.Error("a cluster ad became a job")
	}
	for _, s := range []api.JobState{api.JobStateCompleted, api.JobStateFailed, api.JobStateCanceled} {
		if !Terminal(s) {
			t.Errorf("%s is not terminal", s)
		}
	}
	for _, s := range []api.JobState{api.JobStateNew, api.JobStateQueued, api.JobStateHeld, api.JobStateActive} {
		if Terminal(s) {
			t.Errorf("%s is terminal", s)
		}
	}
}
