package slurm

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
)

// Outputs captured from sacctmgr and sshare (Slurm 22.05) in the ce-slurm
// test environment, with usage filled in.
var outputs = map[string]string{
	"sacctmgr -n -P show assoc where users=alice format=Account,User":                     "alice-proj|alice\niri-shared|alice\n",
	"sacctmgr -n -P show assoc where users=bob format=Account,User":                       "bob-proj|bob\n",
	"sacctmgr -n -P show assoc where users=carol format=Account,User":                     "",
	"sacctmgr -n -P show assoc where accounts=iri-shared format=Account,User,GrpTRESMins": "iri-shared||node=6000\niri-shared|alice|\niri-shared|dave|node=60\n",
	"sacctmgr -n -P show assoc where accounts=alice-proj format=Account,User,GrpTRESMins": "alice-proj||cpu=1000\nalice-proj|alice|\n",
	"sshare -n -P -a -A iri-shared -o Account,User,GrpTRESRaw": "iri-shared||cpu=0,mem=0,energy=0,node=1530,billing=0\n" +
		" iri-shared|alice|cpu=0,mem=0,energy=0,node=90,billing=0\n" +
		" iri-shared|dave|cpu=0,mem=0,energy=0,node=1440,billing=0\n",
}

type fakeRun struct {
	mu    sync.Mutex
	calls []string
	fail  error
}

func (f *fakeRun) run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cmd := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, cmd)
	if f.fail != nil {
		return nil, f.fail
	}
	out, ok := outputs[cmd]
	if !ok {
		return nil, errors.New("unexpected command: " + cmd)
	}
	return []byte(out), nil
}

var (
	alice = principal.Principal{LocalUser: "alice"}
	bob   = principal.Principal{LocalUser: "bob"}
)

func newSource(f *fakeRun, now *time.Time) *Source {
	return New(Options{IDNamespace: "fac", ComputeDescription: "the test cluster", Run: f.run, Now: func() time.Time { return *now }})
}

func status(t *testing.T, err error) int {
	t.Helper()
	var ie *iri.Error
	if !errors.As(err, &ie) {
		t.Fatalf("err = %v, want an *iri.Error", err)
	}
	return ie.Status
}

func TestProjects(t *testing.T) {
	now := time.Unix(1797000000, 0)
	s := newSource(&fakeRun{}, &now)
	ps, err := s.Projects(context.Background(), alice)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 2 || ps[0].Id != "alice-proj" || ps[1].Id != "iri-shared" || ps[0].UserIds[0] != "alice" {
		t.Errorf("alice's projects = %+v", ps)
	}
	ps, err = s.Projects(context.Background(), principal.Principal{LocalUser: "carol"})
	if err != nil || len(ps) != 0 {
		t.Errorf("carol's projects = %+v, %v", ps, err)
	}
	// A name sacctmgr would read as more than a name is never passed.
	f := &fakeRun{}
	s = newSource(f, &now)
	ps, err = s.Projects(context.Background(), principal.Principal{LocalUser: "x format=Account users=bob"})
	if err != nil || len(ps) != 0 || len(f.calls) != 0 {
		t.Errorf("odd name: %+v %v, calls %v", ps, err, f.calls)
	}
	caps, _ := s.Capabilities(context.Background())
	if len(caps) != 1 || caps[0].Units[0] != UnitNodeHours || !strings.Contains(*caps[0].Description, "the test cluster") {
		t.Errorf("capabilities = %+v", caps)
	}
}

func TestAllocations(t *testing.T) {
	now := time.Unix(1797000000, 0)
	s := newSource(&fakeRun{}, &now)
	ctx := context.Background()

	pas, err := s.ProjectAllocations(ctx, alice, "iri-shared")
	if err != nil {
		t.Fatal(err)
	}
	if len(pas) != 1 {
		t.Fatalf("allocations = %+v", pas)
	}
	e := pas[0].Allocation.Entries[0]
	// 6000 node-minutes = 100 node-hours; 1530 used = 25.5.
	if e.Allocation != 100 || e.Usage != 25.5 || e.Unit != UnitNodeHours || pas[0].CapabilityID == "" {
		t.Errorf("project entry = %+v", e)
	}

	uas, err := s.UserAllocations(ctx, alice, "iri-shared", pas[0].Allocation.Id)
	if err != nil {
		t.Fatal(err)
	}
	if len(uas) != 1 || uas[0].UserId != "alice" || uas[0].Entries[0].Usage != 1.5 || uas[0].Entries[0].Allocation != 100 {
		t.Errorf("alice's user allocation = %+v", uas)
	}

	// No node limit: no allocation.
	if pas, err := s.ProjectAllocations(ctx, alice, "alice-proj"); err != nil || len(pas) != 0 {
		t.Errorf("alice-proj = %+v %v", pas, err)
	}
	// Not bob's account.
	if _, err := s.ProjectAllocations(ctx, bob, "iri-shared"); status(t, err) != 404 {
		t.Error("bob read iri-shared")
	}
	if _, err := s.UserAllocations(ctx, bob, "iri-shared", pas[0].Allocation.Id); status(t, err) != 404 {
		t.Error("bob read a user allocation in iri-shared")
	}
	if _, err := s.UserAllocations(ctx, alice, "iri-shared", "nope"); status(t, err) != 404 {
		t.Error("an unknown allocation id answered")
	}
}

func TestUserLimitWins(t *testing.T) {
	now := time.Unix(1797000000, 0)
	const daveAssoc = "sacctmgr -n -P show assoc where users=dave format=Account,User"
	outputs[daveAssoc] = "iri-shared|dave\n"
	t.Cleanup(func() { delete(outputs, daveAssoc) })
	s := newSource(&fakeRun{}, &now)
	dave := principal.Principal{LocalUser: "dave"}
	pas, err := s.ProjectAllocations(context.Background(), dave, "iri-shared")
	if err != nil || len(pas) != 1 {
		t.Fatalf("%+v %v", pas, err)
	}
	uas, err := s.UserAllocations(context.Background(), dave, "iri-shared", pas[0].Allocation.Id)
	if err != nil || uas[0].Entries[0].Allocation != 1 || uas[0].Entries[0].Usage != 24 {
		t.Errorf("dave = %+v %v", uas, err)
	}
}

func TestCacheAndFailure(t *testing.T) {
	now := time.Unix(1797000000, 0)
	f := &fakeRun{}
	s := newSource(f, &now)
	ctx := context.Background()
	for range 3 {
		if _, err := s.Projects(ctx, alice); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.calls) != 1 {
		t.Errorf("calls = %d within the cache lifetime, want 1", len(f.calls))
	}
	now = now.Add(2 * time.Minute)
	f.fail = errors.New("slurmdbd down")
	if _, err := s.Projects(ctx, alice); status(t, err) != 503 {
		t.Error("a failed sacctmgr is not 503")
	}
	if len(f.calls) != 2 {
		t.Errorf("calls = %d after expiry, want 2", len(f.calls))
	}
}

func TestTRES(t *testing.T) {
	for _, tc := range []struct {
		list string
		want float64
		ok   bool
	}{
		{"node=6000", 6000, true},
		{"cpu=1,node=2.5,billing=3", 2.5, true},
		{"cpu=1", 0, false},
		{"node=-1", 0, false},
		{"node=x", 0, false},
		{"gres/node=5", 0, false},
		{"", 0, false},
	} {
		if got, ok := tres(tc.list, "node"); got != tc.want || ok != tc.ok {
			t.Errorf("tres(%q) = %v, %v; want %v, %v", tc.list, got, ok, tc.want, tc.ok)
		}
	}
}
