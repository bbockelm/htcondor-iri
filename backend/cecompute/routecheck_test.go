package cecompute

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The outputs are condor_ce_job_router_info -match-jobs -diagnostic from
// the ce-slurm environment (HTCondor-CE 26.1, two BLAHP routes).
func TestParseMatchCapturedOutputs(t *testing.T) {
	routes := []string{"Slurm_debug", "Slurm_short"}
	m, err := ParseMatch(readTestdata(t, "router_info_match.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if m.Route != "Slurm_debug" || m.Candidates != 1 || !slices.Equal(m.Routes, routes) {
		t.Errorf("match: %+v", m)
	}
	if !strings.Contains(m.Umbrella, "target.Owner isnt Undefined") {
		t.Errorf("umbrella constraint not read: %q", m.Umbrella)
	}

	m, err = ParseMatch(readTestdata(t, "router_info_nomatch.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if m.Route != "" || m.Candidates != 0 || !slices.Equal(m.Routes, routes) {
		t.Errorf("no match: %+v", m)
	}

	// The tool read no job at all (an unreadable or empty ad file): no
	// count, which must not pass as "no route".
	if _, err := ParseMatch(readTestdata(t, "router_info_nojobs.txt")); err == nil {
		t.Error("output without a candidate count was accepted")
	}
}

func TestParseMatchInconsistent(t *testing.T) {
	if _, err := ParseMatch([]byte("2 candidate jobs found\n")); err == nil {
		t.Error("candidates without a route name were accepted")
	}
	m, err := ParseMatch([]byte("Found candidate job src=1.0,route=A\r\nFound candidate job src=1.0,route=B\n1 candidate jobs found\n"))
	if err != nil || m.Route != "A" {
		t.Errorf("first route wins: %+v %v", m, err)
	}
}

// fakeTool writes a stand-in for condor_ce_job_router_info that records
// its arguments and the ad file's mode and content, then prints canned
// output (and, for -route-jobs, writes canned routed ads).
func fakeTool(t *testing.T, output, routed string) (cmd, logDir string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "out.txt"), []byte(output), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "routed.ad"), []byte(routed), 0o644); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
d=` + dir + `
echo "$@" > $d/args
for a in "$@"; do last=$a; done
ls -l "$last" | cut -c1-10 > $d/mode
cp "$last" $d/ad
if [ "$1" = -route-jobs ]; then cp $d/routed.ad "$2"; fi
cat $d/out.txt
`
	cmd = filepath.Join(dir, "router_info")
	if err := os.WriteFile(cmd, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return cmd, dir
}

func TestExecRouteChecker(t *testing.T) {
	cmd, dir := fakeTool(t, string(readTestdata(t, "router_info_match.txt")), "HostNumber = 2\nRouteName = \"Slurm_debug\"\n")
	rc := &ExecRouteChecker{Command: cmd, TempDir: t.TempDir()}
	ad := classad.New()
	ad.InsertAttrString("Owner", "alice")
	ad.InsertAttrString("queue", "debug")

	m, err := rc.Match(context.Background(), ad)
	if err != nil {
		t.Fatal(err)
	}
	if m.Route != "Slurm_debug" {
		t.Errorf("route = %q", m.Route)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	if !strings.HasPrefix(string(args), "-match-jobs -diagnostic -jobads ") {
		t.Errorf("args = %q", args)
	}
	mode, _ := os.ReadFile(filepath.Join(dir, "mode"))
	if strings.TrimSpace(string(mode)) != "-rw-r--r--" {
		t.Errorf("the ad file is %s; the tool reads it as the condor account, so it must be world-readable", mode)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "ad"))
	back, err := classad.ParseOld(string(got))
	if err != nil {
		t.Fatal(err)
	}
	if o, _ := back.EvaluateAttrString("Owner"); o != "alice" {
		t.Errorf("ad written: %s", got)
	}

	routed, err := rc.Route(context.Background(), ad)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := routed.EvaluateAttrInt("HostNumber"); n != 2 {
		t.Errorf("routed HostNumber = %d", n)
	}
	// Temp files are gone.
	left, _ := filepath.Glob(filepath.Join(rc.TempDir, "*"))
	if len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestExecRouteCheckerNoRoutedAd(t *testing.T) {
	cmd, _ := fakeTool(t, "", "")
	rc := &ExecRouteChecker{Command: cmd, TempDir: t.TempDir()}
	routed, err := rc.Route(context.Background(), classad.New())
	if err != nil || routed != nil {
		t.Errorf("no route: %v %v", routed, err)
	}
}

func TestExecRouteCheckerToolFails(t *testing.T) {
	rc := &ExecRouteChecker{Command: "/bin/false"}
	if _, err := rc.Match(context.Background(), classad.New()); err == nil {
		t.Error("a failing tool passed")
	}
	rc = &ExecRouteChecker{Command: filepath.Join(t.TempDir(), "missing")}
	if _, err := rc.Match(context.Background(), classad.New()); err == nil {
		t.Error("a missing tool passed")
	}
}
