// Package idguard finds resource ids that stored records still name but
// that no configured resource has any longer: after a resource was
// renamed, IRI_STATE_DIR was lost, or an IRI_*_ID knob changed. For each
// such id it says what gives it back to a resource.
package idguard

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/store"
)

// Tables and attributes read. The service table holds the operators'
// status overrides, one ad of type IriStatusOverride per resource.
const (
	ServiceTable     = "iri_service"
	overrideAdType   = "IriStatusOverride"
	attrResourceID   = "ResourceId"
	attrIriResource  = "IriResource"
	tableJobs        = "jobs"
	tableHistory     = "history"
	historyWindow    = 30 * 24 * time.Hour
	maxOverrideRows  = 100000
	jobConstraint    = `IriJob =?= true && IriResource isnt undefined`
	taskConstraint   = `IriTask =?= true && IriResource isnt undefined`
	historySinceExpr = ` && EnteredCurrentStatus >= %d`
)

// Uses counts the records that name one resource id.
type Uses struct {
	Incidents, Events, Overrides, Jobs, Tasks int
}

func (u Uses) String() string {
	var parts []string
	add := func(n int, one, many string) {
		switch {
		case n == 1:
			parts = append(parts, "1 "+one)
		case n > 1:
			parts = append(parts, fmt.Sprintf("%d %s", n, many))
		}
	}
	add(u.Incidents, "incident", "incidents")
	add(u.Events, "event", "events")
	add(u.Overrides, "status override", "status overrides")
	add(u.Jobs, "job", "jobs")
	add(u.Tasks, "filesystem task", "filesystem tasks")
	return strings.Join(parts, ", ")
}

// kind is the resource kind the uses imply, "" when they do not say: a
// job names a compute resource, a task a filesystem.
func (u Uses) kind() string {
	switch {
	case u.Jobs > 0 && u.Tasks == 0:
		return config.KindCompute
	case u.Tasks > 0 && u.Jobs == 0:
		return config.KindFilesystem
	}
	return ""
}

// Refs are the referenced resource ids, with their uses.
type Refs map[string]*Uses

func (r Refs) use(id string) *Uses {
	u := r[id]
	if u == nil {
		u = &Uses{}
		r[id] = u
	}
	return u
}

// Counter counts the ads of a table matching a constraint by the value
// of one attribute; store.Mirror is one. A table that does not exist has
// no ads.
type Counter interface {
	CountBy(ctx context.Context, table, constraint, attr string) (map[string]int, error)
}

// Sources are where references are read from.
type Sources struct {
	// DB holds the incident, event and service tables.
	DB store.DB
	// Jobs is the htcondordb mirror of the schedd's queue and history;
	// nil skips jobs and filesystem tasks.
	Jobs Counter
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// Collect reads every reference: the incidents, events and status
// overrides, the jobs and filesystem tasks in the queue and those that
// left it in the last 30 days. It reads what it can and returns what it
// read with the errors joined.
func Collect(ctx context.Context, s Sources) (Refs, error) {
	refs := Refs{}
	var errs []error
	st := store.New(s.DB)
	if ins, err := st.Incidents(ctx); err != nil {
		errs = append(errs, err)
	} else {
		for _, in := range ins {
			for _, id := range slices.Compact(slices.Sorted(slices.Values(in.ResourceIDs))) {
				refs.use(id).Incidents++
			}
		}
	}
	if evs, err := st.Events(ctx); err != nil {
		errs = append(errs, err)
	} else {
		for _, ev := range evs {
			refs.use(ev.ResourceID).Events++
		}
	}
	if err := collectOverrides(ctx, s.DB, refs); err != nil {
		errs = append(errs, err)
	}
	if s.Jobs != nil {
		now := time.Now
		if s.Now != nil {
			now = s.Now
		}
		since := fmt.Sprintf(historySinceExpr, now().Add(-historyWindow).Unix())
		for _, q := range []struct {
			table, constraint string
			count             func(*Uses, int)
		}{
			{tableJobs, jobConstraint, func(u *Uses, n int) { u.Jobs += n }},
			{tableHistory, jobConstraint + since, func(u *Uses, n int) { u.Jobs += n }},
			{tableJobs, taskConstraint, func(u *Uses, n int) { u.Tasks += n }},
			{tableHistory, taskConstraint + since, func(u *Uses, n int) { u.Tasks += n }},
		} {
			counts, err := s.Jobs.CountBy(ctx, q.table, q.constraint, attrIriResource)
			if err != nil {
				errs = append(errs, fmt.Errorf("reading %s: %w", q.table, err))
				continue
			}
			for id, n := range counts {
				if id != "" {
					q.count(refs.use(id), n)
				}
			}
		}
	}
	return refs, errors.Join(errs...)
}

func collectOverrides(ctx context.Context, db store.DB, refs Refs) error {
	rows, err := db.Query(ctx, ServiceTable, `MyType == "`+overrideAdType+`"`, maxOverrideRows)
	if err != nil {
		return fmt.Errorf("reading %s: %w", ServiceTable, err)
	}
	for _, text := range rows {
		ad, err := parseAd(text)
		if err != nil {
			return fmt.Errorf("reading %s: %w", ServiceTable, err)
		}
		if id, ok := ad.EvaluateAttrString(attrResourceID); ok && id != "" {
			refs.use(id).Overrides++
		}
	}
	return nil
}

// parseAd reads an ad in either ClassAd syntax.
func parseAd(text string) (*classad.ClassAd, error) {
	if t := strings.TrimSpace(text); strings.HasPrefix(t, "[") {
		return classad.Parse(t)
	}
	return classad.ParseOld(text)
}

// Orphan is a referenced id no configured resource has.
type Orphan struct {
	ID   string
	Uses Uses
	// Key is the ids.json key that holds the id, "" when none does.
	Key string
	// Fix is what gives the id back: a command, or a configuration line.
	Fix string
}

// String is the warning.
func (o Orphan) String() string {
	where := "no key in " + config.IDsFileName + " holds it"
	if o.Key != "" {
		where = config.IDsFileName + " keeps it for " + o.Key + ", which is not configured"
	}
	return fmt.Sprintf("resource id %s is named by %s, but no configured resource has it (%s)", o.ID, o.Uses, where)
}

// Find returns the referenced ids that no id of cfg is, by id, each with
// its fix. stored is ids.json's content.
func Find(cfg *config.Config, stored map[string]string, refs Refs) []Orphan {
	inEffect := map[string]bool{}
	for _, e := range cfg.IDs {
		inEffect[e.ID] = true
	}
	keyOf := map[string]string{}
	for k, id := range stored {
		keyOf[id] = k
	}
	var out []Orphan
	for _, id := range slices.Sorted(maps.Keys(refs)) {
		if inEffect[id] {
			continue
		}
		o := Orphan{ID: id, Uses: *refs[id], Key: keyOf[id]}
		o.Fix = fix(cfg, stored, refs, o)
		out = append(out, o)
	}
	return out
}

// fix says what gives o's id back to a resource.
func fix(cfg *config.Config, stored map[string]string, refs Refs, o Orphan) string {
	kind := o.Uses.kind()
	if o.Key != "" {
		if e, ok := cfg.ID(o.Key); ok {
			// The key is configured, so a knob overrides the file.
			return fmt.Sprintf("remove %s from the configuration (it gives %s the id %s)", e.Knob(), o.Key, e.ID)
		}
		kind, _, _ = strings.Cut(o.Key, "/")
	}
	var candidates []config.IDEntry
	for _, e := range cfg.IDs {
		if k, _, ok := strings.Cut(e.Key, "/"); ok && (k == kind || (kind == "" && k != config.KindService)) {
			candidates = append(candidates, e)
		}
	}
	if len(candidates) != 1 {
		var names []string
		for _, e := range candidates {
			names = append(names, e.Key)
		}
		target := "KIND/NAME"
		knob := "IRI_COMPUTE_<name>_ID or IRI_FILESYSTEM_<name>_ID"
		if kind != "" {
			target = kind + "/NAME"
			knob = config.OverrideKnob(kind + "/<name>")
		}
		of := ""
		if len(names) > 0 {
			of = " (one of " + strings.Join(names, ", ") + ")"
		}
		if o.Key != "" && kind != config.KindService {
			return fmt.Sprintf("htcondor-iri resource rename %s %s%s, for the resource that had it; or set %s = %s", o.Key, target, of, knob, o.ID)
		}
		return fmt.Sprintf("set %s = %s for the resource that had it%s", knob, o.ID, of)
	}
	t := candidates[0]
	also := ""
	if u := refs[t.ID]; u != nil && t.ID != "" {
		also = fmt.Sprintf(" (its id now, %s, is named by %s too)", t.ID, u)
	}
	_, held := stored[t.Key]
	switch {
	case t.Source == config.IDOverride:
		return fmt.Sprintf("set %s = %s%s", t.Knob(), o.ID, also)
	case o.Key != "" && held:
		return fmt.Sprintf("htcondor-iri resource rename -replace %s %s%s; or set %s = %s", o.Key, t.Key, also, t.Knob(), o.ID)
	case o.Key != "":
		return fmt.Sprintf("htcondor-iri resource rename %s %s%s", o.Key, t.Key, also)
	}
	return fmt.Sprintf("set %s = %s%s", t.Knob(), o.ID, also)
}

// Sort orders orphans by their uses, most first.
func Sort(orphans []Orphan) {
	total := func(u Uses) int { return u.Incidents + u.Events + u.Overrides + u.Jobs + u.Tasks }
	slices.SortStableFunc(orphans, func(a, b Orphan) int {
		return cmp.Or(cmp.Compare(total(b.Uses), total(a.Uses)), cmp.Compare(a.ID, b.ID))
	})
}
