package jobspec

import (
	"fmt"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/bbockelm/htcondor-iri/api"
)

// HTCondor JobStatus values.
const (
	JobIdle               = 1
	JobRunning            = 2
	JobRemoved            = 3
	JobCompleted          = 4
	JobHeld               = 5
	JobTransferringOutput = 6
	JobSuspended          = 7
)

// HoldReasonCode values the mapping treats specially.
const (
	HoldSubmittedOnHold = 15
	HoldSpoolingInput   = 16
)

// PendingGrace is how long a job held for its post-submit attributes
// (IriPending) reads as queued. Past it, the submission was cut short and
// the job reads as held, with a message saying so.
const PendingGrace = 2 * time.Minute

// StatusAttrs are the job attributes Status and JobFromAd read; queries
// project onto them.
var StatusAttrs = []string{
	"ClusterId", "ProcId", "Owner", "JobStatus", "EnteredCurrentStatus", "QDate",
	"HoldReason", "HoldReasonCode", "HoldReasonSubCode", "RemoveReason",
	"ExitCode", "ExitBySignal", "ExitSignal", "EnteredHistoryTime", "CompletionDate",
	AttrIriJob, AttrIriJobSpec, AttrIriRequestHash, AttrIriNotes, AttrIriPending,
	AttrIriLastUpdateKey, AttrIriLastUpdateHash, "IdempotencyKey",
}

// JobID is the IRI id of the job ad, "<cluster>.<proc>".
func JobID(ad *classad.ClassAd) (string, bool) {
	c, ok1 := ad.EvaluateAttrInt("ClusterId")
	p, ok2 := ad.EvaluateAttrInt("ProcId")
	if !ok1 || !ok2 || p < 0 {
		return "", false
	}
	return fmt.Sprintf("%d.%d", c, p), true
}

// Status maps a job ad to an IRI job status:
//
//	Idle                                  queued
//	Held, spooling input (16)             queued
//	Held, IriPending (or IriPending false
//	  and still on the submit hold, 15),
//	  within PendingGrace                 queued
//	Held, otherwise                       held, message = HoldReason
//	Running, transferring output          active
//	Suspended                             active, meta_data.suspended
//	Removed                               canceled
//	Completed, ExitCode 0                 completed
//	Completed, otherwise                  failed (exit_code or meta_data.signal)
//
// schedd, when not empty, is reported in meta_data.
func Status(ad *classad.ClassAd, now time.Time, schedd string) api.JobStatus {
	meta := map[string]any{}
	if c, ok := ad.EvaluateAttrInt("ClusterId"); ok {
		meta["cluster_id"] = c
	}
	if p, ok := ad.EvaluateAttrInt("ProcId"); ok {
		meta["proc_id"] = p
	}
	if schedd != "" {
		meta["schedd"] = schedd
	}
	if notes, ok := ad.EvaluateAttrString(AttrIriNotes); ok && notes != "" {
		meta["notes"] = strings.Split(notes, "; ")
	}

	st := api.JobStatus{}
	if t, ok := ad.EvaluateAttrNumber("EnteredCurrentStatus"); ok {
		st.Time = &t
	} else if t, ok := ad.EvaluateAttrNumber("QDate"); ok {
		st.Time = &t
	}
	msg := func(format string, args ...any) { s := fmt.Sprintf(format, args...); st.Message = &s }

	code, _ := ad.EvaluateAttrInt("JobStatus")
	switch code {
	case JobIdle:
		st.State = api.JobStateQueued
		msg("Waiting in the queue")
	case JobHeld:
		hcode, hasCode := ad.EvaluateAttrInt("HoldReasonCode")
		if hasCode {
			meta["hold_reason_code"] = hcode
		}
		if sub, ok := ad.EvaluateAttrInt("HoldReasonSubCode"); ok {
			meta["hold_reason_subcode"] = sub
		}
		pending, ours := ad.EvaluateAttrBool(AttrIriPending)
		// The submitter clears IriPending before it releases the job, so
		// a read between the two sees the submit hold with IriPending
		// false: still being submitted.
		releasing := ours && hasCode && hcode == HoldSubmittedOnHold
		switch {
		case hasCode && hcode == HoldSpoolingInput:
			st.State = api.JobStateQueued
			msg("Waiting for input files")
		case (pending || releasing) && st.Time != nil && now.Sub(time.Unix(int64(*st.Time), 0)) < PendingGrace:
			st.State = api.JobStateQueued
			msg("Being submitted")
		case pending || releasing:
			st.State = api.JobStateHeld
			msg("The submission of this job did not finish; cancel it and submit again")
		default:
			st.State = api.JobStateHeld
			reason, _ := ad.EvaluateAttrString("HoldReason")
			if reason == "" {
				reason = "Held"
			}
			msg("%s", reason)
		}
	case JobRunning:
		st.State = api.JobStateActive
		msg("Running")
	case JobTransferringOutput:
		st.State = api.JobStateActive
		msg("Transferring output")
	case JobSuspended:
		st.State = api.JobStateActive
		meta["suspended"] = true
		msg("Suspended")
	case JobRemoved:
		st.State = api.JobStateCanceled
		if r, ok := ad.EvaluateAttrString("RemoveReason"); ok && r != "" {
			msg("Canceled: %s", r)
		} else {
			msg("Canceled")
		}
	case JobCompleted:
		bySignal, _ := ad.EvaluateAttrBool("ExitBySignal")
		exit, hasExit := ad.EvaluateAttrInt("ExitCode")
		switch {
		case bySignal:
			st.State = api.JobStateFailed
			if sig, ok := ad.EvaluateAttrInt("ExitSignal"); ok {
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
		// No other JobStatus value is defined; one that appears anyway
		// is reported as queued rather than refused.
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

// JobFromAd builds the IRI job for ad. withSpec adds job_spec from
// IriJobSpec when the ad carries one.
func JobFromAd(ad *classad.ClassAd, now time.Time, schedd string, withSpec bool) (api.Job, bool) {
	id, ok := JobID(ad)
	if !ok {
		return api.Job{}, false
	}
	st := Status(ad, now, schedd)
	j := api.Job{Id: id, Status: &st}
	if withSpec {
		if v, ok := ad.EvaluateAttrString(AttrIriJobSpec); ok {
			if spec, err := DecodeSpec(v); err == nil {
				j.JobSpec = spec
			}
		}
	}
	return j, true
}
