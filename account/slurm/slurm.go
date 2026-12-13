// Package slurm is the iri.Account source for IRI_ACCOUNT_SOURCE = slurm:
// projects, allocations and usage come from the Slurm accounting database
// of a co-located cluster, read with sacctmgr and sshare.
//
// What it reports:
//
//   - One capability, compute time on the deployment's compute resources,
//     in node-hours.
//   - Projects: the Slurm accounts the caller has an association with.
//   - Project allocations: an account whose association has a node limit
//     in GrpTRESMins (sacctmgr ... set GrpTRESMins=node=N) has one
//     allocation of N/60 node-hours. Its usage is the account's node
//     TRES-minutes in sshare's GrpTRESRaw, the number Slurm checks that
//     limit against (decayed when PriorityDecayHalfLife is set), over 60.
//     An account without a node limit has no allocations.
//   - User allocations: only the caller's own, with the caller's GrpTRESRaw
//     node minutes as usage, and the caller's own node limit when the user
//     association has one, else the account's.
package slurm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/internal/privdrop"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
)

// UnitNodeHours is the compute allocation unit.
const UnitNodeHours = "urn:doe-iri:allocation:compute:node-hours"

// CommandTimeout bounds one sacctmgr or sshare run.
const CommandTimeout = 20 * time.Second

// Runner runs a command and returns its standard output.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// Exec is the Runner that executes the command on this host, as the
// server's service account when it has switched to one.
func Exec(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, CommandTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := privdrop.Run(cmd); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return nil, fmt.Errorf("%s: %w: %s", name, err, msg)
	}
	return stdout.Bytes(), nil
}

// Options configures New.
type Options struct {
	// IDNamespace scopes the derived capability and allocation ids (the
	// facility id).
	IDNamespace string
	// ComputeDescription describes what the compute capability is time on.
	ComputeDescription string
	// Sacctmgr and Sshare are the commands; defaults "sacctmgr", "sshare".
	Sacctmgr, Sshare string
	// Run runs them; nil is Exec.
	Run Runner
	// CacheTTL is how long a command's answer is reused. Default 60 s.
	CacheTTL time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Source implements iri.Account. It is safe for concurrent use.
type Source struct {
	o       Options
	started time.Time
	capID   string

	mu    sync.Mutex
	cache map[string]cached
}

type cached struct {
	at  time.Time
	out []byte
}

var _ iri.Account = (*Source)(nil)

// New returns a Source.
func New(o Options) *Source {
	if o.Sacctmgr == "" {
		o.Sacctmgr = "sacctmgr"
	}
	if o.Sshare == "" {
		o.Sshare = "sshare"
	}
	if o.Run == nil {
		o.Run = Exec
	}
	if o.CacheTTL <= 0 {
		o.CacheTTL = time.Minute
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	s := &Source{o: o, started: o.Now().UTC().Truncate(time.Second), cache: map[string]cached{}}
	s.capID = s.derive("capability", "compute")
	return s
}

func (s *Source) derive(parts ...string) string {
	name := "htcondor-iri/" + s.o.IDNamespace
	for _, p := range parts {
		name += "/" + p
	}
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte(name)).String()
}

// nameRE is what a user or account name passed to sacctmgr and sshare may
// look like: their "where" clauses split on spaces, commas and '='.
var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@-]{0,127}$`)

// run runs a command through the cache.
func (s *Source) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	key := name + "\x00" + strings.Join(args, "\x00")
	now := s.o.Now()
	s.mu.Lock()
	if c, ok := s.cache[key]; ok && now.Sub(c.at) < s.o.CacheTTL {
		s.mu.Unlock()
		return c.out, nil
	}
	s.mu.Unlock()
	out, err := s.o.Run(ctx, name, args...)
	if err != nil {
		e := iri.NewError(http.StatusServiceUnavailable, "Accounting data is temporarily unavailable.")
		e.Err = err
		return nil, e
	}
	s.mu.Lock()
	s.cache[key] = cached{at: now, out: out}
	s.mu.Unlock()
	return out, nil
}

// rows splits sacctmgr/sshare -n -P output into fields.
func rows(out []byte) [][]string {
	var rs [][]string
	for line := range strings.SplitSeq(strings.TrimRight(string(out), "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		f := strings.Split(line, "|")
		for i := range f {
			f[i] = strings.TrimSpace(f[i])
		}
		rs = append(rs, f)
	}
	return rs
}

// tres returns the value of name in a TRES list ("cpu=4,node=2").
func tres(list, name string) (float64, bool) {
	for kv := range strings.SplitSeq(list, ",") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k != name {
			continue
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f < 0 || math.IsInf(f, 0) || math.IsNaN(f) {
			return 0, false
		}
		return f, true
	}
	return 0, false
}

// accounts returns the Slurm accounts user has an association with.
func (s *Source) accounts(ctx context.Context, user string) ([]string, error) {
	if !nameRE.MatchString(user) {
		return nil, nil
	}
	out, err := s.run(ctx, s.o.Sacctmgr, "-n", "-P", "show", "assoc", "where", "users="+user, "format=Account,User")
	if err != nil {
		return nil, err
	}
	var accts []string
	for _, r := range rows(out) {
		if len(r) >= 2 && r[1] == user && r[0] != "" && !slices.Contains(accts, r[0]) {
			accts = append(accts, r[0])
		}
	}
	slices.Sort(accts)
	return accts, nil
}

// member checks that account is one of p's.
func (s *Source) member(ctx context.Context, p principal.Principal, account string) error {
	accts, err := s.accounts(ctx, p.LocalUser)
	if err != nil {
		return err
	}
	if !slices.Contains(accts, account) {
		return iri.NotFound("No project %q.", account)
	}
	return nil
}

// limits returns the node GrpTRESMins of account's association and of
// user's association in it (0 when none).
func (s *Source) limits(ctx context.Context, account, user string) (acct, usr float64, err error) {
	out, err := s.run(ctx, s.o.Sacctmgr, "-n", "-P", "show", "assoc", "where", "accounts="+account, "format=Account,User,GrpTRESMins")
	if err != nil {
		return 0, 0, err
	}
	for _, r := range rows(out) {
		if len(r) < 3 || r[0] != account {
			continue
		}
		n, ok := tres(r[2], "node")
		if !ok {
			continue
		}
		switch r[1] {
		case "":
			acct = n
		case user:
			usr = n
		}
	}
	return acct, usr, nil
}

// usage returns the node TRES-minutes sshare charges to account, and to
// user within it.
func (s *Source) usage(ctx context.Context, account, user string) (acct, usr float64, err error) {
	out, err := s.run(ctx, s.o.Sshare, "-n", "-P", "-a", "-A", account, "-o", "Account,User,GrpTRESRaw")
	if err != nil {
		return 0, 0, err
	}
	for _, r := range rows(out) {
		if len(r) < 3 || r[0] != account {
			continue
		}
		n, _ := tres(r[2], "node")
		switch r[1] {
		case "":
			acct = n
		case user:
			usr = n
		}
	}
	return acct, usr, nil
}

func hours(minutes float64) float64 { return math.Round(minutes/60*1000) / 1000 }

const basis = "node TRES-minutes Slurm charges against the association's GrpTRESMins (sshare GrpTRESRaw), in hours"

func entry(limitMin, usedMin float64) api.AllocationEntry {
	attrs := map[string]any{
		"basis":                basis,
		"grp_tres_mins_node":   limitMin,
		"used_tres_mins_node":  math.Round(usedMin*1000) / 1000,
		"allocation_tres_name": "node",
	}
	return api.AllocationEntry{Allocation: hours(limitMin), Usage: hours(usedMin), Unit: UnitNodeHours, Attributes: &attrs}
}

// Capabilities implements iri.Account.
func (s *Source) Capabilities(context.Context) ([]api.Capability, error) {
	name := "compute"
	desc := "Compute time"
	if s.o.ComputeDescription != "" {
		desc += " on " + s.o.ComputeDescription
	}
	desc += ", in node-hours."
	lm := s.started
	return []api.Capability{{Id: s.capID, Name: &name, Description: &desc, LastModified: &lm, Units: []string{UnitNodeHours}}}, nil
}

// Projects implements iri.Account.
func (s *Source) Projects(ctx context.Context, p principal.Principal) ([]api.Project, error) {
	accts, err := s.accounts(ctx, p.LocalUser)
	if err != nil {
		return nil, err
	}
	out := make([]api.Project, 0, len(accts))
	for _, a := range accts {
		out = append(out, api.Project{
			Id:           a,
			Name:         a,
			Description:  fmt.Sprintf("The Slurm account %s.", a),
			LastModified: s.started,
			UserIds:      []string{p.LocalUser},
		})
	}
	return out, nil
}

func (s *Source) allocationID(account string) string {
	return s.derive("allocation", account, "compute")
}

// ProjectAllocations implements iri.Account.
func (s *Source) ProjectAllocations(ctx context.Context, p principal.Principal, projectID string) ([]iri.ProjectAllocation, error) {
	if err := s.member(ctx, p, projectID); err != nil {
		return nil, err
	}
	limit, _, err := s.limits(ctx, projectID, p.LocalUser)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		return []iri.ProjectAllocation{}, nil
	}
	used, _, err := s.usage(ctx, projectID, p.LocalUser)
	if err != nil {
		return nil, err
	}
	return []iri.ProjectAllocation{{
		Allocation:   api.ProjectAllocation{Id: s.allocationID(projectID), Entries: []api.AllocationEntry{entry(limit, used)}},
		CapabilityID: s.capID,
	}}, nil
}

// UserAllocations implements iri.Account.
func (s *Source) UserAllocations(ctx context.Context, p principal.Principal, projectID, projectAllocationID string) ([]api.UserAllocation, error) {
	if err := s.member(ctx, p, projectID); err != nil {
		return nil, err
	}
	acctLimit, userLimit, err := s.limits(ctx, projectID, p.LocalUser)
	if err != nil {
		return nil, err
	}
	if acctLimit <= 0 || projectAllocationID != s.allocationID(projectID) {
		return nil, iri.NotFound("No project allocation %q.", projectAllocationID)
	}
	_, used, err := s.usage(ctx, projectID, p.LocalUser)
	if err != nil {
		return nil, err
	}
	limit := acctLimit
	if userLimit > 0 {
		limit = userLimit
	}
	return []api.UserAllocation{{
		Id:      s.derive("user-allocation", projectID, "compute", p.LocalUser),
		UserId:  p.LocalUser,
		Entries: []api.AllocationEntry{entry(limit, used)},
	}}, nil
}

// errNoSlurm is returned by Check when the commands are missing.
var errNoSlurm = errors.New("sacctmgr or sshare is not on this host")

// Check looks for sacctmgr and sshare, so a server with
// IRI_ACCOUNT_SOURCE = slurm on a host without them fails at start.
func (s *Source) Check() error {
	for _, c := range []string{s.o.Sacctmgr, s.o.Sshare} {
		if _, err := exec.LookPath(c); err != nil {
			return fmt.Errorf("%w: %v", errNoSlurm, err)
		}
	}
	return nil
}
