package jobspec

import (
	"strings"
	"testing"

	htcondor "github.com/htcondor/golang-htcondor"

	"github.com/bbockelm/htcondor-iri/api"
)

// sentAs is what the schedd stores for a string attribute written as
// MY.Note = "<value>" in a submit file and submitted through
// golang-htcondor: Schedd.Submit sends each attribute as expr.String(),
// and the schedd's SetAttribute parser (ParseOldString) reads it.
func sentAs(t *testing.T, value string) (adValue, stored, wire string) {
	t.Helper()
	sf, err := htcondor.ParseSubmitFile(strings.NewReader("executable = /bin/true\nMY.Note = \"" + value + "\"\nqueue\n"))
	if err != nil {
		t.Fatal(err)
	}
	ad, err := sf.MakeJobAd(htcondor.JobID{Cluster: 1, Proc: 0}, nil)
	if err != nil {
		t.Fatal(err)
	}
	adValue, _ = ad.EvaluateAttrString("Note")
	e, _ := ad.Lookup("Note")
	stored, ok := ParseOldString(e.String())
	if !ok {
		t.Fatalf("%s does not parse as a SetAttribute string", e.String())
	}
	return adValue, stored, e.String()
}

// TestReview_SubmitStringRoundTrip: a string attribute written in a submit
// file and submitted through golang-htcondor should be read back by the
// schedd as the value the submit file gave it.
//
// golang-htcondor sends the new ClassAd syntax (`"C:\\temp"`) to a parser
// of the old syntax, where a backslash is an ordinary character, so a
// submit-file value with a backslash is stored with it doubled. That is
// golang-htcondor's to fix. What this package controls is which strings it
// writes into a submit file: only SubmitSafe ones, which arrive unchanged;
// any other, the reviewer's backslash included, is set after the submit
// as an Exact attribute through Literal.
func TestReview_SubmitStringRoundTrip(t *testing.T) {
	// Every SubmitSafe string round-trips through the submit file.
	vals := []string{"", "café", "\u2028x", "😀", "\u00a0", "\ufffd", "a'b", "/*x*/", "x//y", "x # y", "{a}", "[b]"}
	for r := rune(0x20); r < 0x7f; r++ {
		vals = append(vals, "a"+string(r)+"b")
	}
	safe := 0
	for _, v := range vals {
		if !SubmitSafe(v) {
			continue
		}
		safe++
		adValue, stored, wire := sentAs(t, v)
		if adValue != v || stored != v {
			t.Errorf("SubmitSafe value %q: the job ad has %q, sent as %s, stored as %q", v, adValue, wire, stored)
		}
	}
	if safe < 90 {
		t.Fatalf("only %d of %d values were SubmitSafe; the sweep proves little", safe, len(vals))
	}

	// The reviewer's value: not SubmitSafe, so it does not round-trip
	// through a submit file...
	const v = `C:\temp`
	if SubmitSafe(v) {
		t.Fatalf("%q is SubmitSafe", v)
	}
	if _, stored, _ := sentAs(t, v); stored == v {
		t.Logf("golang-htcondor now sends %q unchanged; SubmitSafe could admit backslashes", v)
	}
	// ...and Translate carries it as an Exact attribute instead, whose
	// Literal the schedd reads back unchanged.
	sub, err := Translate(api.JobSpec{Executable: ptr("/bin/echo"), Arguments: &[]string{v}, Directory: ptr("/tmp")}, baseOpts())
	if err != nil {
		t.Fatal(err)
	}
	args, ok := sub.Exact["Arguments"]
	if !ok || strings.Contains(sub.File, v) {
		t.Fatalf("the argument %q went into the submit file:\n%s", v, sub.File)
	}
	lit, ok := Literal(args)
	if !ok {
		t.Fatalf("Literal(%q) refused", args)
	}
	if got, ok := ParseOldString(lit); !ok || got != args || !strings.Contains(got, v) {
		t.Errorf("Exact Arguments %q sent as %s is stored as %q", args, lit, got)
	}
}
