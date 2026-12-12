package jobspec

import (
	"strings"
	"testing"

	htcondor "github.com/htcondor/golang-htcondor"
)

// TestReview_SubmitStringRoundTrip: a string attribute written in a submit
// file and submitted through golang-htcondor (Schedd.Submit sends each
// attribute as expr.String()) should be read back by the schedd's
// SetAttribute parser (ParseOldString) as the value the submit file
// gave it. Expected: equal values.
func TestReview_SubmitStringRoundTrip(t *testing.T) {
	sf, err := htcondor.ParseSubmitFile(strings.NewReader("executable = /bin/true\nMY.Note = \"C:\\temp\"\nqueue\n"))
	if err != nil {
		t.Fatal(err)
	}
	ad, err := sf.MakeJobAd(htcondor.JobID{Cluster: 1, Proc: 0}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := ad.EvaluateAttrString("Note")
	e, _ := ad.Lookup("Note")
	got, ok := ParseOldString(e.String())
	if !ok || got != want {
		t.Errorf("submit file value %q is sent as %s, which the schedd reads as %q", want, e.String(), got)
	}
}
