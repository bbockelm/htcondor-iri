// Package config reads the IRI_* knobs from HTCondor configuration and
// validates them.
//
// Every knob lives in the HTCondor configuration the server runs under
// (CONDOR_CONFIG), so condor_config_val reads the same values. Names in the
// list knobs (IRI_COMPUTE_RESOURCES, IRI_FILESYSTEMS, IRI_AUTH_PROVIDERS)
// become part of other knob names and, like those, are compared without
// regard to case.
package config

import (
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	htcconfig "github.com/htcondor/golang-htcondor/config"
)

// Backend selects what the deployment fronts.
type Backend string

// Backends.
const (
	BackendAP Backend = "AP"
	BackendCE Backend = "CE"
)

// Topology selects how the server reaches the schedd's host.
type Topology string

// Topologies.
const (
	TopologyColocated Topology = "COLOCATED"
	TopologyRemote    Topology = "REMOTE"
)

// AuthType is the kind of an authentication provider.
type AuthType string

// Authentication provider types.
const (
	AuthAmscKeycard AuthType = "amsc_keycard"
	AuthOIDC        AuthType = "oidc"
)

// Account sources.
const (
	AccountHTCondor = "htcondor"
	AccountSlurm    = "slurm"
	AccountNone     = "none"
)

// logicalNames are the IRI LogicalName values a filesystem may claim.
var logicalNames = []string{"home", "scratch", "project", "campaign", "archive", "shared", "temporary"}

// Params is the read side of an HTCondor configuration.
// *htcconfig.Config satisfies it.
type Params interface {
	Get(key string) (string, bool)
}

// Facility describes the facility (IRI_FACILITY_*).
type Facility struct {
	ID        string
	Name      string // IRI_FACILITY_NAME
	ShortName string // IRI_FACILITY_SHORT_NAME
	URL       string // IRI_FACILITY_URL; published as the support URI
}

// Site describes the one site of a deployment (IRI_SITE_*).
type Site struct {
	ID   string
	Name string // IRI_SITE_NAME; defaults to the facility name
	// Location is IRI_SITE_LOCATION as written. It reads as
	// "<locality>[, <state or province>[, <country>]]", split into the
	// three fields below.
	Location        string
	Locality        string
	StateOrProvince string
	Country         string
}

// ComputeResource is one IRI_COMPUTE_RESOURCES entry.
type ComputeResource struct {
	ID          string
	Name        string // the list entry
	Description string // IRI_COMPUTE_<name>_DESCRIPTION
	Queue       string // IRI_COMPUTE_<name>_QUEUE; required in CE mode
}

// Filesystem is one IRI_FILESYSTEMS entry.
type Filesystem struct {
	ID          string
	Name        string // the list entry
	Root        string // IRI_FILESYSTEM_<name>_ROOT, absolute and cleaned
	LogicalName string // IRI_FILESYSTEM_<name>_LOGICAL_NAME, an IRI LogicalName
	Description string // IRI_FILESYSTEM_<name>_DESCRIPTION, optional
}

// AuthProvider is one IRI_AUTH_PROVIDERS entry. Knobs beyond the ones
// parsed here are read through Config.Param with Knob.
type AuthProvider struct {
	Name       string
	Type       AuthType // IRI_AUTH_<name>_TYPE
	Audience   string   // IRI_AUTH_<name>_AUDIENCE (required)
	ProjectMap string   // IRI_AUTH_<name>_PROJECT_MAP (amsc_keycard: required)
	Issuer     string   // IRI_AUTH_<name>_ISSUER (required)
	Mapfile    string   // IRI_AUTH_<name>_MAPFILE (oidc: required)
}

// Knob returns the name of the provider's knob with the given suffix,
// e.g. Knob("JWKS_URL") is IRI_AUTH_<name>_JWKS_URL.
func (a AuthProvider) Knob(suffix string) string {
	return "IRI_AUTH_" + a.Name + "_" + suffix
}

// Config is the validated deployment configuration.
type Config struct {
	Backend       Backend  // IRI_BACKEND, default AP
	Topology      Topology // IRI_TOPOLOGY, default COLOCATED
	ScheddName    string   // IRI_SCHEDD_NAME
	ScheddAddress string   // IRI_SCHEDD_ADDRESS
	Listen        string   // IRI_LISTEN, default :8443
	// PublicURL (IRI_PUBLIC_URL) is the URL clients reach the server at,
	// without the /api/v2 suffix. Empty: derive it from each request.
	PublicURL string
	// TLSCertFile and TLSKeyFile (IRI_TLS_CERTIFICATE_FILE,
	// IRI_TLS_KEY_FILE) enable HTTPS on the listener. Both or neither.
	TLSCertFile string
	TLSKeyFile  string

	Facility    Facility
	Site        Site
	Compute     []ComputeResource
	Filesystems []Filesystem

	AuthProviders []AuthProvider

	AccountSource    string // IRI_ACCOUNT_SOURCE: htcondor, slurm or none (default)
	AccountAttribute string // IRI_ACCOUNT_ATTRIBUTE, default ProjectName

	HTCondorDBAddress string // IRI_HTCONDORDB_ADDRESS; empty: locate through the collector

	IdempotencyHistoryWindow time.Duration // IRI_IDEMPOTENCY_HISTORY_WINDOW (seconds), default 1 day

	StateDir string // IRI_STATE_DIR, default /var/lib/htcondor-iri

	// ServiceUser (IRI_SERVICE_USER) as set: the local account the server
	// acts as for its own reads (htcondordb). Co-located, empty means the
	// account the process runs as; Issuer.ServiceUser holds the REMOTE
	// topology's default.
	ServiceUser string

	// Jobs holds the compute knobs that are not per resource.
	Jobs JobsConfig

	// Issuer is the off-host SciTokens issuer (IRI_ISSUER_*); validated
	// only in the REMOTE topology.
	Issuer Issuer

	// Warnings are problems that do not stop the server.
	Warnings []string

	params Params
}

// Param returns the raw (macro-expanded) value of any configuration knob.
func (c *Config) Param(name string) (string, bool) {
	if c.params == nil {
		return "", false
	}
	v, ok := c.params.Get(name)
	return strings.TrimSpace(v), ok
}

// Params returns the configuration the knobs were read from.
func (c *Config) Params() Params { return c.params }

// Load reads the HTCondor configuration named by CONDOR_CONFIG (or the
// default locations) and validates the IRI_* knobs in it.
func Load() (*Config, error) {
	p, err := htcconfig.New()
	if err != nil {
		return nil, fmt.Errorf("read HTCondor configuration: %w", err)
	}
	return FromParams(p)
}

// LoadFile is Load with an explicit root configuration file.
func LoadFile(path string) (*Config, error) {
	p, err := htcconfig.NewWithOptions(htcconfig.ConfigOptions{ConfigFile: path})
	if err != nil {
		return nil, fmt.Errorf("read HTCondor configuration %s: %w", path, err)
	}
	return FromParams(p)
}

var nameRE = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

// FromParams validates the IRI_* knobs in p. The error, if any, lists every
// problem found, each naming its knob.
func FromParams(p Params) (*Config, error) {
	r := reader{p: p}
	c := &Config{params: p}

	c.Backend = Backend(strings.ToUpper(r.str("IRI_BACKEND", string(BackendAP))))
	if c.Backend != BackendAP && c.Backend != BackendCE {
		r.errf("IRI_BACKEND", "must be AP or CE, not %q", c.Backend)
	}
	c.Topology = Topology(strings.ToUpper(r.str("IRI_TOPOLOGY", string(TopologyColocated))))
	if c.Topology != TopologyColocated && c.Topology != TopologyRemote {
		r.errf("IRI_TOPOLOGY", "must be COLOCATED or REMOTE, not %q", c.Topology)
	}
	c.ScheddName = r.str("IRI_SCHEDD_NAME", "")
	c.ScheddAddress = r.str("IRI_SCHEDD_ADDRESS", "")
	if c.Topology == TopologyRemote && c.ScheddName == "" && c.ScheddAddress == "" {
		r.errf("IRI_SCHEDD_NAME", "REMOTE topology needs IRI_SCHEDD_NAME or IRI_SCHEDD_ADDRESS")
	}

	c.Listen = r.str("IRI_LISTEN", ":8443")
	c.PublicURL = strings.TrimRight(r.str("IRI_PUBLIC_URL", ""), "/")
	if c.PublicURL != "" {
		r.httpURL("IRI_PUBLIC_URL", c.PublicURL)
	}
	c.TLSCertFile = r.str("IRI_TLS_CERTIFICATE_FILE", "")
	c.TLSKeyFile = r.str("IRI_TLS_KEY_FILE", "")
	if (c.TLSCertFile == "") != (c.TLSKeyFile == "") {
		r.errf("IRI_TLS_CERTIFICATE_FILE", "IRI_TLS_CERTIFICATE_FILE and IRI_TLS_KEY_FILE must be set together")
	}

	// Facility and site.
	c.Facility.Name = r.str("IRI_FACILITY_NAME", "")
	if c.Facility.Name == "" {
		r.errf("IRI_FACILITY_NAME", "is required")
	}
	c.Facility.ShortName = r.str("IRI_FACILITY_SHORT_NAME", "")
	switch {
	case c.Facility.ShortName == "":
		r.errf("IRI_FACILITY_SHORT_NAME", "is required (resource ids derive from it)")
	case !nameRE.MatchString(c.Facility.ShortName):
		r.errf("IRI_FACILITY_SHORT_NAME", "%q may contain only letters, digits and _", c.Facility.ShortName)
	}
	c.Facility.URL = r.str("IRI_FACILITY_URL", "")
	if c.Facility.URL != "" {
		r.httpURL("IRI_FACILITY_URL", c.Facility.URL)
	}
	c.Facility.ID = FacilityID(c.Facility.ShortName)

	c.Site.Name = r.str("IRI_SITE_NAME", c.Facility.Name)
	c.Site.Location = r.str("IRI_SITE_LOCATION", "")
	c.Site.Locality, c.Site.StateOrProvince, c.Site.Country = splitLocation(c.Site.Location)
	c.Site.ID = SiteID(c.Facility.ShortName, c.Site.Name)

	// Compute resources.
	for _, name := range r.names("IRI_COMPUTE_RESOURCES") {
		cr := ComputeResource{
			Name:        name,
			Description: r.str("IRI_COMPUTE_"+name+"_DESCRIPTION", ""),
			Queue:       r.str("IRI_COMPUTE_"+name+"_QUEUE", ""),
			ID:          ResourceID(c.Facility.ShortName, KindCompute, name),
		}
		if c.Backend == BackendCE && cr.Queue == "" {
			r.errf("IRI_COMPUTE_"+name+"_QUEUE", "is required in CE mode (the batch queue this resource submits to)")
		}
		c.Compute = append(c.Compute, cr)
	}
	if c.Backend == BackendAP && len(c.Compute) > 1 {
		r.errf("IRI_COMPUTE_RESOURCES", "AP mode advertises one compute resource (the pool), not %d", len(c.Compute))
	}
	if len(c.Compute) == 0 {
		c.Warnings = append(c.Warnings, "IRI_COMPUTE_RESOURCES is empty: no compute resource is advertised")
	}

	// Filesystems.
	roots := map[string]string{}
	for _, name := range r.names("IRI_FILESYSTEMS") {
		fs := Filesystem{
			Name:        name,
			Root:        r.str("IRI_FILESYSTEM_"+name+"_ROOT", ""),
			LogicalName: strings.ToLower(r.str("IRI_FILESYSTEM_"+name+"_LOGICAL_NAME", strings.ToLower(name))),
			Description: r.str("IRI_FILESYSTEM_"+name+"_DESCRIPTION", ""),
			ID:          ResourceID(c.Facility.ShortName, KindFilesystem, name),
		}
		knob := "IRI_FILESYSTEM_" + name + "_ROOT"
		switch {
		case fs.Root == "":
			r.errf(knob, "is required")
		case !filepath.IsAbs(fs.Root):
			r.errf(knob, "%q is not an absolute path", fs.Root)
		default:
			fs.Root = filepath.Clean(fs.Root)
			if fs.Root == "/" {
				r.errf(knob, "a filesystem root of / is refused: it cannot confine anything")
			} else if other, dup := roots[fs.Root]; dup {
				r.errf(knob, "root %s is already used by filesystem %s", fs.Root, other)
			} else {
				roots[fs.Root] = name
				c.Warnings = append(c.Warnings, confinementWarnings(name, fs.Root)...)
			}
		}
		if !contains(logicalNames, fs.LogicalName) {
			r.errf("IRI_FILESYSTEM_"+name+"_LOGICAL_NAME", "%q is not an IRI logical name (%s)", fs.LogicalName, strings.Join(logicalNames, ", "))
		}
		c.Filesystems = append(c.Filesystems, fs)
	}

	// Authentication.
	for _, name := range r.names("IRI_AUTH_PROVIDERS") {
		ap := AuthProvider{Name: name}
		ap.Type = AuthType(strings.ToLower(r.str(ap.Knob("TYPE"), "")))
		ap.Audience = r.str(ap.Knob("AUDIENCE"), "")
		ap.ProjectMap = r.str(ap.Knob("PROJECT_MAP"), "")
		ap.Issuer = r.str(ap.Knob("ISSUER"), "")
		ap.Mapfile = r.str(ap.Knob("MAPFILE"), "")
		if ap.Type == AuthAmscKeycard || ap.Type == AuthOIDC {
			r.required(ap.Knob("ISSUER"), ap.Issuer)
			if ap.Issuer != "" {
				r.httpURL(ap.Knob("ISSUER"), ap.Issuer)
			}
			r.required(ap.Knob("AUDIENCE"), ap.Audience)
		}
		switch ap.Type {
		case AuthAmscKeycard:
			r.required(ap.Knob("PROJECT_MAP"), ap.ProjectMap)
		case AuthOIDC:
			r.required(ap.Knob("MAPFILE"), ap.Mapfile)
		case "":
			r.errf(ap.Knob("TYPE"), "is required (amsc_keycard or oidc)")
		default:
			r.errf(ap.Knob("TYPE"), "must be amsc_keycard or oidc, not %q", ap.Type)
		}
		c.AuthProviders = append(c.AuthProviders, ap)
	}
	if len(c.AuthProviders) == 0 {
		c.Warnings = append(c.Warnings, "IRI_AUTH_PROVIDERS is empty: every operation that needs a token answers 401")
	}

	// Accounting.
	c.AccountSource = strings.ToLower(r.str("IRI_ACCOUNT_SOURCE", AccountNone))
	if !contains([]string{AccountHTCondor, AccountSlurm, AccountNone}, c.AccountSource) {
		r.errf("IRI_ACCOUNT_SOURCE", "must be htcondor, slurm or none, not %q", c.AccountSource)
	}
	c.AccountAttribute = r.str("IRI_ACCOUNT_ATTRIBUTE", "ProjectName")

	c.HTCondorDBAddress = r.str("IRI_HTCONDORDB_ADDRESS", "")

	window := r.str("IRI_IDEMPOTENCY_HISTORY_WINDOW", "86400")
	if secs, err := strconv.ParseInt(window, 10, 64); err != nil || secs <= 0 {
		r.errf("IRI_IDEMPOTENCY_HISTORY_WINDOW", "must be a positive number of seconds, not %q", window)
	} else {
		c.IdempotencyHistoryWindow = time.Duration(secs) * time.Second
	}

	c.StateDir = r.str("IRI_STATE_DIR", "/var/lib/htcondor-iri")
	if !filepath.IsAbs(c.StateDir) {
		r.errf("IRI_STATE_DIR", "%q is not an absolute path", c.StateDir)
	}

	c.ServiceUser = r.str("IRI_SERVICE_USER", "")
	c.Jobs = r.jobs()
	c.Issuer = readIssuer(&r, c)

	if len(r.errs) > 0 {
		return nil, &Error{Problems: r.errs}
	}
	return c, nil
}

// Error lists every problem found in the configuration.
type Error struct {
	Problems []string
}

func (e *Error) Error() string {
	if len(e.Problems) == 1 {
		return "invalid configuration: " + e.Problems[0]
	}
	return "invalid configuration:\n  " + strings.Join(e.Problems, "\n  ")
}

// reader reads knobs and collects problems.
type reader struct {
	p    Params
	errs []string
}

func (r *reader) str(name, def string) string {
	if r.p == nil {
		return def
	}
	v, ok := r.p.Get(name)
	v = strings.TrimSpace(v)
	if !ok || v == "" {
		return def
	}
	return v
}

func (r *reader) errf(knob, format string, args ...any) {
	r.errs = append(r.errs, knob+": "+fmt.Sprintf(format, args...))
}

func (r *reader) required(knob, v string) {
	if v == "" {
		r.errf(knob, "is required")
	}
}

func (r *reader) httpURL(knob, v string) {
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		r.errf(knob, "%q is not an absolute http or https URL", v)
	}
}

// names reads an HTCondor list knob (commas and/or white space) of names
// that later appear inside other knob names.
func (r *reader) names(knob string) []string {
	raw := r.str(knob, "")
	if raw == "" {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, n := range strings.FieldsFunc(raw, func(c rune) bool { return c == ',' || c == ' ' || c == '\t' }) {
		if !nameRE.MatchString(n) {
			r.errf(knob, "entry %q may contain only letters, digits and _", n)
			continue
		}
		if seen[strings.ToLower(n)] {
			r.errf(knob, "entry %q is listed twice (names are compared without case)", n)
			continue
		}
		seen[strings.ToLower(n)] = true
		out = append(out, n)
	}
	return out
}

func splitLocation(loc string) (locality, state, country string) {
	parts := strings.Split(loc, ",")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	switch {
	case loc == "":
	case len(parts) == 1:
		locality = parts[0]
	case len(parts) == 2:
		locality, state = parts[0], parts[1]
	default:
		locality, state, country = strings.Join(parts[:len(parts)-2], ", "), parts[len(parts)-2], parts[len(parts)-1]
	}
	return locality, state, country
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// Resources lists every configured resource, compute first, with its id.
func (c *Config) Resources() []ResourceSummary {
	var out []ResourceSummary
	for _, cr := range c.Compute {
		out = append(out, ResourceSummary{Kind: KindCompute, Name: cr.Name, ID: cr.ID})
	}
	for _, fs := range c.Filesystems {
		out = append(out, ResourceSummary{Kind: KindFilesystem, Name: fs.Name, ID: fs.ID, Detail: fs.Root})
	}
	return out
}

// ResourceSummary is one line of `htcondor-iri config check`.
type ResourceSummary struct {
	Kind   string
	Name   string
	ID     string
	Detail string
}
