package jobspec

import (
	"strings"
	"testing"

	htcondor "github.com/htcondor/golang-htcondor"

	"github.com/bbockelm/htcondor-iri/api"
)

// sentAs is what the schedd stores for a string attribute written as
// MY.Note = "<value>" in a submit file and submitted through
// golang-htcondor: Schedd.Submit sends each attribute in the old ClassAd
// syntax, as condor_submit does (expr.UnparseOld()), and the schedd's
// SetAttribute parser (ParseOldString) reads it.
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
	wire = e.UnparseOld()
	stored, ok := ParseOldString(wire)
	if !ok {
		t.Fatalf("%s does not parse as a SetAttribute string", wire)
	}
	return adValue, stored, wire
}

// TestSubmitStringRoundTrip: Translate writes only SubmitSafe strings
// into a submit file, and the schedd stores each of them as written,
// backslashes included. A string the submit language cannot carry (here,
// one with a double quote) is set after the submit as an Exact attribute
// through Literal, and the schedd stores it as given.
func TestSubmitStringRoundTrip(t *testing.T) {
	// Every SubmitSafe string round-trips through the submit file.
	vals := []string{"", "café", "\u2028x", "😀", "\u00a0", "\ufffd", "a'b", "/*x*/", "x//y", "x # y", "{a}", "[b]",
		`C:\temp`, `C:\`, `\`, `\\`, `a\\b`, `\n`, `\t`, `x\ y`, `'\'`, `a\#b`}
	for r := rune(0x20); r < 0x7f; r++ {
		vals = append(vals, "a"+string(r)+"b", string(r)+`\`)
	}
	safe, backslashed := 0, 0
	for _, v := range vals {
		if !SubmitSafe(v) {
			continue
		}
		safe++
		if strings.Contains(v, `\`) {
			backslashed++
		}
		adValue, stored, wire := sentAs(t, v)
		if adValue != v || stored != v {
			t.Errorf("SubmitSafe value %q: the job ad has %q, sent as %s, stored as %q", v, adValue, wire, stored)
		}
	}
	if safe < 190 || backslashed < 100 {
		t.Fatalf("only %d of %d values were SubmitSafe (%d with a backslash); the sweep proves little", safe, len(vals), backslashed)
	}

	// A backslash, even one ending the value, goes into the submit file.
	for _, v := range []string{`C:\temp`, `C:\`} {
		sub, err := Translate(api.JobSpec{Executable: ptr("/bin/echo"), Arguments: &[]string{v}, Directory: ptr("/tmp")}, baseOpts())
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := sub.Exact["Arguments"]; ok || !strings.Contains(sub.File, `MY.Arguments = "'`+v+`'"`) {
			t.Errorf("the argument %q is not in the submit file:\n%s\nexact: %v", v, sub.File, sub.Exact)
		}
	}

	// A backslash before a double quote: not SubmitSafe for the quote,
	// and carried as an Exact attribute whose Literal the schedd reads
	// back unchanged.
	for _, v := range []string{`a\"b`, `C:\"`, `\"\`} {
		if SubmitSafe(v) {
			t.Fatalf("%q is SubmitSafe", v)
		}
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
		if want := htcondor.QuoteSetAttributeString(args); lit != want {
			t.Errorf("Literal(%q) = %s, golang-htcondor writes %s", args, lit, want)
		}
	}
}
