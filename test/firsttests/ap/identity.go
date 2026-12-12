package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/htcondor/cedar/security"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
)

func schedLogPath(cfg *config.Config) string {
	if p := param(cfg, "SCHEDD_LOG"); p != "" {
		return p
	}
	return filepath.Join(param(cfg, "LOG"), "SchedLog")
}

func cmdLogMark(args []string) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	st, err := os.Stat(schedLogPath(cfg))
	if err != nil {
		return err
	}
	fmt.Println(st.Size())
	return nil
}

// handleReq matches daemon_core.cpp's D_COMMAND line:
// "Calling HandleReq <handler> (n) for command N (NAME) from <user> <peer>"
var handleReq = regexp.MustCompile(`Calling HandleReq <([^>]*)> \(\d+\) for command (\d+) \(([^)]*)\) from (\S*) (<[^>]*>)`)

// The commands a submission, a spool upload, a reschedule, a status poll and
// a sandbox download arrive on.
var clientCommands = map[string]bool{
	"QMGMT_WRITE_CMD":            true,
	"QMGMT_READ_CMD":             true,
	"SPOOL_JOB_FILES_WITH_PERMS": true,
	"TRANSFER_DATA_WITH_PERMS":   true,
	"RESCHEDULE":                 true,
	"QUERY_JOB_ADS_WITH_AUTH":    true,
	"QUERY_JOB_ADS":              true,
	"ACT_ON_JOBS":                true,
}

type logLine struct {
	Command string `json:"command"`
	User    string `json:"user"`
	Peer    string `json:"peer"`
	Line    string `json:"line"`
}

// daemonLines counts the family-session lines scanSchedLog skipped.
var daemonLines int

func scanSchedLog(cfg *config.Config, from int64) ([]logLine, error) {
	f, err := os.Open(schedLogPath(cfg))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return nil, err
	}
	var out []logLine
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		m := handleReq.FindStringSubmatch(sc.Text())
		if m == nil || !clientCommands[m[3]] {
			continue
		}
		// condor@child and condor@family are the schedd's own family
		// sessions (its shadows and starters updating the queue), not
		// clients.
		if strings.HasSuffix(m[4], "@child") || strings.HasSuffix(m[4], "@family") {
			daemonLines++
			continue
		}
		out = append(out, logLine{Command: m[3], User: m[4], Peer: m[5], Line: sc.Text()})
	}
	return out, sc.Err()
}

// cmdLogScan reports which identities the schedd authenticated for client
// commands since a logmark offset, and asserts they are all -want.
func cmdLogScan(args []string) error {
	fs := flag.NewFlagSet("logscan", flag.ExitOnError)
	from := fs.Int64("from", 0, "SchedLog offset from logmark")
	want := fs.String("want", "", "every client command must have authenticated as this identity")
	need := fs.String("need", "QMGMT_WRITE_CMD", "comma-separated commands that must appear at least once")
	testName := fs.String("test", "d", "test label")
	_ = fs.Parse(args)
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	lines, err := scanSchedLog(cfg, *from)
	if err != nil {
		return err
	}
	byCmd := map[string]map[string]int{}
	peers := map[string]bool{}
	ok := len(lines) > 0
	var wrong []logLine
	for _, l := range lines {
		if byCmd[l.Command] == nil {
			byCmd[l.Command] = map[string]int{}
		}
		byCmd[l.Command][l.User]++
		host := l.Peer
		if i := strings.LastIndex(host, ":"); i > 0 {
			host = host[:i] + ">"
		}
		peers[host] = true
		if *want != "" && l.User != *want {
			ok = false
			wrong = append(wrong, l)
		}
	}
	missing := []string{}
	for _, c := range strings.Split(*need, ",") {
		if c != "" && byCmd[c] == nil {
			missing = append(missing, c)
			ok = false
		}
	}
	samples := []string{}
	seen := map[string]bool{}
	for _, l := range lines {
		if !seen[l.Command] {
			seen[l.Command] = true
			samples = append(samples, l.Line)
		}
	}
	peerList := make([]string, 0, len(peers))
	for p := range peers {
		peerList = append(peerList, p)
	}
	sort.Strings(peerList)
	emit(result{Test: *testName, Status: verdict(ok), Summary: fmt.Sprintf("schedd D_COMMAND identities for client commands (want %q)", *want),
		Details: map[string]any{"by_command": byCmd, "peer_hosts": peerList, "lines": len(lines), "skipped_family_session_lines": daemonLines,
			"missing_commands": missing, "not_wanted": wrong, "sample_lines": samples}})
	return nil
}

// cmdFSFirst is the known trap: the client presents alice's token but also
// offers FS, as a client built from the default method list would. The
// schedd negotiates in its own preference order (FS first), so on the same
// host the connection authenticates as this process's OS user and the token
// is never used.
func cmdFSFirst(args []string) error {
	fs := flag.NewFlagSet("fsfirst", flag.ExitOnError)
	userName := fs.String("user", "alice", "whose token to present")
	_ = fs.Parse(args)

	ctx := context.Background()
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	tok, err := readToken(*userName)
	if err != nil {
		return err
	}
	sec, err := htcondor.NewClientSecurityConfig(ctx, tok, "", 0, "CLIENT", nil)
	if err != nil {
		return err
	}
	// FS back in, in the position the shipped default list has it.
	sec.AuthMethods = append([]security.AuthMethod{security.AuthFS}, sec.AuthMethods...)
	ctx = htcondor.WithSecurityConfig(ctx, sec)
	schedd, _, err := locateSchedd(ctx, cfg)
	if err != nil {
		return err
	}
	mark, err := os.Stat(schedLogPath(cfg))
	if err != nil {
		return err
	}
	clusterStr, err := schedd.Submit(ctx, "universe = local\nexecutable = /bin/true\ntransfer_executable = false\nhold = true\nMY.IriFirstTest = \"fsfirst\"\nqueue\n")
	if err != nil {
		emit(result{Test: "d-fsfirst", Status: "INFO", Summary: "submit with FS offered failed", Details: map[string]any{
			"error": err.Error(), "client_auth_methods": methodNames(sec.AuthMethods)}})
		return nil
	}
	cluster, _ := strconv.Atoi(clusterStr)
	st, qerr := queryJob(ctx, schedd, cluster)
	lines, _ := scanSchedLog(cfg, mark.Size())
	identities := map[string]bool{}
	for _, l := range lines {
		if l.Command == "QMGMT_WRITE_CMD" {
			identities[l.User] = true
		}
	}
	_, rmErr := schedd.RemoveJobsByID(ctx, []string{fmt.Sprintf("%d.0", cluster)}, "iri first test cleanup")
	want := *userName + "@" + param(cfg, "UID_DOMAIN")
	idList := make([]string, 0, len(identities))
	for id := range identities {
		idList = append(idList, id)
	}
	sort.Strings(idList)
	trapReproduced := qerr == nil && st.Owner != *userName && !identities[want]
	emit(result{Test: "d-fsfirst", Status: verdict(trapReproduced),
		Summary: fmt.Sprintf("token for %s presented with FS offered first; PASS means FS won and the token was ignored (the documented trap)", want),
		Details: map[string]any{
			"process_uid": os.Getuid(), "client_auth_methods": methodNames(sec.AuthMethods),
			"cluster": cluster, "job_owner": st.Owner, "job_user": st.User,
			"qmgmt_identities": idList, "query_error": errString(qerr), "remove_error": errString(rmErr),
		}})
	return nil
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
