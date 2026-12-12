package main

import (
	"bytes"
	"os"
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
	for _, c := range []string{"incident", "event", "issuer"} {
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

// TestFsop runs the fsop subcommand as a task job does: request.json in the
// working directory, result.json written beside it, the exit code per the
// fsop contract.
func TestFsop(t *testing.T) {
	root := t.TempDir()
	if err := writeFile(filepath.Join(root, "hello.txt"), "hi\n"); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	t.Chdir(work)
	req := `{"root":"` + root + `","args":{"path":"` + root + `/hello.txt"}}`
	if err := writeFile("request.json", req); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runCmd("fsop", "checksum"); code != 0 {
		t.Fatalf("fsop checksum: exit %d", code)
	}
	res, err := os.ReadFile("result.json")
	if err != nil || !strings.Contains(string(res), `"algorithm":"SHA-256"`) {
		t.Errorf("result.json = %s (%v)", res, err)
	}
	if err := writeFile("request.json", `{"root":"`+root+`","args":{"path":"/etc/passwd"}}`); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runCmd("fsop", "checksum"); code != 7 {
		t.Errorf("escape: exit %d, want 7 (outside root)", code)
	}
	res, _ = os.ReadFile("result.json")
	if !strings.Contains(string(res), `"output":"Error: `) {
		t.Errorf("escape result.json = %s", res)
	}
}
