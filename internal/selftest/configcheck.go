package selftest

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/bbockelm/htcondor-iri/account/projectmap"
	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/internal/config"
)

// daemonKnobSuffixes are IRI_<suffix> knobs that condor_master and the
// HTCondor daemon libraries read for the daemon named IRI, not the
// server's own settings.
var daemonKnobSuffixes = []string{
	"ARGS", "ENVIRONMENT", "USERID", "DEBUG", "ADDRESS_FILE", "DAEMON_AD_FILE",
	"SUPER_ADDRESS_FILE", "NOT_RESPONDING_TIMEOUT", "LOCK", "LOG_KEEP_OPEN",
	"LOG_STARTUP", "MAX_FILE_DESCRIPTORS", "ATTRS", "EXPRS", "SETTABLE_ATTRS",
}

func checkConfig(r *Report, e *Env) {
	const g = "config"
	if e.ConfigErr != nil {
		var ce *config.Error
		if errors.As(e.ConfigErr, &ce) {
			for _, p := range ce.Problems {
				r.Fail(g, "knob", "correct the knob in the HTCondor configuration; `htcondor-iri config check` lists every problem", "%s", p)
			}
		} else {
			r.Fail(g, "load", "check CONDOR_CONFIG and that the configuration files are readable", "%v", e.ConfigErr)
		}
		return
	}
	cfg := e.Config
	r.Pass(g, "load", "configuration loads: backend %s, topology %s, %d compute and %d filesystem resources, %d auth providers",
		cfg.Backend, cfg.Topology, len(cfg.Compute), len(cfg.Filesystems), len(cfg.AuthProviders))
	if cfg.Topology == config.TopologyRemote {
		r.Pass(g, "user-credentials", "IRI_USER_CREDENTIALS = %s", cfg.UserCredentials)
	}
	for _, w := range cfg.Warnings {
		if strings.HasPrefix(w, "IRI_FILESYSTEM_") {
			continue // reported with the filesystems
		}
		r.Warn(g, "warning", "see the knob's entry in docs/operating/configuration.md", "%s", w)
	}
	if cfg.AccountProjectMap != "" && cfg.AccountSource == config.AccountHTCondor {
		if _, err := projectmap.Load(cfg.AccountProjectMap); err != nil {
			r.Fail(g, "project-map", "fix IRI_ACCOUNT_PROJECT_MAP: one `* <user> <project>,<project>` line per user", "IRI_ACCOUNT_PROJECT_MAP: %v", err)
		} else {
			r.Pass(g, "project-map", "IRI_ACCOUNT_PROJECT_MAP %s parses", cfg.AccountProjectMap)
		}
	}
	if cfg.TestTokens {
		where := "a peer on this host"
		if !cfg.TestTokensLocalOnly {
			where = "any peer (IRI_TEST_TOKENS_LOCAL_ONLY = false)"
		}
		r.Warn(g, "test-tokens", "set IRI_TEST_TOKENS = false outside testing, and restart the server",
			"IRI_TEST_TOKENS is true: %s with ADMINISTRATOR authorization can mint tokens that act as any unprivileged mapped user", where)
	}
	checkKnobNames(r, e)
}

// checkKnobNames flags IRI_* knobs the server does not read, and
// deprecated ones.
func checkKnobNames(r *Report, e *Env) {
	const g = "config"
	if e.Keys == nil {
		r.Skip(g, "unknown-knobs", "the configuration's knob names are not available")
		return
	}
	known := KnobsRead(e.Config)
	var set []string
	for _, k := range e.Keys {
		if strings.HasPrefix(strings.ToUpper(k), "IRI_") {
			set = append(set, k)
		}
	}
	sort.Strings(set)
	used := macrosUsed(e)
	bad := 0
	for _, k := range set {
		up := strings.ToUpper(k)
		if known[up] || used[up] {
			continue
		}
		if repl, ok := lookupFold(config.DeprecatedKnobs, up); ok {
			bad++
			r.Warn(g, "deprecated-knob", repl, "%s is deprecated", k)
			continue
		}
		if slices.Contains(daemonKnobSuffixes, strings.TrimPrefix(up, "IRI_")) {
			continue
		}
		bad++
		reason, fix := unknownKnob(e.Config, up, known)
		r.Warn(g, "unknown-knob", fix, "%s %s", k, reason)
	}
	if bad == 0 {
		r.Pass(g, "unknown-knobs", "all %d IRI_* knobs set are read by the server", len(set))
	}
}

var macroRE = regexp.MustCompile(`\$\(([A-Za-z0-9_.]+)`)

// macrosUsed returns, upper-cased, the names other knobs use as $(NAME).
func macrosUsed(e *Env) map[string]bool {
	out := map[string]bool{}
	if e.RawValue == nil {
		return out
	}
	for _, k := range e.Keys {
		v, ok := e.RawValue(k)
		if !ok {
			continue
		}
		for _, m := range macroRE.FindAllStringSubmatch(v, -1) {
			out[strings.ToUpper(m[1])] = true
		}
	}
	return out
}

// unknownKnob explains why name is not read and suggests a fix.
func unknownKnob(cfg *config.Config, name string, known map[string]bool) (reason, fix string) {
	for _, l := range []struct{ prefix, list string }{
		{"IRI_FILESYSTEM_", "IRI_FILESYSTEMS"},
		{"IRI_COMPUTE_", "IRI_COMPUTE_RESOURCES"},
		{"IRI_AUTH_", "IRI_AUTH_PROVIDERS"},
	} {
		rest, ok := strings.CutPrefix(name, l.prefix)
		if !ok || name == l.list {
			continue
		}
		entry, _, ok := strings.Cut(rest, "_")
		if !ok || entry == "" {
			continue
		}
		listed := false
		for _, n := range listEntries(cfg, l.list) {
			if strings.EqualFold(n, entry) {
				listed = true
			}
		}
		if !listed {
			return fmt.Sprintf("is not read: %s does not list %q", l.list, strings.ToLower(entry)),
				fmt.Sprintf("add the entry to %s, or remove the knob", l.list)
		}
	}
	reason = "is not a knob htcondor-iri reads"
	if s := closest(name, known); s != "" {
		return reason, fmt.Sprintf("did you mean %s? Otherwise remove it", s)
	}
	return reason, "check its spelling against docs/operating/configuration.md, or remove it"
}

func listEntries(cfg *config.Config, list string) []string {
	v, _ := cfg.Param(list)
	return strings.FieldsFunc(v, func(c rune) bool { return c == ',' || c == ' ' || c == '\t' })
}

func lookupFold(m map[string]string, k string) (string, bool) {
	for name, v := range m {
		if strings.EqualFold(name, k) {
			return v, true
		}
	}
	return "", false
}

// recorder records the knobs read through it.
type recorder struct {
	p        config.Params
	read     map[string]bool
	override map[string]string
}

func (r *recorder) Get(key string) (string, bool) {
	r.read[strings.ToUpper(key)] = true
	if v, ok := r.override[strings.ToUpper(key)]; ok {
		return v, true
	}
	if r.p == nil {
		return "", false
	}
	return r.p.Get(key)
}

// KnobsRead returns, upper-cased, every IRI_* knob the server reads for
// cfg's configuration: those internal/config reads and each
// authentication provider's.
func KnobsRead(cfg *config.Config) map[string]bool {
	rec := &recorder{p: cfg.Params(), read: map[string]bool{}}
	_, _ = config.FromParams(rec)
	// One provider at a time, so one provider's error does not hide the
	// knobs of the ones after it.
	for _, name := range listEntries(cfg, "IRI_AUTH_PROVIDERS") {
		rec.override = map[string]string{"IRI_AUTH_PROVIDERS": name}
		_, _ = auth.FromConfig(rec.Get)
	}
	out := map[string]bool{}
	for k := range rec.read {
		if strings.HasPrefix(k, "IRI_") {
			out[k] = true
		}
	}
	return out
}

// closest returns the known knob nearest to name, if it is close.
func closest(name string, known map[string]bool) string {
	best, bestD := "", 4
	for k := range known {
		if d := distance(name, k); d < bestD || (d == bestD && k < best) {
			best, bestD = k, d
		}
	}
	return best
}

// distance is the Levenshtein distance between a and b.
func distance(a, b string) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}
