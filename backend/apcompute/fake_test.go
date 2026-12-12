package apcompute

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	htcondor "github.com/htcondor/golang-htcondor"

	"github.com/bbockelm/htcondor-iri/backend/jobspec"
)

type userKey struct{}

func asUser(ctx context.Context, u string) (context.Context, error) {
	return context.WithValue(ctx, userKey{}, u), nil
}

func userOf(ctx context.Context) string {
	u, _ := ctx.Value(userKey{}).(string)
	return u
}

// fakeCondor is a schedd and its mirror over one in-memory queue and
// history. Constraints are evaluated by the ClassAd library, so the
// backend's constraints are tested as written. Like a real schedd with a
// broad READ policy, queries return every matching job, whoever owns it;
// only writes check ownership.
type fakeCondor struct {
	mu      sync.Mutex
	now     func() time.Time
	next    int
	queue   []*classad.ClassAd
	history []*classad.ClassAd

	submits int
	edits   []map[string]string
	acts    []string

	submitErr error
	editErr   error
	// submitGate, when set, is received from before each Submit returns,
	// after a send on submitEntered.
	submitGate    chan struct{}
	submitEntered chan struct{}

	mirrorErr error
	// scheddErr fails the schedd's queue and history reads.
	scheddErr error
	// unmirrored ids are not in the mirror yet (lag).
	unmirrored map[string]bool
	mirrorRead int
	scheddRead int
}

func newFake(now func() time.Time) *fakeCondor {
	return &fakeCondor{now: now, next: 100, unmirrored: map[string]bool{}}
}

func (f *fakeCondor) Name() string { return "schedd@ap.test" }

func (f *fakeCondor) Submit(ctx context.Context, file string) (int, error) {
	if f.submitGate != nil {
		f.submitEntered <- struct{}{}
		<-f.submitGate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.submitErr != nil {
		return 0, f.submitErr
	}
	user := userOf(ctx)
	if user == "" {
		return 0, errors.New("unauthenticated submit")
	}
	sf, err := htcondor.ParseSubmitFile(strings.NewReader(file))
	if err != nil {
		return 0, err
	}
	f.next++
	ad, err := sf.MakeJobAd(htcondor.JobID{Cluster: f.next, Proc: 0}, nil)
	if err != nil {
		return 0, err
	}
	// golang-htcondor sends each attribute as its new-syntax unparse;
	// the schedd parses it in the old syntax. For string literals, that
	// is the difference that matters.
	for _, name := range ad.GetAttributes() {
		e, _ := ad.Lookup(name)
		if lit := e.String(); strings.HasPrefix(lit, `"`) {
			if v, ok := jobspec.ParseOldString(lit); ok {
				ad.InsertAttrString(name, v)
			}
		}
	}
	ad.InsertAttrString("Owner", user)
	ad.InsertAttr("QDate", f.now().Unix())
	ad.InsertAttr("EnteredCurrentStatus", f.now().Unix())
	f.queue = append(f.queue, ad)
	f.submits++
	return f.next, nil
}

func matches(ad *classad.ClassAd, constraint string) bool {
	e, err := classad.ParseExpr(constraint)
	if err != nil {
		panic(fmt.Sprintf("constraint %q does not parse: %v", constraint, err))
	}
	b, ok := e.Eval(ad).BoolValue()
	return ok == nil && b
}

func pick(ads []*classad.ClassAd, constraint string, limit int) []*classad.ClassAd {
	var out []*classad.ClassAd
	for _, ad := range ads {
		if matches(ad, constraint) {
			out = append(out, ad)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out
}

func (f *fakeCondor) Query(ctx context.Context, constraint string, _ []string, limit int, withClusterAds bool) ([]*classad.ClassAd, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scheddRead++
	if f.scheddErr != nil {
		return nil, f.scheddErr
	}
	if userOf(ctx) == "" {
		return nil, errors.New("unauthenticated query")
	}
	var src []*classad.ClassAd
	for _, ad := range f.queue {
		if withClusterAds {
			// The key lives on the cluster ad; a real schedd returns it
			// ahead of the procs.
			c, err := classad.Parse(ad.String())
			if err != nil {
				return nil, err
			}
			c.InsertAttr("ProcId", -1)
			src = append(src, c)
		}
		src = append(src, ad)
	}
	return pick(src, constraint, limit), nil
}

func (f *fakeCondor) History(ctx context.Context, constraint string, _ []string, limit int) ([]*classad.ClassAd, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scheddRead++
	if f.scheddErr != nil {
		return nil, f.scheddErr
	}
	if userOf(ctx) == "" {
		return nil, errors.New("unauthenticated history")
	}
	return pick(f.history, constraint, limit), nil
}

func (f *fakeCondor) find(id string) (*classad.ClassAd, int) {
	for i, ad := range f.queue {
		c, _ := ad.EvaluateAttrInt("ClusterId")
		p, _ := ad.EvaluateAttrInt("ProcId")
		if fmt.Sprintf("%d.%d", c, p) == id {
			return ad, i
		}
	}
	return nil, -1
}

func (f *fakeCondor) Edit(ctx context.Context, cluster, proc int, attrs map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.editErr != nil {
		return f.editErr
	}
	ad, _ := f.find(fmt.Sprintf("%d.%d", cluster, proc))
	if ad == nil {
		return errors.New("no such job")
	}
	if o, _ := ad.EvaluateAttrString("Owner"); o != userOf(ctx) {
		return errors.New("permission denied")
	}
	// The schedd reads edits in the old syntax.
	for k, v := range attrs {
		if strings.HasPrefix(v, `"`) {
			s, ok := jobspec.ParseOldString(v)
			if !ok {
				return fmt.Errorf("%s = %s: not an old-syntax string", k, v)
			}
			ad.InsertAttrString(k, s)
			continue
		}
		e, err := classad.ParseExpr(v)
		if err != nil {
			return fmt.Errorf("%s = %s: %w", k, v, err)
		}
		ad.InsertExpr(k, e)
	}
	f.edits = append(f.edits, attrs)
	return nil
}

func (f *fakeCondor) Act(ctx context.Context, action Action, id, reason string) (ActionResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acts = append(f.acts, fmt.Sprintf("%d %s", action, id))
	ad, i := f.find(id)
	if ad == nil {
		return htcondor.AR_NOT_FOUND, nil
	}
	if o, _ := ad.EvaluateAttrString("Owner"); o != userOf(ctx) {
		return htcondor.AR_PERMISSION_DENIED, nil
	}
	st, _ := ad.EvaluateAttrInt("JobStatus")
	switch action {
	case ActRelease:
		if st != 5 {
			return htcondor.AR_BAD_STATUS, nil
		}
		ad.InsertAttr("JobStatus", 1)
		ad.InsertAttr("EnteredCurrentStatus", f.now().Unix())
		ad.Delete("HoldReasonCode")
		ad.Delete("HoldReason")
	case ActRemove:
		ad.InsertAttr("JobStatus", 3)
		ad.InsertAttrString("RemoveReason", reason)
		f.leaveQueue(i)
	}
	return htcondor.AR_SUCCESS, nil
}

// leaveQueue moves queue[i] to the history.
func (f *fakeCondor) leaveQueue(i int) {
	ad := f.queue[i]
	ad.InsertAttr("EnteredHistoryTime", f.now().Unix())
	ad.InsertAttr("EnteredCurrentStatus", f.now().Unix())
	f.queue = append(f.queue[:i], f.queue[i+1:]...)
	f.history = append([]*classad.ClassAd{ad}, f.history...)
}

// finish completes a job with an exit code (or a signal, when sig > 0).
func (f *fakeCondor) finish(id string, exit, sig int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ad, i := f.find(id)
	if ad == nil {
		panic("finish: no job " + id)
	}
	ad.InsertAttr("JobStatus", 4)
	if sig > 0 {
		ad.InsertAttrBool("ExitBySignal", true)
		ad.InsertAttr("ExitSignal", int64(sig))
	} else {
		ad.InsertAttrBool("ExitBySignal", false)
		ad.InsertAttr("ExitCode", int64(exit))
	}
	f.leaveQueue(i)
}

// set sets attributes on a queued job.
func (f *fakeCondor) set(id string, kv map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ad, _ := f.find(id)
	if ad == nil {
		panic("set: no job " + id)
	}
	for k, v := range kv {
		_ = ad.Set(k, v)
	}
}

// add puts a job in the queue directly, as condor_submit would.
func (f *fakeCondor) add(text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ad, err := classad.Parse(text)
	if err != nil {
		panic(err)
	}
	f.queue = append(f.queue, ad)
}

// mirror is the htcondordb view of the same store.
type fakeMirror struct{ f *fakeCondor }

func (m fakeMirror) Query(_ context.Context, table, constraint string, _ []string, limit int) ([]*classad.ClassAd, error) {
	f := m.f
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mirrorRead++
	if f.mirrorErr != nil {
		return nil, f.mirrorErr
	}
	src := f.queue
	if table == TableHistory {
		src = f.history
	} else if table != TableJobs {
		return nil, fmt.Errorf("no table %s", table)
	}
	var visible []*classad.ClassAd
	for _, ad := range src {
		c, _ := ad.EvaluateAttrInt("ClusterId")
		p, _ := ad.EvaluateAttrInt("ProcId")
		if !f.unmirrored[fmt.Sprintf("%d.%d", c, p)] {
			visible = append(visible, ad)
		}
	}
	return pick(visible, constraint, limit), nil
}
