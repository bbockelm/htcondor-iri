package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/user"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/security"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
)

// Token files written by `mint` and read by the other subcommands, so the
// tests themselves can run as the unprivileged htcondor-iri account, as the
// co-located server will (it reads the signing key as root, nothing else).
const tokenDir = "/var/lib/htcondor-iri/tokens"

func tokenPath(identity string) string { return path.Join(tokenDir, identity+".jwt") }

func readToken(identity string) (string, error) {
	b, err := os.ReadFile(tokenPath(identity))
	if err != nil {
		return "", fmt.Errorf("reading %s's token (run `mint` first): %w", identity, err)
	}
	return strings.TrimSpace(string(b)), nil
}

func loadConfig() (*config.Config, error) {
	cfg, err := config.New()
	if err != nil {
		return nil, fmt.Errorf("loading HTCondor configuration: %w", err)
	}
	return cfg, nil
}

func param(cfg *config.Config, name string) string {
	v, _ := cfg.Get(name)
	return v
}

// cmdMint mints short-lived IDTOKENs signed with the pool key, as the
// co-located server does per request, and writes them for the tests.
func cmdMint(args []string) error {
	fs := flag.NewFlagSet("mint", flag.ExitOnError)
	users := fs.String("users", "alice,bob,htcondor-iri", "local users to mint for")
	lifetime := fs.Duration("lifetime", 2*time.Hour, "token lifetime")
	owner := fs.String("owner", "htcondor-iri", "local account that owns the token files")
	_ = fs.Parse(args)

	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	keyDir := param(cfg, "SEC_PASSWORD_DIRECTORY")
	uidDomain := param(cfg, "UID_DOMAIN")
	trustDomain := param(cfg, "TRUST_DOMAIN")
	if keyDir == "" || uidDomain == "" || trustDomain == "" {
		return fmt.Errorf("SEC_PASSWORD_DIRECTORY=%q UID_DOMAIN=%q TRUST_DOMAIN=%q: all three are needed", keyDir, uidDomain, trustDomain)
	}
	u, err := user.Lookup(*owner)
	if err != nil {
		return err
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	if err := os.MkdirAll(tokenDir, 0o700); err != nil {
		return err
	}
	if err := os.Chown(tokenDir, uid, gid); err != nil {
		return err
	}
	now := time.Now()
	minted := []string{}
	for _, name := range strings.Split(*users, ",") {
		sub := name + "@" + uidDomain
		tok, err := security.GenerateJWT(keyDir, "POOL", sub, trustDomain, now.Unix(), now.Add(*lifetime).Unix(), nil)
		if err != nil {
			return fmt.Errorf("minting for %s: %w", sub, err)
		}
		p := tokenPath(name)
		if err := os.WriteFile(p, []byte(tok+"\n"), 0o600); err != nil {
			return err
		}
		if err := os.Chown(p, uid, gid); err != nil {
			return err
		}
		minted = append(minted, sub)
	}
	emit(result{Test: "mint", Status: "INFO", Summary: "minted IDTOKENs", Details: map[string]any{
		"subjects": minted, "issuer": trustDomain, "key": keyDir + "/POOL", "dir": tokenDir}})
	return nil
}

// tokenContext is ctx carrying a client security configuration that
// presents token and nothing that identifies this process: FS is removed
// from the offered methods, as htcondor-api's
// ConfigureSecurityForTokenWithCacheAndFallback(token, nil, false) does.
// golang-htcondor's NewClientSecurityConfig with a token already keeps only
// TOKEN, SCITOKENS and SSL; the strip below is belt and braces and is
// asserted on.
func tokenContext(ctx context.Context, token string) (context.Context, *security.SecurityConfig, error) {
	sec, err := htcondor.NewClientSecurityConfig(ctx, token, "", 0, "CLIENT", nil)
	if err != nil {
		return nil, nil, err
	}
	kept := sec.AuthMethods[:0]
	for _, m := range sec.AuthMethods {
		if m != security.AuthFS {
			kept = append(kept, m)
		}
	}
	sec.AuthMethods = kept
	if sec.Authentication == "" {
		sec.Authentication = security.SecurityRequired
	}
	return htcondor.WithSecurityConfig(ctx, sec), sec, nil
}

func methodNames(ms []security.AuthMethod) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = string(m)
	}
	return out
}

// locateSchedd finds the AP's schedd through the collector named by the
// local configuration (COLLECTOR_HOST).
func locateSchedd(ctx context.Context, cfg *config.Config) (*htcondor.Schedd, *htcondor.Collector, error) {
	coll := collectorFor(cfg)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	loc, err := coll.LocateDaemon(ctx, htcondor.DaemonSchedd, "")
	if err != nil {
		return nil, nil, fmt.Errorf("locating the schedd: %w", err)
	}
	return htcondor.NewSchedd(loc.Name, loc.Address), coll, nil
}

func collectorFor(cfg *config.Config) *htcondor.Collector {
	host := param(cfg, "COLLECTOR_HOST")
	if host == "" {
		host = param(cfg, "CONDOR_HOST")
	}
	if !strings.Contains(host, ":") {
		host += ":9618"
	}
	return htcondor.NewCollector(host)
}

func nonce() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// jobState is the part of a job ad the tests poll.
type jobState struct {
	Status     int64
	Owner      string
	User       string
	HoldReason string
	HoldCode   int64
	ExitCode   int64
	InQueue    bool
}

var errGone = errors.New("job is no longer in the queue")

func queryJob(ctx context.Context, schedd *htcondor.Schedd, cluster int) (jobState, error) {
	ads, _, err := schedd.QueryWithOptions(ctx, fmt.Sprintf("ClusterId == %d && ProcId == 0", cluster),
		&htcondor.QueryOptions{Projection: []string{"ClusterId", "ProcId", "JobStatus", "Owner", "User", "HoldReason", "HoldReasonCode", "ExitCode"}})
	if err != nil {
		return jobState{}, err
	}
	if len(ads) == 0 {
		return jobState{}, errGone
	}
	return stateOf(ads[0]), nil
}

func stateOf(ad *classad.ClassAd) jobState {
	var s jobState
	s.InQueue = true
	s.Status, _ = ad.EvaluateAttrInt("JobStatus")
	s.Owner, _ = ad.EvaluateAttrString("Owner")
	s.User, _ = ad.EvaluateAttrString("User")
	s.HoldReason, _ = ad.EvaluateAttrString("HoldReason")
	s.HoldCode, _ = ad.EvaluateAttrInt("HoldReasonCode")
	s.ExitCode, _ = ad.EvaluateAttrInt("ExitCode")
	return s
}

// waitCompleted polls the schedd until the job completes (4), fails on a
// hold (5) or removal (3), and gives up at the deadline. every is the poll
// interval: a tight interval measures latency, not a guess at timing.
func waitCompleted(ctx context.Context, schedd *htcondor.Schedd, cluster int, every, timeout time.Duration) (jobState, error) {
	deadline := time.Now().Add(timeout)
	var last jobState
	for {
		s, err := queryJob(ctx, schedd, cluster)
		if err != nil {
			return last, err
		}
		last = s
		switch s.Status {
		case 4:
			return s, nil
		case 3:
			return s, fmt.Errorf("job %d.0 was removed", cluster)
		case 5:
			// Code 16 is the spooling hold, which the schedd releases
			// by itself once the spool upload has been processed.
			if s.HoldCode != 16 {
				return s, fmt.Errorf("job %d.0 is held: %s", cluster, s.HoldReason)
			}
		}
		if time.Now().After(deadline) {
			return s, fmt.Errorf("job %d.0 not complete after %s (JobStatus %d)", cluster, timeout, s.Status)
		}
		select {
		case <-ctx.Done():
			return s, ctx.Err()
		case <-time.After(every):
		}
	}
}

// waitGone polls until the job has left the queue.
func waitGone(ctx context.Context, schedd *htcondor.Schedd, cluster int, every, timeout time.Duration) (time.Duration, error) {
	start := time.Now()
	for {
		_, err := queryJob(ctx, schedd, cluster)
		if errors.Is(err, errGone) {
			return time.Since(start), nil
		}
		if err != nil {
			return time.Since(start), err
		}
		if time.Since(start) > timeout {
			return time.Since(start), fmt.Errorf("job %d.0 still in the queue after %s", cluster, timeout)
		}
		select {
		case <-ctx.Done():
			return time.Since(start), ctx.Err()
		case <-time.After(every):
		}
	}
}

// fetchSandboxFile downloads one job's spool over cedar
// (TRANSFER_DATA_WITH_PERMS) and returns the named file from it.
func fetchSandboxFile(ctx context.Context, schedd *htcondor.Schedd, cluster int, name string) ([]byte, []string, error) {
	var buf bytes.Buffer
	jobs := -1
	errc := schedd.ReceiveJobSandboxWithOptions(ctx, fmt.Sprintf("ClusterId == %d && ProcId == 0", cluster), &buf,
		htcondor.SandboxOptions{OnJobCount: func(n int) error { jobs = n; return nil }})
	if err := <-errc; err != nil {
		return nil, nil, fmt.Errorf("receiving the sandbox of %d.0: %w", cluster, err)
	}
	if jobs != 1 {
		return nil, nil, fmt.Errorf("sandbox constraint matched %d jobs, want 1", jobs)
	}
	tr := tar.NewReader(&buf)
	var names []string
	var found []byte
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, names, fmt.Errorf("reading sandbox tar: %w", err)
		}
		names = append(names, h.Name)
		if path.Base(h.Name) == name && h.Typeflag == tar.TypeReg {
			found, err = io.ReadAll(tr)
			if err != nil {
				return nil, names, err
			}
		}
	}
	if found == nil {
		return nil, names, fmt.Errorf("%s not in the sandbox of %d.0 (got %v)", name, cluster, names)
	}
	return found, names, nil
}

func lookupUID(name string) (int, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(u.Uid)
}
