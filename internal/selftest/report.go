// Package selftest checks a deployment the way an administrator would:
// configuration, the schedd and htcondordb behind it, the batch system a
// CE routes to, filesystems, authentication providers, TLS, the off-host
// issuer and, end to end, a job and its output through the server's own
// API. Each check reports PASS, WARN, FAIL or SKIP with a one-line reason
// and, when it is not PASS, a fix.
package selftest

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

// Status is a check's outcome.
type Status string

// Outcomes.
const (
	Pass Status = "PASS"
	Warn Status = "WARN"
	Fail Status = "FAIL"
	Skip Status = "SKIP"
)

// Result is one check's outcome.
type Result struct {
	// Group is the area: config, schedd, htcondordb, ce, slurm, condor,
	// filesystem, auth, tls, issuer, e2e.
	Group string `json:"group"`
	// Check names the check within its group.
	Check  string `json:"check"`
	Status Status `json:"status"`
	// Reason is one line: what was found.
	Reason string `json:"reason"`
	// Fix is what to change, for WARN and FAIL.
	Fix string `json:"fix,omitempty"`
}

// Step is one entry of the end-to-end timeline.
type Step struct {
	At      time.Time     `json:"at"`
	Elapsed time.Duration `json:"elapsed_ns"`
	Event   string        `json:"event"`
}

// Report collects results. It is safe for concurrent use.
type Report struct {
	mu       sync.Mutex
	Results  []Result `json:"results"`
	Timeline []Step   `json:"timeline,omitempty"`
}

func (r *Report) add(res Result) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Results = append(r.Results, res)
}

// Pass, Warn, Fail and Skip record one result.
func (r *Report) Pass(group, check, format string, args ...any) {
	r.add(Result{Group: group, Check: check, Status: Pass, Reason: fmt.Sprintf(format, args...)})
}

// Warn records a warning with a fix.
func (r *Report) Warn(group, check, fix, format string, args ...any) {
	r.add(Result{Group: group, Check: check, Status: Warn, Reason: fmt.Sprintf(format, args...), Fix: fix})
}

// Fail records a failure with a fix.
func (r *Report) Fail(group, check, fix, format string, args ...any) {
	r.add(Result{Group: group, Check: check, Status: Fail, Reason: fmt.Sprintf(format, args...), Fix: fix})
}

// Skip records a check that did not run, and why.
func (r *Report) Skip(group, check, format string, args ...any) {
	r.add(Result{Group: group, Check: check, Status: Skip, Reason: fmt.Sprintf(format, args...)})
}

func (r *Report) step(start time.Time, now time.Time, format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Timeline = append(r.Timeline, Step{At: now, Elapsed: now.Sub(start), Event: fmt.Sprintf(format, args...)})
}

// Count returns the number of results with status s.
func (r *Report) Count(s Status) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, res := range r.Results {
		if res.Status == s {
			n++
		}
	}
	return n
}

// Failed reports whether any check failed.
func (r *Report) Failed() bool { return r.Count(Fail) > 0 }

// Find returns the results of group and check, in order.
func (r *Report) Find(group, check string) []Result {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Result
	for _, res := range r.Results {
		if res.Group == group && res.Check == check {
			out = append(out, res)
		}
	}
	return out
}

// WriteText writes one line per result, a fix line under each WARN and
// FAIL, the timeline when there is one, and a summary.
func (r *Report) WriteText(w io.Writer) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	var b strings.Builder
	for _, res := range r.Results {
		fmt.Fprintf(&b, "%-4s  %-10s  %-18s  %s\n", res.Status, res.Group, res.Check, res.Reason)
		if res.Fix != "" && (res.Status == Warn || res.Status == Fail) {
			fmt.Fprintf(&b, "%38s fix: %s\n", "", res.Fix)
		}
	}
	if len(r.Timeline) > 0 {
		b.WriteString("\nend-to-end timeline:\n")
		for _, s := range r.Timeline {
			fmt.Fprintf(&b, "  %s  +%7.1fs  %s\n", s.At.Format("15:04:05.000"), s.Elapsed.Seconds(), s.Event)
		}
	}
	counts := map[Status]int{}
	for _, res := range r.Results {
		counts[res.Status]++
	}
	fmt.Fprintf(&b, "\n%d checks: %d passed, %d warnings, %d failed, %d skipped\n",
		len(r.Results), counts[Pass], counts[Warn], counts[Fail], counts[Skip])
	_, err := io.WriteString(w, b.String())
	return err
}

// WriteJSON writes the report as one JSON document.
func (r *Report) WriteJSON(w io.Writer) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	counts := map[string]int{"total": len(r.Results)}
	for _, res := range r.Results {
		counts[strings.ToLower(string(res.Status))]++
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(struct {
		Results  []Result       `json:"results"`
		Timeline []Step         `json:"timeline,omitempty"`
		Summary  map[string]int `json:"summary"`
	}{r.Results, r.Timeline, counts})
}
