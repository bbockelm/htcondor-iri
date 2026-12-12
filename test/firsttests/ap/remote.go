package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
)

// cmdRemote is test (c): from the ap-remote container, submit with the
// LOCAL Submit path (no spooling) a vanilla job whose initialdir and output
// name paths on the AP, and follow it to completion.
func cmdRemote(args []string) error {
	fs := flag.NewFlagSet("remote", flag.ExitOnError)
	userName := fs.String("user", "alice", "whose token to act with")
	dir := fs.String("dir", "/home/alice/iri-c", "initialdir on the AP")
	marker := fs.String("marker", "", "string the job echoes into its output")
	timeout := fs.Duration("timeout", 180*time.Second, "completion deadline")
	_ = fs.Parse(args)
	if *marker == "" {
		*marker = "iri-c-" + nonce()
	}

	ctx := context.Background()
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	tok, err := readToken(*userName)
	if err != nil {
		return err
	}
	ctx, sec, err := tokenContext(ctx, tok)
	if err != nil {
		return err
	}
	schedd, _, err := locateSchedd(ctx, cfg)
	if err != nil {
		return err
	}
	_, statErr := os.Stat(*dir)
	submit := fmt.Sprintf(`universe = vanilla
executable = /bin/sh
transfer_executable = false
arguments = "-c 'id -u; id -un; echo %s'"
initialdir = %s
output = out.txt
error = err.txt
log = job.log
should_transfer_files = YES
when_to_transfer_output = ON_EXIT
request_cpus = 1
request_memory = 64
request_disk = 1024
MY.IriJob = true
queue
`, *marker, *dir)
	t0 := time.Now()
	clusterStr, err := schedd.Submit(ctx, submit)
	if err != nil {
		emit(result{Test: "c", Status: "FAIL", Summary: "remote non-spooled Submit was refused", Details: map[string]any{
			"error": err.Error(), "dir_exists_on_client": statErr == nil}})
		return nil
	}
	cluster, _ := strconv.Atoi(clusterStr)
	_ = schedd.RescheduleWithOptions(ctx, &htcondor.RescheduleOptions{Force: true})

	// Read the queued ad back: what the schedd recorded as Iwd and Owner.
	ads, _, qerr := schedd.QueryWithOptions(ctx, fmt.Sprintf("ClusterId == %d && ProcId == 0", cluster),
		&htcondor.QueryOptions{Projection: []string{"Owner", "User", "Iwd", "Out", "Err", "UserLog", "ShouldTransferFiles", "JobUniverse"}})
	queued := map[string]string{}
	if qerr == nil && len(ads) == 1 {
		for _, a := range []string{"Owner", "User", "Iwd", "Out", "Err", "UserLog", "ShouldTransferFiles"} {
			queued[a], _ = ads[0].EvaluateAttrString(a)
		}
	}

	// A local submission leaves the queue on completion (LeaveJobInQueue
	// false), so completion is "gone from the queue, then in history".
	var final jobState
	deadline := time.Now().Add(*timeout)
	for {
		st, err := queryJob(ctx, schedd, cluster)
		if errors.Is(err, errGone) {
			break
		}
		if err != nil {
			return err
		}
		final = st
		if st.Status == 5 || st.Status == 3 {
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	elapsed := time.Since(t0)
	hist, herr := schedd.QueryHistory(ctx, fmt.Sprintf("ClusterId == %d", cluster),
		[]string{"ClusterId", "Owner", "JobStatus", "ExitCode", "Iwd", "Out", "RemoteHost", "LastRemoteHost"})
	h := map[string]any{}
	if herr == nil && len(hist) > 0 {
		h["Owner"], _ = hist[0].EvaluateAttrString("Owner")
		h["JobStatus"], _ = hist[0].EvaluateAttrInt("JobStatus")
		h["ExitCode"], _ = hist[0].EvaluateAttrInt("ExitCode")
		h["Iwd"], _ = hist[0].EvaluateAttrString("Iwd")
		h["LastRemoteHost"], _ = hist[0].EvaluateAttrString("LastRemoteHost")
	}
	ok := herr == nil && len(hist) == 1 && h["Owner"] == *userName && h["JobStatus"] == int64(4) && h["ExitCode"] == int64(0)
	emit(result{Test: "c", Status: verdict(ok), Summary: "non-spooled Submit from ap-remote accepted and completed; output checked on the AP by checkfile",
		Details: map[string]any{
			"cluster": cluster, "marker": *marker, "dir_exists_on_client": statErr == nil,
			"client_auth_methods": methodNames(sec.AuthMethods), "queued_ad": queued,
			"last_queue_state": final, "history": h, "history_error": errString(herr),
			"submit_to_history_ms": ms(elapsed),
		}})
	return nil
}

// cmdCheckFile is the AP half of test (c): the output the shadow wrote.
func cmdCheckFile(args []string) error {
	fs := flag.NewFlagSet("checkfile", flag.ExitOnError)
	p := fs.String("path", "/home/alice/iri-c/out.txt", "file on the AP")
	owner := fs.String("owner", "alice", "expected owning user")
	marker := fs.String("marker", "", "string the file must contain")
	_ = fs.Parse(args)
	uid, err := lookupUID(*owner)
	if err != nil {
		return err
	}
	st, err := os.Stat(*p)
	if err != nil {
		emit(result{Test: "c-output", Status: "FAIL", Summary: "output file missing on the AP", Details: map[string]any{"path": *p, "error": err.Error()}})
		return nil
	}
	sys := st.Sys().(*syscall.Stat_t)
	body, _ := os.ReadFile(*p)
	lines := strings.Fields(string(body))
	ranAsUID := len(lines) > 0 && lines[0] == strconv.Itoa(uid)
	dirEntries := []string{}
	if ents, err := os.ReadDir(filepath.Dir(*p)); err == nil {
		for _, e := range ents {
			info, _ := e.Info()
			if info != nil {
				dirEntries = append(dirEntries, fmt.Sprintf("%s uid=%d", e.Name(), info.Sys().(*syscall.Stat_t).Uid))
			}
		}
	}
	ok := int(sys.Uid) == uid && strings.Contains(string(body), *marker) && ranAsUID
	emit(result{Test: "c-output", Status: verdict(ok), Summary: "job output written at the AP path, owned by the user, produced by the user's uid",
		Details: map[string]any{"path": *p, "file_uid": sys.Uid, "want_uid": uid, "content": string(body),
			"job_ran_as_uid": ranAsUID, "dir": dirEntries}})
	return nil
}
