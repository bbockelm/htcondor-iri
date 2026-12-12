package identity

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htcondor-iri/store"
)

const iss = "https://cilogon.example.org"

var ctx = context.Background()

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type journal struct {
	mu  sync.Mutex
	evs []audit.AppEvent
}

func (j *journal) record(_ context.Context, e audit.AppEvent) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.evs = append(j.evs, e)
}

func (j *journal) last(t *testing.T) audit.AppEvent {
	t.Helper()
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.evs) == 0 {
		t.Fatal("no audit event")
	}
	return j.evs[len(j.evs)-1]
}

type fixture struct {
	db        *store.Memory
	clk       *clock
	j         *journal
	linker    *Linker
	suspended map[string]bool
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{db: store.NewMemory(), clk: &clock{t: time.Unix(1800000000, 0)}, j: &journal{}, suspended: map[string]bool{}}
	f.linker = f.linkerOver(NewStore(f.db, -1, f.clk.now))
	return f
}

// linkerOver is a second process's linker over the same table.
func (f *fixture) linkerOver(st *Store) *Linker {
	return NewLinker(LinkerOptions{
		Store:    st,
		Reserved: func() Reserved { return Reserved{"root": true, "condor": true, "svc": true, "super": true} },
		Enabled: func(p string) (string, bool) {
			switch p {
			case "cilogon":
				return iss, true
			case "amsc":
				return "https://keycard.example.com", true
			}
			return "", false
		},
		Standing: func(_ context.Context, u string) error {
			if f.suspended[u] {
				return ErrSuspendedAccount
			}
			if u == "dark" {
				return errors.New("directory down")
			}
			return nil
		},
		Record: f.j.record,
		Now:    f.clk.now,
	})
}

var web = Actor{User: "alice", Surface: SurfaceWeb}

func proof(sub string) Proof {
	return Proof{Provider: "cilogon", Issuer: iss, Subject: sub, Via: ViaBrowser}
}

func TestReserved(t *testing.T) {
	lookup := func(k string) (string, bool) {
		switch k {
		case "QUEUE_SUPER_USERS":
			return "root, condor, ops@example.org bigboss", true
		case "IRI_ADMINS":
			return "alice", true
		}
		return "", false
	}
	r := ReservedFrom(lookup, "htcondor-iri")
	checks := 0
	for name, want := range map[string]error{
		"alice": nil, "a.b-c_d": nil, "_x": nil,
		"root": ErrPrivileged, "condor": ErrPrivileged, "htcondor-iri": ErrPrivileged, "ops": ErrPrivileged, "bigboss": ErrPrivileged,
		"": ErrBadName, "1abc": ErrBadName, "alice@example.org": ErrBadName, "a b": ErrBadName, "../x": ErrBadName,
		"a2345678901234567890123456789012345678901234567890123456789012345": ErrBadName,
	} {
		err := r.CheckAccount(name)
		if (want == nil) != (err == nil) || (want != nil && !errors.Is(err, want)) {
			t.Errorf("CheckAccount(%q) = %v, want %v", name, err, want)
		}
		checks++
	}
	if DefaultServiceUser(func(k string) (string, bool) { return "REMOTE", k == "IRI_TOPOLOGY" }) != "htcondor-iri" || DefaultServiceUser(nil) != "condor" {
		t.Error("DefaultServiceUser")
	}
	if checks != 14 {
		t.Fatalf("%d checks", checks)
	}
}

// TestFirstLinkWins: an identity no account holds is linked; linking it
// again to the same account refreshes it; linking it to another account
// is refused without naming the owner, in this process and in another
// one over the same table, until the owner unlinks it.
func TestFirstLinkWins(t *testing.T) {
	f := newFixture(t)
	l, err := f.linker.Link(ctx, "alice", proof("sub-1"), web)
	if err != nil {
		t.Fatal(err)
	}
	if l.ID == "" || l.User != "alice" || l.Via != ViaBrowser || l.LinkedBy != "alice" {
		t.Fatalf("link %+v", l)
	}
	if ev := f.j.last(t); ev.Type != AuditLinked || ev.Target != "alice" || ev.Details["Via"] != ViaBrowser || ev.Details["Surface"] != SurfaceWeb {
		t.Errorf("recorded %+v", ev)
	}

	// The same account again: refreshed, same id and LinkedAt.
	f.clk.add(time.Hour)
	p := proof("sub-1")
	p.VerifiedAt = f.clk.now()
	again, err := f.linker.Link(ctx, "alice", p, web)
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != l.ID || !again.LinkedAt.Equal(l.LinkedAt) || !again.VerifiedAt.Equal(f.clk.now().Truncate(time.Second)) {
		t.Errorf("refresh %+v, first %+v", again, l)
	}

	// Another account, here and in a second process: refused.
	other := f.linkerOver(NewStore(f.db, -1, f.clk.now))
	for i, k := range []*Linker{f.linker, other} {
		_, err := k.Link(ctx, "bob", proof("sub-1"), Actor{User: "bob", Surface: SurfaceWeb})
		if RefusalReason(err) != ReasonTaken {
			t.Fatalf("process %d: relink to bob: %v", i, err)
		}
		if contains(err.Error(), "alice") {
			t.Errorf("the refusal names the owner: %v", err)
		}
		if ev := f.j.last(t); ev.Type != AuditLinkRefused || ev.Reason != ReasonTaken || ev.Outcome != audit.OutcomeDenied || ev.Target != "bob" {
			t.Errorf("recorded %+v", ev)
		}
	}

	// bob cannot unlink alice's link; alice can, and then bob links.
	if _, err := f.linker.Unlink(ctx, l.ID, "bob", UnlinkUser, Actor{User: "bob"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob unlinked alice's link: %v", err)
	}
	if _, err := f.linker.Unlink(ctx, l.ID, "alice", UnlinkUser, web); err != nil {
		t.Fatal(err)
	}
	if ev := f.j.last(t); ev.Type != AuditUnlinked || ev.Reason != UnlinkUser {
		t.Errorf("recorded %+v", ev)
	}
	if l2, err := other.Link(ctx, "bob", proof("sub-1"), Actor{User: "bob"}); err != nil || l2.User != "bob" || l2.ID == l.ID {
		t.Fatalf("bob after the unlink: %+v %v", l2, err)
	}
}

// TestConcurrentFirstLinkWins: of many processes linking one identity to
// different accounts at once, exactly one wins.
func TestConcurrentFirstLinkWins(t *testing.T) {
	f := newFixture(t)
	const n = 16
	var wg sync.WaitGroup
	wins := make(chan string, n)
	for i := range n {
		k := f.linkerOver(NewStore(f.db, -1, f.clk.now))
		user := "user" + string(rune('a'+i))
		wg.Go(func() {
			if _, err := k.Link(ctx, user, proof("contested"), Actor{User: user}); err == nil {
				wins <- user
			} else if RefusalReason(err) != ReasonTaken {
				t.Errorf("%s: %v", user, err)
			}
		})
	}
	wg.Wait()
	close(wins)
	var winners []string
	for w := range wins {
		winners = append(winners, w)
	}
	if len(winners) != 1 {
		t.Fatalf("winners %v", winners)
	}
	got, ok, err := NewStore(f.db, -1, nil).LinkedUser(ctx, iss, "contested")
	if err != nil || !ok || got != winners[0] {
		t.Fatalf("stored %q %v %v, winner %s", got, ok, err, winners[0])
	}
}

// raceDB answers the first ReplaceIf as a concurrent writer would: it
// writes another account's link under the key first.
type raceDB struct {
	*store.Memory
	once sync.Once
	race func()
}

func (d *raceDB) ReplaceIf(ctx context.Context, table, key string, match func(string, bool) bool, text string) (bool, error) {
	d.once.Do(d.race)
	return d.Memory.ReplaceIf(ctx, table, key, match, text)
}

// TestPutLosesARace: a write that meets a concurrent one reads the key
// again and finds it taken.
func TestPutLosesARace(t *testing.T) {
	mem := store.NewMemory()
	other := NewStore(mem, -1, nil)
	db := &raceDB{Memory: mem}
	db.race = func() {
		if _, _, err := other.Put(ctx, Link{Issuer: iss, Subject: "s", User: "bob", Via: ViaBrowser}); err != nil {
			t.Fatal(err)
		}
	}
	_, _, err := NewStore(db, -1, nil).Put(ctx, Link{Issuer: iss, Subject: "s", User: "alice", Via: ViaBrowser})
	if !errors.Is(err, ErrTaken) {
		t.Fatalf("Put after a lost race: %v", err)
	}
}

// TestLinkRules: reserved and badly named accounts, suspended accounts,
// providers without links and a proof of another issuer are refused,
// each recorded with its reason.
func TestLinkRules(t *testing.T) {
	f := newFixture(t)
	f.suspended["sleepy"] = true
	cases := []struct {
		account string
		p       Proof
		reason  string
	}{
		{"root", proof("a"), ReasonPrivileged},
		{"svc", proof("b"), ReasonPrivileged},
		{"super", proof("c"), ReasonPrivileged},
		{"bad name", proof("d"), ReasonPrivileged},
		{"sleepy", proof("e"), ReasonSuspended},
		{"alice", Proof{Provider: "nolinks", Issuer: iss, Subject: "f"}, ReasonDisabledProvider},
		{"alice", Proof{Provider: "cilogon", Issuer: "https://elsewhere.example.org", Subject: "g"}, ReasonVerification},
		{"alice", Proof{Provider: "cilogon", Issuer: iss}, ReasonVerification},
	}
	for _, c := range cases {
		_, err := f.linker.Link(ctx, c.account, c.p, web)
		if RefusalReason(err) != c.reason {
			t.Errorf("%s %+v: %v, want %s", c.account, c.p, err, c.reason)
			continue
		}
		if ev := f.j.last(t); ev.Type != AuditLinkRefused || ev.Reason != c.reason {
			t.Errorf("%s: recorded %+v", c.account, ev)
		}
	}
	if _, err := f.linker.Link(ctx, "alice", proof("h"), web); err != nil {
		t.Fatal(err)
	}
	// A directory that cannot answer is not a refusal: the link waits.
	if _, err := f.linker.Link(ctx, "dark", proof("i"), web); !errors.Is(err, ErrUnavailable) || RefusalReason(err) != "" {
		t.Errorf("directory down: %v", err)
	}
	if n := len(NewStore(f.db, -1, nil).mustList(t)); n != 1 {
		t.Errorf("%d links stored, want 1", n)
	}
}

func (s *Store) mustList(t *testing.T) []Link {
	t.Helper()
	l, err := s.List(ctx, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// TestLookupCache: a lookup is cached for the TTL in each process; the
// process's own writes drop it at once; another process's unlink shows
// after the TTL. With the table unreadable, a lookup is ErrUnavailable.
func TestLookupCache(t *testing.T) {
	clk := &clock{t: time.Unix(1800000000, 0)}
	db := store.NewMemory()
	a, b := NewStore(db, 30*time.Second, clk.now), NewStore(db, 30*time.Second, clk.now)
	l, _, err := a.Put(ctx, Link{Issuer: iss, Subject: "s", User: "alice", Via: ViaBrowser})
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range []*Store{a, b} {
		if u, ok, err := st.LinkedUser(ctx, iss, "s"); err != nil || !ok || u != "alice" {
			t.Fatalf("lookup %q %v %v", u, ok, err)
		}
	}
	if err := a.Delete(ctx, l); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := a.LinkedUser(ctx, iss, "s"); ok {
		t.Error("the deleting process still maps the identity")
	}
	if _, ok, _ := b.LinkedUser(ctx, iss, "s"); !ok {
		t.Error("the other process dropped its cached lookup before the TTL")
	}
	clk.add(31 * time.Second)
	if _, ok, _ := b.LinkedUser(ctx, iss, "s"); ok {
		t.Error("the other process still maps the identity after the TTL")
	}
	// Issuer and subject compare exactly.
	if _, _, err := a.Put(ctx, Link{Issuer: iss, Subject: "Case", User: "alice", Via: ViaBrowser}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := a.LinkedUser(ctx, iss, "case"); ok {
		t.Error("subjects compared without case")
	}
	if _, ok, _ := a.LinkedUser(ctx, iss+"/", "Case"); ok {
		t.Error("issuers compared loosely")
	}
	db.Fail = errors.New("down")
	clk.add(time.Minute)
	if _, _, err := a.LinkedUser(ctx, iss, "Case"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("unreadable table: %v", err)
	}
}

func TestEncodeDecode(t *testing.T) {
	in := Link{ID: "x", Issuer: iss, Subject: "s\nub", User: "alice", Provider: "cilogon", Via: ViaBrowser,
		LinkedAt: time.Unix(1, 0).UTC(), VerifiedAt: time.Unix(2, 0).UTC(), LinkedBy: "alice",
		Email: "a@example.org", Name: "Alice A"}
	out, err := decode(encode(in))
	if err != nil {
		t.Fatal(err)
	}
	in.Subject = "s ub"
	if out != in {
		t.Errorf("round trip %+v, want %+v", out, in)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// TestProvisionedStaysProvisioned: a user's proof of an identity
// provisioned to their account refreshes when it was proved and leaves it
// provisioned, so SCIM keeps control of it.
func TestProvisionedStaysProvisioned(t *testing.T) {
	f := newFixture(t)
	scim := Actor{User: "scim:comanage", Surface: SurfaceSCIM}
	p := proof("prov")
	p.Via = ViaProvisioned
	first, err := f.linker.Link(ctx, "alice", p, scim)
	if err != nil {
		t.Fatal(err)
	}
	f.clk.add(time.Hour)
	again := proof("prov")
	again.VerifiedAt = f.clk.now()
	l, err := f.linker.Link(ctx, "alice", again, web)
	if err != nil {
		t.Fatal(err)
	}
	if l.Via != ViaProvisioned || l.LinkedBy != "scim:comanage" || l.ID != first.ID || !l.VerifiedAt.Equal(f.clk.now().Truncate(time.Second)) {
		t.Errorf("re-proved %+v, first %+v", l, first)
	}
}

// TestDeleteOnlyTheRowNamed: an unlink of a link replaced since (unlinked
// and linked again, here to another account) removes nothing.
func TestDeleteOnlyTheRowNamed(t *testing.T) {
	f := newFixture(t)
	st := NewStore(f.db, -1, nil)
	old, err := f.linker.Link(ctx, "alice", proof("x"), web)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Delete(ctx, old); err != nil {
		t.Fatal(err)
	}
	if _, err := f.linker.Link(ctx, "bob", proof("x"), Actor{User: "bob"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Delete(ctx, old); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleting the replaced row: %v", err)
	}
	if u, ok, _ := st.LinkedUser(ctx, iss, "x"); !ok || u != "bob" {
		t.Errorf("bob's link is gone: %q %v", u, ok)
	}
}
