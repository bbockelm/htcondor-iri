package cecompute

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/bbockelm/htcondor-iri/internal/privdrop"
)

// RouteChecker asks the CE's JobRouter what it would do with a job.
type RouteChecker interface {
	// Match reports the route the router would send ad to. Route is ""
	// when no route matches.
	Match(ctx context.Context, ad *classad.ClassAd) (RouteMatch, error)
	// Route returns the routed job the router would make from ad, or nil
	// when no route matches.
	Route(ctx context.Context, ad *classad.ClassAd) (*classad.ClassAd, error)
}

// RouteMatch is the outcome of a route check.
type RouteMatch struct {
	// Route is the matching route's name, "" for none.
	Route string `json:"route"`
	// Candidates is the number of candidate jobs the router reported.
	Candidates int `json:"candidates"`
	// Routes lists the CE's routes in match order, when the tool said.
	Routes []string `json:"routes,omitempty"`
	// Umbrella is the router's umbrella constraint, when the tool said.
	Umbrella string `json:"umbrella,omitempty"`
}

var (
	candidateRE = regexp.MustCompile(`^Found candidate job src=[^,]*,route=(\S+)$`)
	countRE     = regexp.MustCompile(`^(\d+) candidate jobs found$`)
	orderRE     = regexp.MustCompile(`^Routes will be matched in this order: (.*)$`)
	umbrellaRE  = regexp.MustCompile(`^Umbrella constraint: (.*)$`)
)

// ParseMatch reads the output of `condor_ce_job_router_info -match-jobs
// -diagnostic` for a single job. Output without the candidate count is an
// error: the tool did not get as far as matching.
func ParseMatch(out []byte) (RouteMatch, error) {
	var m RouteMatch
	sawCount := false
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if g := candidateRE.FindStringSubmatch(line); g != nil {
			if m.Route == "" {
				m.Route = g[1]
			}
			continue
		}
		if g := countRE.FindStringSubmatch(line); g != nil {
			n, _ := strconv.Atoi(g[1])
			m.Candidates = n
			sawCount = true
			continue
		}
		if g := orderRE.FindStringSubmatch(line); g != nil {
			for _, r := range strings.Split(g[1], ",") {
				if r = strings.TrimSpace(r); r != "" {
					m.Routes = append(m.Routes, r)
				}
			}
			continue
		}
		if g := umbrellaRE.FindStringSubmatch(line); g != nil {
			m.Umbrella = g[1]
		}
	}
	if err := sc.Err(); err != nil {
		return m, err
	}
	if !sawCount {
		return m, errors.New("the router's output has no candidate count")
	}
	if m.Candidates > 0 && m.Route == "" {
		return m, fmt.Errorf("the router found %d candidates but named no route", m.Candidates)
	}
	if m.Candidates == 0 {
		m.Route = ""
	}
	return m, nil
}

// ExecRouteChecker runs condor_ce_job_router_info on this host, for the
// co-located topology.
type ExecRouteChecker struct {
	// Command is the tool; default condor_ce_job_router_info.
	Command string
	// Env is the tool's environment; nil inherits the server's.
	Env []string
	// TempDir holds the would-be job ad while the tool reads it; ""
	// means os.TempDir().
	TempDir string
}

func (e *ExecRouteChecker) command() string {
	if e.Command != "" {
		return e.Command
	}
	return "condor_ce_job_router_info"
}

// Match implements RouteChecker.
func (e *ExecRouteChecker) Match(ctx context.Context, ad *classad.ClassAd) (RouteMatch, error) {
	in, cleanup, err := e.writeAd(ad)
	if err != nil {
		return RouteMatch{}, err
	}
	defer cleanup()
	out, err := e.run(ctx, "-match-jobs", "-diagnostic", "-jobads", in)
	if err != nil {
		return RouteMatch{}, err
	}
	m, err := ParseMatch(out)
	if err != nil {
		return m, fmt.Errorf("%s: %w; output: %s", e.command(), err, tail(out, 600))
	}
	return m, nil
}

// Route implements RouteChecker.
func (e *ExecRouteChecker) Route(ctx context.Context, ad *classad.ClassAd) (*classad.ClassAd, error) {
	in, cleanup, err := e.writeAd(ad)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	outFile := in + ".routed"
	defer func() { _ = os.Remove(outFile) }()
	if _, err := e.run(ctx, "-route-jobs", outFile, "-jobads", in); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(outFile)
	if errors.Is(err, os.ErrNotExist) || (err == nil && len(bytes.TrimSpace(b)) == 0) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	routed, err := classad.ParseOld(string(b))
	if err != nil {
		return nil, fmt.Errorf("reading the routed job ad: %w", err)
	}
	return routed, nil
}

func (e *ExecRouteChecker) writeAd(ad *classad.ClassAd) (string, func(), error) {
	f, err := os.CreateTemp(e.TempDir, "iri-route-*.ad")
	if err != nil {
		return "", nil, fmt.Errorf("route check: %w", err)
	}
	cleanup := func() { _ = os.Remove(f.Name()) }
	// The tool runs as the service account (privdrop.Run). A job ad is no
	// secret: anyone who may read the queue reads it there.
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		cleanup()
		return "", nil, fmt.Errorf("route check: %w", err)
	}
	if _, err := f.WriteString(ad.MarshalOld() + "\n"); err != nil {
		_ = f.Close()
		cleanup()
		return "", nil, fmt.Errorf("route check: %w", err)
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("route check: %w", err)
	}
	return f.Name(), cleanup, nil
}

func (e *ExecRouteChecker) run(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, e.command(), args...)
	cmd.Env = e.Env
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := privdrop.Run(cmd); err != nil {
		return nil, fmt.Errorf("%s %s: %w; output: %s", e.command(), args[0], err, tail(out.Bytes(), 600))
	}
	return out.Bytes(), nil
}

func tail(b []byte, n int) string {
	s := strings.TrimSpace(string(b))
	if len(s) > n {
		s = "..." + s[len(s)-n:]
	}
	return s
}
