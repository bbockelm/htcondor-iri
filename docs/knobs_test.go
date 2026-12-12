package docs

import (
	"io/fs"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/internal/config"
)

// listEntry is the name given to every list knob (IRI_COMPUTE_RESOURCES,
// IRI_FILESYSTEMS, IRI_AUTH_PROVIDERS), so that the per-entry knobs read
// for it can be written back as <name>.
const listEntry = "zz9"

// recorder is a configuration that records every knob read from it.
type recorder struct {
	values map[string]string
	read   map[string]bool
}

func (r *recorder) Get(key string) (string, bool) {
	r.read[key] = true
	v, ok := r.values[key]
	return v, ok
}

// knobsRead returns every IRI_* knob the server's configuration readers
// (internal/config and the authentication providers) look at, with list
// entries written as <name>.
func knobsRead(t *testing.T) map[string]bool {
	t.Helper()
	rec := &recorder{read: map[string]bool{}, values: map[string]string{
		"IRI_TOPOLOGY":          "REMOTE",
		"IRI_COMPUTE_RESOURCES": listEntry,
		"IRI_FILESYSTEMS":       listEntry,
		"IRI_AUTH_PROVIDERS":    listEntry,
	}}
	// The configuration is incomplete on purpose; only the reads matter.
	_, _ = config.FromParams(rec)
	for _, typ := range []string{auth.TypeAmSCKeycard, auth.TypeOIDC, auth.TypeHTCondorAPI} {
		rec.values["IRI_AUTH_"+listEntry+"_TYPE"] = typ
		_, _ = auth.FromConfig(rec.Get)
	}
	out := map[string]bool{}
	for k := range rec.read {
		if strings.HasPrefix(k, "IRI_") {
			out[strings.ReplaceAll(k, listEntry, "<name>")] = true
		}
	}
	return out
}

// knobCell finds the knobs a configuration reference table row documents:
// every `IRI_...` in its first cell.
var (
	rowRE  = regexp.MustCompile(`^\|([^|]*)\|`)
	knobRE = regexp.MustCompile("`(IRI_[A-Za-z0-9_<>]+)`")
)

// documented returns the knobs in the first column of the configuration
// reference's tables.
func documented(t *testing.T) map[string]bool {
	t.Helper()
	b, err := fs.ReadFile(FS, "operating/configuration.md")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for line := range strings.SplitSeq(string(b), "\n") {
		m := rowRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		for _, k := range knobRE.FindAllStringSubmatch(m[1], -1) {
			out[k[1]] = true
		}
	}
	return out
}

// notReadByTheServer are IRI_* names the reference documents that
// condor_master or golang-htcondor's daemon, logging and audit packages
// read, not htcondor-iri's configuration readers.
var notReadByTheServer = map[string]bool{
	"IRI_ARGS":            true,
	"IRI_DEBUG":           true,
	"IRI_AUDIT_LOG":       true,
	"IRI_ADDRESS_FILE":    true,
	"IRI_NAME":            true,
	"IRI_UPDATE_INTERVAL": true,
}

// TestConfigurationReference: the reference documents every IRI_* knob the
// server reads, and nothing it does not.
func TestConfigurationReference(t *testing.T) {
	read := knobsRead(t)
	doc := documented(t)
	if len(read) < 60 {
		t.Fatalf("recorded only %d knobs read; is the recorder wired in?", len(read))
	}
	if len(doc) < 60 {
		t.Fatalf("found only %d knobs in operating/configuration.md tables", len(doc))
	}
	var missing, stale []string
	for k := range read {
		if !doc[k] {
			missing = append(missing, k)
		}
	}
	for k := range doc {
		if !read[k] && !notReadByTheServer[k] {
			stale = append(stale, k)
		}
	}
	sort.Strings(missing)
	sort.Strings(stale)
	for _, k := range missing {
		t.Errorf("operating/configuration.md does not document %s", k)
	}
	for _, k := range stale {
		t.Errorf("operating/configuration.md documents %s, which the server does not read", k)
	}
	t.Logf("%d knobs read, %d documented", len(read), len(doc))
}
