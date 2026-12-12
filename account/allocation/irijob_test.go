package allocation

import (
	"testing"

	"github.com/bbockelm/htcondor-iri/backend/jobspec"
	"github.com/bbockelm/htcondor-iri/backend/tasks"
)

// The attribute that marks API jobs is the one the API sets, and task
// jobs carry the task attribute the filter leaves out.
func TestIriJobAttribute(t *testing.T) {
	if AttrIriJob != jobspec.AttrIriJob {
		t.Errorf("AttrIriJob %q; the API sets %q", AttrIriJob, jobspec.AttrIriJob)
	}
	if tasks.AttrTask != "IriTask" {
		t.Errorf("task jobs carry %q; the filter leaves out IriTask", tasks.AttrTask)
	}
}
