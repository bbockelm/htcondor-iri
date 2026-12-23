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
	"math"
	"net/netip"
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
	// AuthHTCondorAPI logs browsers in through htcondor-api; it
	// authenticates no bearer token.
	AuthHTCondorAPI AuthType = "htcondor_api"
)

// Account sources.
const (
	AccountHTCondor = "htcondor"
	AccountSlurm    = "slurm"
	AccountNone     = "none"
)

// Status stores.
const (
	StatusStoreHTCondorDB = "htcondordb"
	StatusStoreMemory     = "memory"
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
	ID        string // the facility's id (IDs)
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
	// UserPath (IRI_FILESYSTEM_<name>_USER_PATH) is the storage location a
	// user is given on this filesystem, an absolute path under Root in
	// which %u stands for the local user name. Default: <Root>/%u for the
	// home logical name, Root itself otherwise.
	UserPath string
	// Type (IRI_FILESYSTEM_<name>_TYPE) labels the underlying filesystem
	// (e.g. nfs, lustre) in storage locations; optional.
	Type string
	// PurgeDays (IRI_FILESYSTEM_<name>_PURGE_DAYS) is the days of
	// inactivity after which files are purged; 0 means no purge policy.
	PurgeDays int
}

// AuthProvider is one IRI_AUTH_PROVIDERS entry. Knobs beyond the ones
// parsed here are read through Config.Param with Knob.
type AuthProvider struct {
	Name       string
	Type       AuthType // IRI_AUTH_<name>_TYPE
	Audience   string   // IRI_AUTH_<name>_AUDIENCE (required)
	ProjectMap string   // IRI_AUTH_<name>_PROJECT_MAP (amsc_keycard: this or MappingURL)
	Issuer     string   // IRI_AUTH_<name>_ISSUER (required)
	Mapfile    string   // IRI_AUTH_<name>_MAPFILE (oidc: this or MappingURL)
	MappingURL string   // IRI_AUTH_<name>_MAPPING_URL
	// Links (IRI_AUTH_<name>_LINKS, default false) maps the provider's
	// tokens through the identities users linked, and lets users link
	// identities of its issuer.
	Links bool
}

// Knob returns the name of the provider's knob with the given suffix,
// e.g. Knob("JWKS_URL") is IRI_AUTH_<name>_JWKS_URL.
func (a AuthProvider) Knob(suffix string) string {
	return "IRI_AUTH_" + a.Name + "_" + suffix
}

// Config is the validated deployment configuration.
type Config struct {
	Backend  Backend  // IRI_BACKEND, default AP
	Topology Topology // IRI_TOPOLOGY, default COLOCATED
	// UserCredentials (IRI_USER_CREDENTIALS) is how a REMOTE server acts
	// as a user toward the schedd: UserCredentialsIssuer (default, its own
	// SciTokens issuer) or UserCredentialsHTCondorAPI (the grant each user
	// gives at web login through htcondor-api). Always issuer co-located.
	UserCredentials string
	ScheddName      string // IRI_SCHEDD_NAME
	ScheddAddress   string // IRI_SCHEDD_ADDRESS
	Listen          string // IRI_LISTEN, default :8443
	// PublicURL (IRI_PUBLIC_URL) is the URL clients reach the server at,
	// without the /api/v2 suffix. Empty: derive it from each request.
	PublicURL string
	// TrustedProxies (IRI_TRUSTED_PROXIES) are the addresses and networks
	// whose X-Forwarded-Host, -Proto and -Prefix headers name the URL a
	// request reached when PublicURL is empty, and whose X-Forwarded-For
	// names the client the rate limits count. Empty: none.
	TrustedProxies []netip.Prefix
	// TLSCertFile and TLSKeyFile are the key pair the listener serves
	// HTTPS with: the first readable pair of IRI_TLS_CERTIFICATE_FILE and
	// IRI_TLS_KEY_FILE, which default to the host's HTCondor certificate
	// (AUTH_SSL_SERVER_CERTFILE, AUTH_SSL_SERVER_KEYFILE). Empty: plain
	// HTTP.
	TLSCertFile string
	TLSKeyFile  string
	// TLSSource names the knobs the pair came from, for messages.
	TLSSource string
	// TLSProblem is set when pairs are named but none is readable; the
	// server then refuses to listen (TLSError).
	TLSProblem string
	// HTTP bounds the requests the listener accepts (IRI_MAX_REQUEST_BYTES,
	// IRI_HTTP_*_TIMEOUT).
	HTTP HTTP
	// Limits are the rate limits (IRI_RATE_LIMIT_*).
	Limits Limits

	Facility    Facility
	Site        Site
	Compute     []ComputeResource
	Filesystems []Filesystem

	AuthProviders []AuthProvider

	AccountSource    string // IRI_ACCOUNT_SOURCE: htcondor, slurm or none (default)
	AccountAttribute string // IRI_ACCOUNT_ATTRIBUTE, default ProjectName
	// AccountProjectMap (IRI_ACCOUNT_PROJECT_MAP) is a file in the format
	// of HTCondor's CLASSAD_USER_MAPFILE_<name> listing the projects each
	// local user belongs to (`* alice ProjA,ProjB`). With
	// IRI_ACCOUNT_SOURCE = htcondor, a user's projects are these and the
	// one their token names; unset, only the token's.
	AccountProjectMap string
	// AccountCoresPerNode (IRI_ACCOUNT_CORES_PER_NODE) converts core-hours
	// to node-hours. 0 (the default) counts each job as one node.
	AccountCoresPerNode int
	// AccountAllocations (IRI_ACCOUNT_ALLOCATIONS, "project:node-hours"
	// entries) are imported into the iri_allocations table at start, for
	// each project that never had an imported allocation.
	// AccountDefaultAllocation (IRI_ACCOUNT_DEFAULT_ALLOCATION) is given
	// to a project that never had an allocation when it is first read;
	// 0 (the default) gives none.
	AccountAllocations       map[string]float64
	AccountDefaultAllocation float64
	// AccountHistoryLimit (IRI_ACCOUNT_HISTORY_LIMIT) caps the queue and
	// history records one read of a user's projects takes. Default 100000.
	AccountHistoryLimit int
	// Allocations configures allocation tracking and enforcement.
	Allocations Allocations

	// ServiceUser (IRI_SERVICE_USER) is the server's own local account:
	// the effective account of a server started as root, which keeps root
	// only as its saved id, as HTCondor's daemons do; and the identity it
	// uses toward htcondordb, which owns the iri_* tables. Default condor
	// co-located, htcondor-iri off-host.
	ServiceUser string
	// DropPrivileges (IRI_DROP_PRIVILEGES, default true): a server started
	// as root runs as ServiceUser, raising itself to root only to read
	// root's files. false keeps root.
	DropPrivileges bool
	// StatusStore (IRI_STATUS_STORE) keeps incidents and events: htcondordb
	// (the default) or memory (lost on restart; for development).
	StatusStore string

	// PelicanFederation (IRI_PELICAN_FEDERATION_URL), when set, is
	// advertised as a service:dtn resource, with the id PelicanID.
	PelicanFederation string
	PelicanID         string

	// IDs are the ids of the facility, the site and every resource, also
	// set in their ID fields: each an IRI_*_ID override or, after
	// ResolveIDs, the one ids.json in StateDir keeps for it.
	IDs []IDEntry

	HTCondorDBAddress string // IRI_HTCONDORDB_ADDRESS; empty: locate through the collector

	IdempotencyHistoryWindow time.Duration // IRI_IDEMPOTENCY_HISTORY_WINDOW (seconds), default 1 day

	// StateDir (IRI_STATE_DIR) holds the ids (ids.json), the off-host
	// issuer's keystore and the web interface's sessions. Default $(SPOOL)/iri co-located,
	// /var/lib/htcondor-iri off-host.
	StateDir string

	// LogFile (IRI_LOG) is the file serve appends its log to. Co-located,
	// where condor_master starts the server with standard error on
	// /dev/null, it defaults to $(LOG)/IriLog; off-host, to nothing.
	// Empty: standard error.
	LogFile string

	// CommandListen (IRI_COMMAND_LISTEN, default 127.0.0.1:0) is where the
	// DaemonCore command socket binds when it is neither inherited from
	// condor_master nor registered with a shared port server.
	CommandListen string
	// Advertise (IRI_ADVERTISE, default true) sends the server's daemon ad
	// to the collectors in COLLECTOR_HOST.
	Advertise bool

	// CE holds the CE-mode knobs (IRI_CE_*).
	CE CEConfig

	// Jobs holds the compute knobs that are not per resource.
	Jobs JobsConfig

	// Tasks configures filesystem task jobs (IRI_TASK_*).
	Tasks Tasks

	// Issuer is the off-host SciTokens issuer (IRI_ISSUER_*); validated
	// only in the REMOTE topology.
	Issuer Issuer

	// TestTokens (IRI_TEST_TOKENS, default false) lets a peer with
	// ADMINISTRATOR authorization install temporary verification keys
	// for `htcondor-iri test-token`.
	TestTokens bool
	// TestTokensLocalOnly (IRI_TEST_TOKENS_LOCAL_ONLY, default true)
	// requires that peer to be on this host: FS authentication or a
	// loopback address.
	TestTokensLocalOnly bool
	// Web configures the browser interface (IRI_WEB_*).
	Web Web
	// Admins (IRI_ADMINS) are the local accounts allowed the admin
	// operations: the API's under /api/v2/x-htcondor/admin, with any
	// accepted token, and the web interface's admin pages.
	Admins []string
	// Metrics configures the Prometheus metrics (IRI_METRICS_*).
	Metrics Metrics
	// Links configures identity linking (IRI_LINK_*).
	Links Links
	// Directory is the account directory and the suspension check
	// (IRI_ACCOUNT_DIRECTORY*).
	Directory Directory
	// SCIM serves the identities extension to provisioning clients
	// (IRI_SCIM_*).
	SCIM SCIM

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

var (
	nameRE = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
	attrRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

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
	c.UserCredentials = r.userCredentials(c)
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
	c.TrustedProxies = r.prefixes("IRI_TRUSTED_PROXIES")
	r.readTLS(c)
	c.HTTP = r.http()
	c.Limits = r.limits()

	// Facility and site.
	c.Facility.Name = r.str("IRI_FACILITY_NAME", "")
	if c.Facility.Name == "" {
		r.errf("IRI_FACILITY_NAME", "is required")
	}
	c.Facility.ShortName = r.str("IRI_FACILITY_SHORT_NAME", "")
	switch {
	case c.Facility.ShortName == "":
		r.errf("IRI_FACILITY_SHORT_NAME", "is required")
	case !nameRE.MatchString(c.Facility.ShortName):
		r.errf("IRI_FACILITY_SHORT_NAME", "%q may contain only letters, digits and _", c.Facility.ShortName)
	}
	c.Facility.URL = r.str("IRI_FACILITY_URL", "")
	if c.Facility.URL != "" {
		r.httpURL("IRI_FACILITY_URL", c.Facility.URL)
	}

	c.Site.Name = r.str("IRI_SITE_NAME", c.Facility.Name)
	c.Site.Location = r.str("IRI_SITE_LOCATION", "")
	c.Site.Locality, c.Site.StateOrProvince, c.Site.Country = splitLocation(c.Site.Location)

	// Compute resources.
	for _, name := range r.names("IRI_COMPUTE_RESOURCES") {
		cr := ComputeResource{
			Name:        name,
			Description: r.str("IRI_COMPUTE_"+name+"_DESCRIPTION", ""),
			Queue:       r.str("IRI_COMPUTE_"+name+"_QUEUE", ""),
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
		fs.Type = r.str("IRI_FILESYSTEM_"+name+"_TYPE", "")
		fs.PurgeDays = r.nonNegInt("IRI_FILESYSTEM_"+name+"_PURGE_DAYS", 0)
		fs.UserPath = r.userPath("IRI_FILESYSTEM_"+name+"_USER_PATH", fs)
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
		ap.MappingURL = r.str(ap.Knob("MAPPING_URL"), "")
		ap.Links = r.boolean(ap.Knob("LINKS"), false)
		if ap.Type == AuthAmscKeycard || ap.Type == AuthOIDC || ap.Type == AuthHTCondorAPI {
			r.required(ap.Knob("ISSUER"), ap.Issuer)
			if ap.Issuer != "" {
				r.httpURL(ap.Knob("ISSUER"), ap.Issuer)
			}
		}
		if ap.Type == AuthAmscKeycard || ap.Type == AuthOIDC {
			r.required(ap.Knob("AUDIENCE"), ap.Audience)
		}
		switch ap.Type {
		case AuthAmscKeycard:
			if ap.ProjectMap == "" && ap.MappingURL == "" && !ap.Links {
				r.errf(ap.Knob("PROJECT_MAP"), "is required unless %s or %s is set", ap.Knob("MAPPING_URL"), ap.Knob("LINKS"))
			}
		case AuthOIDC:
			if ap.Mapfile == "" && ap.MappingURL == "" && !ap.Links {
				r.errf(ap.Knob("MAPFILE"), "is required unless %s or %s is set", ap.Knob("MAPPING_URL"), ap.Knob("LINKS"))
			}
		case AuthHTCondorAPI:
			// A login provider: it maps no bearer token.
			for _, k := range []string{"AUDIENCE", "MAPFILE", "MAPPING_URL", "PROJECT_MAP", "LINKS"} {
				if v, _ := r.raw(ap.Knob(k)); v != "" {
					r.errf(ap.Knob(k), "is not used by an htcondor_api provider, which logs browsers in and maps no bearer token")
				}
			}
			if v := r.str(ap.Knob("WHOAMI_URL"), ""); v != "" {
				r.httpURL(ap.Knob("WHOAMI_URL"), v)
			}
		case "":
			r.errf(ap.Knob("TYPE"), "is required (amsc_keycard, oidc or htcondor_api)")
		default:
			r.errf(ap.Knob("TYPE"), "must be amsc_keycard, oidc or htcondor_api, not %q", ap.Type)
		}
		if ap.Links {
			r.linkKnobs(ap)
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
	if !attrRE.MatchString(c.AccountAttribute) {
		r.errf("IRI_ACCOUNT_ATTRIBUTE", "%q is not a ClassAd attribute name", c.AccountAttribute)
	}
	c.AccountProjectMap = r.str("IRI_ACCOUNT_PROJECT_MAP", "")
	switch {
	case c.AccountProjectMap != "" && !filepath.IsAbs(c.AccountProjectMap):
		r.errf("IRI_ACCOUNT_PROJECT_MAP", "%q is not an absolute path", c.AccountProjectMap)
	case c.AccountProjectMap != "" && c.AccountSource != AccountHTCondor:
		c.Warnings = append(c.Warnings, "IRI_ACCOUNT_PROJECT_MAP is read only with IRI_ACCOUNT_SOURCE = htcondor: a caller's only project is the one their token names")
	case c.AccountProjectMap == "" && c.AccountSource == AccountHTCondor:
		c.Warnings = append(c.Warnings, "IRI_ACCOUNT_PROJECT_MAP is not set: a caller's only project is the one their token names")
	}
	c.AccountCoresPerNode = r.nonNegInt("IRI_ACCOUNT_CORES_PER_NODE", 0)
	c.AccountDefaultAllocation = r.nonNegFloat("IRI_ACCOUNT_DEFAULT_ALLOCATION")
	c.AccountAllocations = r.allocations("IRI_ACCOUNT_ALLOCATIONS")
	c.AccountHistoryLimit = r.nonNegInt("IRI_ACCOUNT_HISTORY_LIMIT", 100000)
	if c.AccountHistoryLimit == 0 {
		r.errf("IRI_ACCOUNT_HISTORY_LIMIT", "must be positive")
	}
	c.Allocations = r.allocationConfig()
	if len(c.AccountAllocations) > 0 && c.AccountSource == AccountHTCondor {
		c.Warnings = append(c.Warnings, "IRI_ACCOUNT_ALLOCATIONS is imported into the iri_allocations table at start, for projects that never had an imported allocation, and is not read after that: manage allocations with `htcondor-iri allocation` and remove the knob")
	}

	serviceUser := "htcondor-iri"
	if c.Topology == TopologyColocated {
		serviceUser = "condor"
	}
	c.ServiceUser = r.str("IRI_SERVICE_USER", serviceUser)
	c.DropPrivileges = r.boolean("IRI_DROP_PRIVILEGES", true)
	c.TestTokens = r.boolean("IRI_TEST_TOKENS", false)
	c.TestTokensLocalOnly = r.boolean("IRI_TEST_TOKENS_LOCAL_ONLY", true)
	c.StatusStore = strings.ToLower(r.str("IRI_STATUS_STORE", StatusStoreHTCondorDB))
	if c.StatusStore != StatusStoreHTCondorDB && c.StatusStore != StatusStoreMemory {
		r.errf("IRI_STATUS_STORE", "must be htcondordb or memory, not %q", c.StatusStore)
	}
	c.PelicanFederation = strings.TrimRight(r.str("IRI_PELICAN_FEDERATION_URL", ""), "/")
	if c.PelicanFederation != "" {
		u, err := url.Parse(c.PelicanFederation)
		if err != nil || (u.Scheme != "pelican" && u.Scheme != "osdf" && u.Scheme != "https") || u.Host == "" {
			r.errf("IRI_PELICAN_FEDERATION_URL", "%q is not a pelican://, osdf:// or https:// federation URL", c.PelicanFederation)
		}
	}

	c.HTCondorDBAddress = r.str("IRI_HTCONDORDB_ADDRESS", "")

	window := r.str("IRI_IDEMPOTENCY_HISTORY_WINDOW", "86400")
	if secs, err := strconv.ParseInt(window, 10, 64); err != nil || secs <= 0 {
		r.errf("IRI_IDEMPOTENCY_HISTORY_WINDOW", "must be a positive number of seconds, not %q", window)
	} else {
		c.IdempotencyHistoryWindow = time.Duration(secs) * time.Second
	}

	stateDir := "/var/lib/htcondor-iri"
	if spool, _ := r.raw("SPOOL"); c.Topology == TopologyColocated && spool != "" {
		stateDir = filepath.Join(spool, "iri")
	}
	c.StateDir = r.str("IRI_STATE_DIR", stateDir)
	if !filepath.IsAbs(c.StateDir) {
		r.errf("IRI_STATE_DIR", "%q is not an absolute path", c.StateDir)
	}
	c.CommandListen = r.str("IRI_COMMAND_LISTEN", "127.0.0.1:0")
	c.Advertise = r.boolean("IRI_ADVERTISE", true)
	c.LogFile = r.logFile(c.Topology)
	if c.LogFile != "" && !filepath.IsAbs(c.LogFile) {
		r.errf("IRI_LOG", "%q is not an absolute path", c.LogFile)
	}

	c.CE = r.ce()
	c.Jobs = r.jobs()
	c.Tasks = r.tasks()
	c.Issuer = readIssuer(&r, c)
	c.Web = r.web(c)
	c.Admins = r.admins(c)
	c.Links = r.links()
	c.Directory = r.directory(c)
	c.SCIM = r.scim()
	r.checkGrantMode(c)
	c.Metrics = r.metrics()
	r.readIDs(c)

	if len(r.errs) > 0 {
		return nil, &Error{Problems: r.errs}
	}
	return c, nil
}

// logFile reads IRI_LOG. Unset, a co-located server logs to
// $(LOG)/IriLog, beside the other daemons' logs; set to nothing, to
// standard error.
func (r *reader) logFile(t Topology) string {
	if v, ok := r.raw("IRI_LOG"); ok {
		return v
	}
	if log, _ := r.raw("LOG"); t == TopologyColocated && log != "" {
		return filepath.Join(log, "IriLog")
	}
	return ""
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

func (r *reader) nonNegInt(knob string, def int) int {
	raw := r.str(knob, "")
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		r.errf(knob, "must be a non-negative integer, not %q", raw)
		return def
	}
	return n
}

func (r *reader) nonNegFloat(knob string) float64 {
	raw := r.str(knob, "")
	if raw == "" {
		return 0
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || f < 0 || math.IsInf(f, 0) || math.IsNaN(f) {
		r.errf(knob, "must be a non-negative number, not %q", raw)
		return 0
	}
	return f
}

// allocations reads "project:node-hours" entries separated by commas or
// white space. Project names are compared exactly, as job attribute
// values are.
func (r *reader) allocations(knob string) map[string]float64 {
	raw := r.str(knob, "")
	if raw == "" {
		return nil
	}
	out := map[string]float64{}
	for _, e := range strings.FieldsFunc(raw, func(c rune) bool { return c == ',' || c == ' ' || c == '\t' }) {
		i := strings.LastIndex(e, ":")
		if i <= 0 {
			r.errf(knob, "entry %q is not project:node-hours", e)
			continue
		}
		f, err := strconv.ParseFloat(e[i+1:], 64)
		if err != nil || f < 0 || math.IsInf(f, 0) || math.IsNaN(f) {
			r.errf(knob, "entry %q: %q is not a non-negative number of node-hours", e, e[i+1:])
			continue
		}
		if _, dup := out[e[:i]]; dup {
			r.errf(knob, "project %q is listed twice", e[:i])
			continue
		}
		out[e[:i]] = f
	}
	return out
}

// userPath reads a filesystem's USER_PATH knob: an absolute path under
// the root, %u standing for the user.
func (r *reader) userPath(knob string, fs Filesystem) string {
	def := fs.Root
	if fs.LogicalName == "home" && fs.Root != "" {
		def = filepath.Join(fs.Root, "%u")
	}
	p := r.str(knob, def)
	if p == def || fs.Root == "" {
		return p
	}
	clean := filepath.Clean(p)
	if !filepath.IsAbs(clean) {
		r.errf(knob, "%q is not an absolute path", p)
		return def
	}
	if clean != fs.Root && !strings.HasPrefix(clean, fs.Root+"/") {
		r.errf(knob, "%q is not under the filesystem root %s", p, fs.Root)
		return def
	}
	if strings.Contains(strings.ReplaceAll(clean, "%u", ""), "%") {
		r.errf(knob, "%q: %%u is the only substitution", p)
		return def
	}
	return clean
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
	if c.PelicanFederation != "" {
		out = append(out, ResourceSummary{Kind: KindService, Name: PelicanResourceName, ID: c.PelicanResourceID(), Detail: c.PelicanFederation})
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

// DeprecatedKnobs are IRI_* knobs htcondor-iri no longer reads, each with
// what to set instead. `htcondor-iri self-test` warns about any that are
// still set.
var DeprecatedKnobs = map[string]string{}
