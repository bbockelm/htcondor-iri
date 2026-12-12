// Command iri-ap-firsttest runs the AP-mode first tests (task jobs, task
// latency, remote submit, identity, htcondordb, idempotency) against the
// test/env/ap environment, using golang-htcondor the
// way htcondor-iri will. It runs inside the containers (see run.sh); each
// subcommand prints one or more machine-readable lines:
//
//	RESULT {"test":"a","status":"PASS",...}
//
// Subcommands:
//
//	mint       (root, on the AP) mint IDTOKENs into files for the other steps
//	task       (a)/(b): task jobs through SubmitRemote + spool + cedar fetch
//	remote     (c): non-spooled Submit from the ap-remote container
//	checkfile  (c): on the AP, check the output file the shadow wrote
//	fsfirst    (d): the known trap, FS left in the client's methods
//	logscan    (d): the schedd's D_COMMAND identities between two offsets
//	logmark    print the SchedLog size, for logscan
//	mirror     (e): jobs and history rows in htcondordb
//	idem       (f): the idempotency guard against the schedd and htcondordb
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: iri-ap-firsttest <mint|task|remote|checkfile|fsfirst|logscan|logmark|mirror|idem> [flags]")
		os.Exit(2)
	}
	cmds := map[string]func([]string) error{
		"mint":      cmdMint,
		"task":      cmdTask,
		"remote":    cmdRemote,
		"checkfile": cmdCheckFile,
		"fsfirst":   cmdFSFirst,
		"logscan":   cmdLogScan,
		"logmark":   cmdLogMark,
		"mirror":    cmdMirror,
		"idem":      cmdIdem,
	}
	run, ok := cmds[os.Args[1]]
	if !ok {
		names := make([]string, 0, len(cmds))
		for n := range cmds {
			names = append(names, n)
		}
		sort.Strings(names)
		fmt.Fprintf(os.Stderr, "unknown subcommand %q; one of %v\n", os.Args[1], names)
		os.Exit(2)
	}
	if err := run(os.Args[2:]); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", os.Args[1], err)
		os.Exit(1)
	}
}

// result is one machine-readable outcome line.
type result struct {
	Test    string         `json:"test"`
	Status  string         `json:"status"` // PASS, FAIL or INFO
	Summary string         `json:"summary"`
	Details map[string]any `json:"details,omitempty"`
}

func emit(r result) {
	b, err := json.Marshal(r)
	if err != nil {
		panic(err)
	}
	fmt.Printf("RESULT %s\n", b)
}

// pass or fail by cond.
func verdict(cond bool) string {
	if cond {
		return "PASS"
	}
	return "FAIL"
}
