package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func runCmd(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestVersion(t *testing.T) {
	code, out, _ := runCmd("version")
	if code != 0 || !strings.HasPrefix(out, "htcondor-iri ") {
		t.Errorf("version: %d %q", code, out)
	}
}

func TestUsage(t *testing.T) {
	if code, _, errs := runCmd(); code != 2 || !strings.Contains(errs, "serve") {
		t.Errorf("no args: %d %q", code, errs)
	}
	if code, _, _ := runCmd("bogus"); code != 2 {
		t.Errorf("unknown command: %d", code)
	}
}

func TestStubs(t *testing.T) {
	for _, c := range []string{"fsop", "incident", "event", "issuer"} {
		code, _, errs := runCmd(c, "anything")
		if code != 2 || !strings.Contains(errs, "not built yet") {
			t.Errorf("%s: %d %q", c, code, errs)
		}
	}
}

func TestConfigCheck(t *testing.T) {
	t.Setenv("CONDOR_CONFIG", "ONLY_ENV")
	path, _ := filepath.Abs("../../examples/ap-colocated.conf")
	code, out, errs := runCmd("config", "check", "-config", path)
	if code != 0 {
		t.Fatalf("config check: %d %s", code, errs)
	}
	for _, want := range []string{
		"backend:   AP",
		"compute     pool     376d8b97-be9d-50d5-af5b-66b1946b4f3e",
		"filesystem  staging  992240f4-9953-50f9-a967-914dda8da43d  /staging",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}

	bad := filepath.Join(t.TempDir(), "bad.conf")
	if err := writeFile(bad, "IRI_BACKEND = nope\n"); err != nil {
		t.Fatal(err)
	}
	code, _, errs = runCmd("config", "check", "-config", bad)
	if code != 1 || !strings.Contains(errs, "IRI_BACKEND") || !strings.Contains(errs, "IRI_FACILITY_NAME") {
		t.Errorf("bad config: %d %q", code, errs)
	}
	if code, _, _ := runCmd("config"); code != 2 {
		t.Errorf("config without check: %d", code)
	}
}
