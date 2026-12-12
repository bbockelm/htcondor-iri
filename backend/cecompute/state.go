package cecompute

import (
	"fmt"
	"strings"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/bbockelm/htcondor-iri/api"
)

// HTCondor JobStatus values.
const (
	jobIdle               = 1
	jobRunning            = 2
	jobRemoved            = 3
	jobCompleted          = 4
	jobHeld               = 5
	jobTransferringOutput = 6
	jobSuspended          = 7
)

// holdSpoolingInput is the HoldReasonCode of a job waiting for its input.
const holdSpoolingInput = 16

// SourceAttrs are the source-job attributes the status reads.
var SourceAttrs = []string{
	"ClusterId", "ProcId", "Owner", "JobStatus", "EnteredCurrentStatus", "QDate",
	"HoldReason", "HoldReasonCode", "HoldReasonSubCode", "RemoveReason",
	"ExitCode", "ExitBySignal", "ExitSignal", "EnteredHistoryTime", "CompletionDate",
	"RoutedToJobId", "RoutedFromJobId", "JobUniverse",
	AttrIriJob, AttrIriJobSpec, AttrIriRequestHash, AttrIriResource, AttrIriNotes, "IdempotencyKey",
}

// RoutedAttrs are the routed-job attributes the status reads.
var RoutedAttrs = []string{
	"ClusterId", "ProcId", "RoutedFromJobId", "JobStatus", "GridJobId", "GridResource", "RouteName",
	"HoldReason", "HoldReasonCode", "HoldReasonSubCode", "EnteredCurrentStatus",
}

// JobID is the IRI id of a job ad, "<cluster>.<proc>".
func JobID(ad *classad.ClassAd) (string, bool) {
	c, ok1 := ad.EvaluateAttrInt("ClusterId")
	p, ok2 := ad.EvaluateAttrInt("ProcId")
	if !ok1 || !ok2 || p < 0 {
		return "", false
	}
	return fmt.Sprintf("%d.%d", c, p), true
}

// BatchJobID returns the batch system's job id from a routed job's
// GridJobId ("batch slurm <sandbox> slurm/<date>/<id>"), or "".
func BatchJobID(gridJobID string) (system, id string) {
	f := strings.Fields(gridJobID)
	if len(f) < 4 || f[0] != "batch" {
		return "", ""
	}
	parts := strings.Split(f[3], "/")
	return f[1], parts[len(parts)-1]
}

// Status maps a source job, and its routed job when known, to an IRI job
// status:
//
//	Idle                                  queued
//	Held, spooling input (16)             queued
//	Held, otherwise                       held, message = HoldReason
//	Running, transferring output          active
//	Suspended                             active, meta_data.suspended
//	Removed                               canceled
//	Completed, ExitCode 0                 completed
//	Completed, otherwise                  failed (exit_code or meta_data.signal)
//
// A routed job that is held while its source job is not finished makes
// the job held, with the routed job's reason: the batch system refused it
// (a bad account, say), and the source job alone would read queued.
func Status(src, routed *classad.ClassAd, schedd string) api.JobStatus {
	meta := map[string]any{}
	if c, ok := src.EvaluateAttrInt("ClusterId"); ok {
		meta["cluster_id"] = c
	}
	if p, ok := src.EvaluateAttrInt("ProcId"); ok {
		meta["proc_id"] = p
	}
	if schedd != "" {
		meta["schedd"] = schedd
	}
	if notes, ok := src.EvaluateAttrString(AttrIriNotes); ok && notes != "" {
		meta["notes"] = strings.Split(notes, "; ")
	}
	if r, ok := src.EvaluateAttrString("RoutedToJobId"); ok && r != "" {
		meta["routed_job_id"] = r
	}
	routedHeld := false
	if routed != nil {
		if id, ok := JobID(routed); ok {
			meta["routed_job_id"] = id
		}
		if name, ok := routed.EvaluateAttrString("RouteName"); ok && name != "" {
			meta["route"] = name
		}
		if g, ok := routed.EvaluateAttrString("GridJobId"); ok {
			if sys, id := BatchJobID(g); id != "" {
				meta["batch_system"] = sys
				meta["batch_job_id"] = id
			}
		}
		if s, ok := routed.EvaluateAttrInt("JobStatus"); ok && s == jobHeld {
			routedHeld = true
		}
	}

	st := api.JobStatus{}
	if t, ok := src.EvaluateAttrNumber("EnteredCurrentStatus"); ok {
		st.Time = &t
	} else if t, ok := src.EvaluateAttrNumber("QDate"); ok {
		st.Time = &t
	}
	msg := func(format string, args ...any) { s := fmt.Sprintf(format, args...); st.Message = &s }
	held := func(ad *classad.ClassAd) {
		st.State = api.JobStateHeld
		if c, ok := ad.EvaluateAttrInt("HoldReasonCode"); ok {
			meta["hold_reason_code"] = c
		}
		if c, ok := ad.EvaluateAttrInt("HoldReasonSubCode"); ok {
			meta["hold_reason_subcode"] = c
		}
		reason, _ := ad.EvaluateAttrString("HoldReason")
		if reason == "" {
			reason = "Held"
		}
		msg("%s", reason)
	}

	code, _ := src.EvaluateAttrInt("JobStatus")
	switch code {
	case jobIdle:
		if routedHeld {
			held(routed)
			if t, ok := routed.EvaluateAttrNumber("EnteredCurrentStatus"); ok {
				st.Time = &t
			}
			break
		}
		st.State = api.JobStateQueued
		if _, routed := meta["routed_job_id"]; routed {
			msg("Waiting in the batch queue")
		} else {
			msg("Waiting in the queue")
		}
	case jobHeld:
		if c, ok := src.EvaluateAttrInt("HoldReasonCode"); ok && c == holdSpoolingInput {
			st.State = api.JobStateQueued
			msg("Waiting for input files")
			break
		}
		held(src)
	case jobRunning, jobTransferringOutput:
		if routedHeld {
			held(routed)
			break
		}
		st.State = api.JobStateActive
		msg("Running")
	case jobSuspended:
		st.State = api.JobStateActive
		meta["suspended"] = true
		msg("Suspended")
	case jobRemoved:
		st.State = api.JobStateCanceled
		if r, ok := src.EvaluateAttrString("RemoveReason"); ok && r != "" {
			msg("Canceled: %s", r)
		} else {
			msg("Canceled")
		}
	case jobCompleted:
		// A routed source job's EnteredCurrentStatus can stay at its
		// submit time; CompletionDate is when it finished.
		if t, ok := src.EvaluateAttrNumber("CompletionDate"); ok && t > 0 {
			st.Time = &t
		}
		bySignal, _ := src.EvaluateAttrBool("ExitBySignal")
		exit, hasExit := src.EvaluateAttrInt("ExitCode")
		switch {
		case bySignal:
			st.State = api.JobStateFailed
			if sig, ok := src.EvaluateAttrInt("ExitSignal"); ok {
				meta["signal"] = sig
				msg("Killed by signal %d", sig)
			} else {
				msg("Killed by a signal")
			}
		case !hasExit:
			st.State = api.JobStateFailed
			msg("Finished without an exit code")
		default:
			e := int(exit)
			st.ExitCode = &e
			if exit == 0 {
				st.State = api.JobStateCompleted
			} else {
				st.State = api.JobStateFailed
			}
			msg("Exited with code %d", exit)
		}
	default:
		st.State = api.JobStateQueued
		msg("Unknown HTCondor job status %d", code)
	}
	st.MetaData = &meta
	return st
}

// Terminal reports whether s is a final state.
func Terminal(s api.JobState) bool {
	return s == api.JobStateCompleted || s == api.JobStateFailed || s == api.JobStateCanceled
}

// JobFromAds builds the IRI job for a source job and its routed job (nil
// when unknown). withSpec adds job_spec from IriJobSpec.
func JobFromAds(src, routed *classad.ClassAd, schedd string, withSpec bool) (api.Job, bool) {
	id, ok := JobID(src)
	if !ok {
		return api.Job{}, false
	}
	st := Status(src, routed, schedd)
	j := api.Job{Id: id, Status: &st}
	if withSpec {
		if v, ok := src.EvaluateAttrString(AttrIriJobSpec); ok {
			if spec, err := DecodeSpec(v); err == nil {
				j.JobSpec = spec
			}
		}
	}
	return j, true
}
