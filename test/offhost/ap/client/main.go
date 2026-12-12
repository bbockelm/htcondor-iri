// Command iri-offhost-client is the off-host half of the REMOTE topology
// integration test (test/offhost/ap/run.sh). It runs in the ap-remote
// container under the server's own HTCondor configuration, opens the same
// issuer keystore as `htcondor-iri serve`, and acts toward the AP's schedd
// through condor.Conn with SciTokens minted by the issuer.
//
// Each check prints one `RESULT {json}` line.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	htcconfig "github.com/htcondor/golang-htcondor/config"

	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/issuer"
	"github.com/bbockelm/htcondor-iri/store/keystore"
)

type result struct {
	Test    string         `json:"test"`
	Status  string         `json:"status"`
	Summary string         `json:"summary"`
	Details map[string]any `json:"details,omitempty"`
}

func emit(r result) {
	b, _ := json.Marshal(r)
	fmt.Println("RESULT " + string(b))
}

func verdict(ok bool) string {
	if ok {
		return "PASS"
	}
	return "FAIL"
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: iri-offhost-client submit|refused|token [flags]")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "submit":
		err = cmdSubmit(os.Args[2:])
	case "refused":
		err = cmdRefused(os.Args[2:])
	case "token":
		err = cmdToken(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "iri-offhost-client:", err)
		os.Exit(1)
	}
}

// setup opens the keystore and builds the issuer and the Conn, exactly as
// the server does in the REMOTE topology.
func setup(ctx context.Context) (*condor.Conn, *issuer.Issuer, func(), error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, nil, nil, err
	}
	hc, ok := cfg.Params().(*htcconfig.Config)
	if !ok {
		return nil, nil, nil, errors.New("configuration is not an HTCondor configuration")
	}
	keks, err := keystore.SigningKEKs(hc)
	if err != nil {
		return nil, nil, nil, err
	}
	ks, err := keystore.Open(ctx, filepath.Join(cfg.StateDir, keystore.FileName), keystore.Options{KEKs: keks})
	if err != nil {
		return nil, nil, nil, err
	}
	iss, err := issuer.New(issuer.Options{URL: cfg.Issuer.URL, Audience: cfg.Issuer.Audience,
		ServiceUser: cfg.Issuer.ServiceUser, Keys: ks, Lifetime: cfg.Issuer.TokenLifetime,
		Algorithm: cfg.Issuer.Algorithm, Standby: cfg.Issuer.Standby})
	if err != nil {
		_ = ks.Close()
		return nil, nil, nil, err
	}
	conn, err := condor.New(condor.Options{Config: hc, Credentials: iss, ScheddName: cfg.ScheddName,
		ScheddAddress: cfg.ScheddAddress, HTCondorDBAddress: cfg.HTCondorDBAddress})
	if err != nil {
		_ = ks.Close()
		return nil, nil, nil, err
	}
	return conn, iss, func() { _ = ks.Close() }, nil
}

func methods(ctx context.Context) []string {
	sec, ok := htcondor.GetSecurityConfigFromContext(ctx)
	if !ok {
		return nil
	}
	var out []string
	for _, m := range sec.AuthMethods {
		out = append(out, string(m))
	}
	return out
}

func submitDescription(dir, marker string, hold bool) string {
	h := ""
	if hold {
		h = "hold = true\n"
	}
	return fmt.Sprintf(`universe = vanilla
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
MY.IriOffhostMarker = "%s"
%squeue
`, marker, dir, marker, h)
}

func jobAttr(ctx context.Context, s *htcondor.Schedd, cluster int, attrs ...string) (map[string]any, error) {
	ads, _, err := s.QueryWithOptions(ctx, fmt.Sprintf("ClusterId == %d && ProcId == 0", cluster),
		&htcondor.QueryOptions{Projection: attrs})
	if err != nil {
		return nil, err
	}
	if len(ads) == 0 {
		return nil, nil
	}
	out := map[string]any{}
	for _, a := range attrs {
		if v, ok := ads[0].EvaluateAttrString(a); ok {
			out[a] = v
		} else if n, ok := ads[0].EvaluateAttrInt(a); ok {
			out[a] = n
		}
	}
	return out, nil
}

// cmdSubmit: alice submits a held job through condor.Conn.AsUser; the
// queued ad's Owner is alice; bob (another token, same process) cannot
// remove it; the service token can read it but cannot submit; alice
// releases it and it completes, owned by alice in history.
func cmdSubmit(args []string) error {
	fs := flag.NewFlagSet("submit", flag.ExitOnError)
	user := fs.String("user", "alice", "local user to act as")
	other := fs.String("other", "bob", "a second user who must not touch the job")
	dir := fs.String("dir", "/home/alice/iri-offhost", "initialdir on the AP")
	marker := fs.String("marker", "", "string the job echoes")
	timeout := fs.Duration("timeout", 180*time.Second, "completion deadline")
	_ = fs.Parse(args)
	if *marker == "" {
		*marker = "iri-offhost-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	ctx := context.Background()
	conn, iss, done, err := setup(ctx)
	if err != nil {
		return err
	}
	defer done()

	// Locating the schedd goes to the collector with the service token.
	schedd, err := conn.Schedd(ctx)
	if err != nil {
		emit(result{Test: "locate", Status: "FAIL", Summary: "locating the schedd through the collector with the service token",
			Details: map[string]any{"error": err.Error()}})
		return nil
	}
	emit(result{Test: "locate", Status: "PASS", Summary: "schedd located through the collector with the service SciToken",
		Details: map[string]any{"name": schedd.Name(), "address": schedd.Address()}})

	actx, err := conn.AsUser(ctx, *user)
	if err != nil {
		return err
	}
	t0 := time.Now()
	clusterStr, err := schedd.Submit(actx, submitDescription(*dir, *marker, true))
	if err != nil {
		emit(result{Test: "submit", Status: "FAIL", Summary: "submit as " + *user + " with an issuer SciToken",
			Details: map[string]any{"error": err.Error(), "methods": methods(actx), "issuer": iss.URL()}})
		return nil
	}
	cluster, _ := strconv.Atoi(clusterStr)
	ad, qerr := jobAttr(actx, schedd, cluster, "Owner", "User", "JobStatus", "Iwd")
	emit(result{Test: "submit", Status: verdict(qerr == nil && ad != nil && ad["Owner"] == *user),
		Summary: "submitted from the remote host via condor.Conn.AsUser; queued Owner is the user",
		Details: map[string]any{"cluster": cluster, "marker": *marker, "methods": methods(actx), "ad": ad,
			"query_error": errString(qerr), "submit_ms": time.Since(t0).Milliseconds()}})

	// bob, in the same process: a separate token and so a separate
	// identity; he cannot remove alice's job.
	octx, err := conn.AsUser(ctx, *other)
	if err != nil {
		return err
	}
	res, rerr := schedd.RemoveJobs(octx, fmt.Sprintf("ClusterId == %d", cluster), "iri offhost cross-user test")
	after, _ := jobAttr(actx, schedd, cluster, "JobStatus")
	removed := rerr == nil && res != nil && res.Success > 0
	emit(result{Test: "cross-user", Status: verdict(!removed && after != nil && after["JobStatus"] == int64(5)),
		Summary: *other + " cannot remove " + *user + "'s job",
		Details: map[string]any{"error": errString(rerr), "results": res, "status_after": after}})

	// The service token: READ only.
	sctx, err := conn.AsService(ctx)
	if err != nil {
		return err
	}
	sad, serr := jobAttr(sctx, schedd, cluster, "Owner")
	_, subErr := schedd.Submit(sctx, submitDescription("/tmp", *marker+"-service", true))
	emit(result{Test: "service-scope", Status: verdict(serr == nil && sad != nil && sad["Owner"] == *user && subErr != nil),
		Summary: "the service token reads the queue and cannot submit (scope condor:/READ)",
		Details: map[string]any{"read": sad, "read_error": errString(serr), "submit_error": errString(subErr)}})

	// alice releases her job; it runs and completes.
	rel, err := schedd.ReleaseJobs(actx, fmt.Sprintf("ClusterId == %d", cluster), "iri offhost test")
	if err != nil || rel == nil || rel.Success != 1 {
		emit(result{Test: "complete", Status: "FAIL", Summary: "release as the owner",
			Details: map[string]any{"error": errString(err), "results": rel}})
		return nil
	}
	_ = schedd.RescheduleWithOptions(actx, &htcondor.RescheduleOptions{Force: true})
	deadline := time.Now().Add(*timeout)
	var hist map[string]any
	for time.Now().Before(deadline) {
		ads, herr := schedd.QueryHistory(actx, fmt.Sprintf("ClusterId == %d", cluster),
			[]string{"Owner", "JobStatus", "ExitCode", "Iwd"})
		if herr == nil && len(ads) > 0 {
			hist = map[string]any{}
			hist["Owner"], _ = ads[0].EvaluateAttrString("Owner")
			hist["JobStatus"], _ = ads[0].EvaluateAttrInt("JobStatus")
			hist["ExitCode"], _ = ads[0].EvaluateAttrInt("ExitCode")
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	emit(result{Test: "complete", Status: verdict(hist != nil && hist["Owner"] == *user && hist["JobStatus"] == int64(4) && hist["ExitCode"] == int64(0)),
		Summary: "the job ran and completed; history Owner is the user",
		Details: map[string]any{"cluster": cluster, "history": hist, "submit_to_history_ms": time.Since(t0).Milliseconds()}})
	return nil
}

// cmdRefused: with the schedd's mapfile line removed, alice's submit is
// refused and nothing is queued.
func cmdRefused(args []string) error {
	fs := flag.NewFlagSet("refused", flag.ExitOnError)
	user := fs.String("user", "alice", "local user to act as")
	marker := fs.String("marker", "", "marker the refused job would carry")
	_ = fs.Parse(args)
	ctx := context.Background()
	conn, _, done, err := setup(ctx)
	if err != nil {
		return err
	}
	defer done()
	// Without the mapfile line even the service token is not mapped, so
	// the schedd is addressed directly rather than located.
	addr := os.Getenv("SCHEDD_ADDRESS")
	schedd := htcondor.NewSchedd("ap.iri-ap.test", addr)
	actx, err := conn.AsUser(ctx, *user)
	if err != nil {
		return err
	}
	_, serr := schedd.Submit(actx, submitDescription("/home/alice/iri-offhost", *marker, true))
	emit(result{Test: "refused", Status: verdict(serr != nil),
		Summary: "with the mapfile line removed, the submit is refused",
		Details: map[string]any{"error": errString(serr), "methods": methods(actx)}})
	return nil
}

// cmdToken submits a held job as the user with the issuer's current token
// and reports the algorithm that signed it; -test names the result and
// -alg is the algorithm the token must carry.
func cmdToken(args []string) error {
	fs := flag.NewFlagSet("token", flag.ExitOnError)
	name := fs.String("test", "token", "result name")
	want := fs.String("alg", "", "algorithm the token must be signed with")
	marker := fs.String("marker", "", "marker the held job carries")
	_ = fs.Parse(args)
	ctx := context.Background()
	conn, iss, done, err := setup(ctx)
	if err != nil {
		return err
	}
	defer done()
	tok, err := iss.UserToken(ctx, "alice")
	if err != nil {
		return err
	}
	var header struct{ Alg, Kid string }
	if raw, derr := base64.RawURLEncoding.DecodeString(strings.SplitN(tok, ".", 2)[0]); derr == nil {
		_ = json.Unmarshal(raw, &header)
	}
	schedd, err := conn.Schedd(ctx)
	if err != nil {
		return err
	}
	actx, err := conn.AsUser(ctx, "alice")
	if err != nil {
		return err
	}
	cluster, serr := schedd.Submit(actx, submitDescription("/home/alice/iri-offhost", *marker, true))
	if serr == nil {
		if c, cerr := strconv.Atoi(cluster); cerr == nil {
			_, _ = schedd.RemoveJobs(actx, fmt.Sprintf("ClusterId == %d", c), "iri offhost token test")
		}
	}
	emit(result{Test: *name, Status: verdict(serr == nil && header.Alg == *want),
		Summary: fmt.Sprintf("the schedd accepts alice's %s-signed token", *want),
		Details: map[string]any{"alg": header.Alg, "kid": header.Kid, "error": errString(serr)}})
	return nil
}
