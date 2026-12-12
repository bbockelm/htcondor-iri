package webui

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/iri"
)

// Check is one backend health check for the admin views.
type Check struct {
	Name   string `json:"name"`
	Status string `json:"status"` // up, degraded, down or unknown
	Detail string `json:"detail,omitempty"`
}

// HealthFunc runs the backend health checks.
type HealthFunc func(ctx context.Context) []Check

// Limits of the admin overview.
const (
	maxFailures = 50
	maxEvents   = 50
	// adminTimeout bounds the overview's backend reads together.
	adminTimeout = 20 * time.Second
)

// userCounts is one user's activity in the window.
type userCounts struct {
	User      string `json:"user"`
	Jobs      int    `json:"jobs"`
	Tasks     int    `json:"tasks"`
	Queued    int    `json:"queued"`
	Active    int    `json:"active"`
	Completed int    `json:"completed"`
	Failed    int    `json:"failed"`
	Held      int    `json:"held"`
	Canceled  int    `json:"canceled"`
}

// handleAdminOverview answers per-user counts, recent failures, incidents,
// events, resource status and backend health. Read-only.
func (s *Server) handleAdminOverview(w http.ResponseWriter, r *http.Request, _ *session) {
	ctx, cancel := context.WithTimeout(r.Context(), adminTimeout)
	defer cancel()
	out := map[string]any{"window_days": int(s.o.ActivityWindow / (24 * time.Hour))}
	errs := map[string]string{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	run := func(key string, f func() (any, error)) {
		wg.Go(func() {
			v, err := f()
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				s.log.WarnContext(ctx, "web admin overview: read failed", "part", key, "error", err)
				errs[key] = "unavailable"
				return
			}
			out[key] = v
		})
	}
	run("activity", func() (any, error) {
		rows, truncated, err := s.act.rows(ctx, "", true)
		if err != nil {
			return nil, err
		}
		sum := summarize(rows)
		sum.Truncated = truncated
		return sum, nil
	})
	run("health", func() (any, error) {
		if s.o.Health == nil {
			return []Check{}, nil
		}
		return s.o.Health(ctx), nil
	})
	if st := s.o.Status; st != nil {
		run("incidents", func() (any, error) {
			list, err := st.Incidents(ctx, api.GetIncidentsParams{})
			if err != nil {
				return nil, err
			}
			out := make([]api.Incident, 0, len(list))
			for _, in := range list {
				out = append(out, in.Incident)
			}
			slices.SortFunc(out, func(a, b api.Incident) int { return b.Start.Compare(a.Start) })
			return out, nil
		})
		run("events", func() (any, error) {
			list, err := st.Events(ctx, api.GetEventsByIncidentParams{})
			if err != nil {
				return nil, err
			}
			out := make([]api.Event, 0, len(list))
			for _, ev := range list {
				out = append(out, ev.Event)
			}
			slices.SortFunc(out, func(a, b api.Event) int { return b.OccurredAt.Compare(a.OccurredAt) })
			if len(out) > maxEvents {
				out = out[:maxEvents]
			}
			return out, nil
		})
		run("resources", func() (any, error) { return s.resourceStatus(ctx, st) })
	}
	wg.Wait()
	out["errors"] = errs
	writeJSON(w, http.StatusOK, out)
}

// resourceRow is a configured resource and its live status.
type resourceRow struct {
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Status string `json:"status"`
}

func (s *Server) resourceStatus(ctx context.Context, st iri.Status) ([]resourceRow, error) {
	ids := make([]string, 0, len(s.o.Resources))
	for _, r := range s.o.Resources {
		ids = append(ids, r.ID)
	}
	got, err := st.ResourceStatus(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]resourceRow, 0, len(ids))
	for _, r := range s.o.Resources {
		status := "unknown"
		if v, ok := got[r.ID]; ok {
			status = string(v)
		}
		out = append(out, resourceRow{Name: r.Name, Kind: r.Kind, Status: status})
	}
	return out, nil
}

// summary is the activity part of the admin overview.
type summary struct {
	Users          []userCounts `json:"users"`
	RecentFailures []Row        `json:"recent_failures"`
	Total          int          `json:"total"`
	// Truncated: more rows matched than one read takes; the counts are
	// of the newest.
	Truncated bool `json:"truncated"`
}

func summarize(rows []Row) summary {
	by := map[string]*userCounts{}
	var fails []Row
	for _, r := range rows {
		u := by[r.Owner]
		if u == nil {
			u = &userCounts{User: r.Owner}
			by[r.Owner] = u
		}
		if r.Kind == "task" {
			u.Tasks++
		} else {
			u.Jobs++
		}
		switch r.State {
		case "queued", "pending":
			u.Queued++
		case "active":
			u.Active++
		case "completed":
			u.Completed++
		case "failed":
			u.Failed++
		case "held":
			u.Held++
		case "canceled":
			u.Canceled++
		}
		if r.Failed() && len(fails) < maxFailures {
			fails = append(fails, adminView(r))
		}
	}
	users := make([]userCounts, 0, len(by))
	for _, u := range by {
		users = append(users, *u)
	}
	slices.SortFunc(users, func(a, b userCounts) int {
		return cmp.Or(cmp.Compare(b.Jobs+b.Tasks, a.Jobs+a.Tasks), cmp.Compare(a.User, b.User))
	})
	if fails == nil {
		fails = []Row{}
	}
	return summary{Users: users, RecentFailures: fails, Total: len(rows)}
}

// adminView is a row as an administrator sees it: a task's result is
// shown only when the task failed (it is then the error), since a
// successful view, head or tail result is the content of a user's file.
func adminView(r Row) Row {
	if r.Kind == "task" && r.State != "failed" {
		r.Result = ""
	}
	return r
}

// handleAdminActivity lists every user's IRI jobs and tasks, or one
// user's with ?user=.
func (s *Server) handleAdminActivity(w http.ResponseWriter, r *http.Request, _ *session) {
	user := r.URL.Query().Get("user")
	rows, truncated, err := s.act.rows(r.Context(), user, user == "")
	if err != nil {
		s.activityError(w, r, err)
		return
	}
	for i := range rows {
		rows[i] = adminView(rows[i])
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"user":        user,
		"window_days": int(s.o.ActivityWindow / (24 * time.Hour)),
		"rows":        rows,
		"truncated":   truncated,
	})
}
