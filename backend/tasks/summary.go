package tasks

import (
	"encoding/base64"
	"encoding/json"
	"slices"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/bbockelm/htcondor-iri/api"
)

// Attrs returns the projection Summarize needs from a task job ad.
func Attrs() []string { return slices.Clone(jobAttrs) }

// Summary is what a read-only view shows of one task job ad.
type Summary struct {
	ID     string // the task id, "<cluster>.<proc>-<nonce>"
	Owner  string
	Op     string
	Status api.TaskStatus
	// Result is the task's result when the ad holds it (failures the
	// server reports itself, or a result already read into the ad); nil
	// when it is still only in the job's spool.
	Result *map[string]any
	// Args is the request body the task was submitted with.
	Args     map[string]any
	ExitCode int
	Resource string
	Deleted  bool
}

// Summarize reads a task job ad the way Tasks does, without fetching
// anything from the schedd. ok is false for an ad that is not a task job.
func Summarize(ad *classad.ClassAd, inQueue bool) (s Summary, ok bool) {
	j := jobOf(ad, inQueue)
	if !j.Task || j.Nonce == "" {
		return Summary{}, false
	}
	status, res, needResult := state(j)
	if needResult {
		res = nil
		if j.Result != "" {
			res = decodeResult(j.Result)
		}
	}
	args := map[string]any{}
	if raw, err := base64.StdEncoding.DecodeString(j.Args); err == nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			args = map[string]any{}
		}
	}
	return Summary{
		ID:       FormatID(j.Cluster, j.Proc, j.Nonce),
		Owner:    j.Owner,
		Op:       j.Op,
		Status:   status,
		Result:   res,
		Args:     args,
		ExitCode: j.ExitCode,
		Resource: j.Resource,
		Deleted:  j.Deleted,
	}, true
}
