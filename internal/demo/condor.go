//go:build linux || darwin

package demo

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/template"
)

// binaries are the programs the demo runs.
type binaries struct {
	Master     string // condor_master
	SBin       string // its directory: the daemons
	Bin        string // the tools (condor_q, condor_submit)
	Libexec    string // helpers, file transfer plugins; may be empty
	Lib        string // may be empty
	HTCondorDB string
	Self       string // htcondor-iri
}

// daemons the demo needs beside condor_master, all in SBIN.
var daemons = []string{"condor_collector", "condor_negotiator", "condor_schedd", "condor_startd", "condor_shadow", "condor_starter"}

// findBinaries locates HTCondor through PATH, htcondordb through
// htcondordbFlag, PATH or the directory of self, and checks each.
func findBinaries(self, htcondordbFlag string) (binaries, error) {
	b := binaries{Self: self}
	master, err := exec.LookPath("condor_master")
	if err != nil {
		return b, errors.New("condor_master is not on PATH: put HTCondor's sbin and bin directories on PATH (for a build tree, <build>/release_dir/sbin and <build>/release_dir/bin)")
	}
	if b.Master, err = filepath.Abs(master); err != nil {
		return b, err
	}
	b.SBin = filepath.Dir(b.Master)
	for _, d := range daemons {
		if !isExecutable(filepath.Join(b.SBin, d)) {
			return b, fmt.Errorf("%s is not beside condor_master in %s", d, b.SBin)
		}
	}
	prefix := filepath.Dir(b.SBin)
	if q, err := exec.LookPath("condor_submit"); err == nil {
		b.Bin, _ = filepath.Abs(filepath.Dir(q))
	} else if isExecutable(filepath.Join(prefix, "bin", "condor_submit")) {
		b.Bin = filepath.Join(prefix, "bin")
	} else {
		return b, errors.New("condor_submit is not on PATH: put HTCondor's bin directory on PATH")
	}
	for _, d := range []string{filepath.Join(prefix, "libexec", "condor"), filepath.Join(prefix, "libexec")} {
		if isExecutable(filepath.Join(d, "condor_urlfetch")) || isExecutable(filepath.Join(d, "condor_shared_port")) {
			b.Libexec = d
			break
		}
	}
	for _, d := range []string{filepath.Join(prefix, "lib", "condor"), filepath.Join(prefix, "lib")} {
		if st, err := os.Stat(d); err == nil && st.IsDir() {
			b.Lib = d
			break
		}
	}

	switch {
	case htcondordbFlag != "":
		b.HTCondorDB = htcondordbFlag
	default:
		if p, err := exec.LookPath("htcondordb"); err == nil {
			b.HTCondorDB = p
		} else if p := filepath.Join(filepath.Dir(self), "htcondordb"); isExecutable(p) {
			b.HTCondorDB = p
		}
	}
	if b.HTCondorDB == "" {
		return b, errors.New("htcondordb is not on PATH or beside htcondor-iri: run `make htcondordb` (it downloads the htcondordb release test/deps pins to bin/htcondordb) or pass -htcondordb")
	}
	if b.HTCondorDB, err = filepath.Abs(b.HTCondorDB); err != nil {
		return b, err
	}
	if !isExecutable(b.HTCondorDB) {
		return b, fmt.Errorf("htcondordb %s is not an executable file", b.HTCondorDB)
	}
	return b, nil
}

func isExecutable(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0o111 != 0
}

// configParams fill the configuration template.
type configParams struct {
	Dir           string
	Bin           binaries
	OSUser        string
	CollectorPort int
	IRIPort       int
	PublicURL     string
	Issuer        string
	Users         []string
	Admin         string
	WebClientID   string
	// Extra is appended at the end (Options.Config).
	Extra string
}

// configTemplate is the demo's whole HTCondor configuration. No other
// file is read except the overrides in config.d, read last.
var configTemplate = template.Must(template.New("condor_config").Parse(`# The HTCondor configuration of htcondor-iri demo, written at every start.
# Edits to this file are lost; files in {{.Dir}}/config.d are read last
# and win.

# --- this file alone ---
USER_CONFIG_FILE =
LOCAL_CONFIG_FILE =
LOCAL_CONFIG_DIR = $(LOCAL_DIR)/config.d

# --- where things are ---
LOCAL_DIR = {{.Dir}}
SBIN = {{.Bin.SBin}}
BIN = {{.Bin.Bin}}
{{if .Bin.Libexec}}LIBEXEC = {{.Bin.Libexec}}
{{end}}{{if .Bin.Lib}}LIB = {{.Bin.Lib}}
{{end}}LOG = $(LOCAL_DIR)/log
SPOOL = $(LOCAL_DIR)/spool
EXECUTE = $(LOCAL_DIR)/execute
LOCK = $(LOCAL_DIR)/lock
RUN = $(LOCAL_DIR)/run

# --- one machine, loopback only ---
CONDOR_HOST = 127.0.0.1
COLLECTOR_HOST = 127.0.0.1:{{.CollectorPort}}
NETWORK_INTERFACE = 127.0.0.1
BIND_ALL_INTERFACES = false
USE_SHARED_PORT = false
DAEMON_LIST = MASTER COLLECTOR NEGOTIATOR SCHEDD STARTD HTCONDORDB IRI
DC_DAEMON_LIST = +HTCONDORDB, IRI
COLLECTOR_NAME = htcondor-iri demo
SCHEDD_NAME = iri-demo

UID_DOMAIN = iri-demo
TRUST_DOMAIN = $(UID_DOMAIN)
FILESYSTEM_DOMAIN = $(UID_DOMAIN)

# --- security: the shipped methods (FS first), authorization as
# security:recommended for a pool run by {{.OSUser}} ---
SEC_PASSWORD_DIRECTORY = $(LOCAL_DIR)/passwords.d
SEC_TOKEN_DIRECTORY = $(LOCAL_DIR)/tokens.d
SEC_DEFAULT_AUTHENTICATION = REQUIRED
SEC_DEFAULT_ENCRYPTION = REQUIRED
SEC_DEFAULT_INTEGRITY = REQUIRED
SEC_READ_AUTHENTICATION = OPTIONAL
SEC_CLIENT_AUTHENTICATION = OPTIONAL
ALLOW_ADMINISTRATOR = {{.OSUser}}@* condor@password
ALLOW_DAEMON = {{.OSUser}}@* condor@password
ALLOW_NEGOTIATOR = {{.OSUser}}@* condor@password
ALLOW_WRITE = *
ALLOW_READ = *
QUEUE_SUPER_USERS = {{.OSUser}}

# --- a small, quick pool: two partitionable slots ---
NUM_CPUS = 4
MEMORY = 4096
NUM_SLOTS_TYPE_1 = 2
SLOT_TYPE_1 = cpus=50%, memory=50%, disk=50%
SLOT_TYPE_1_PARTITIONABLE = true
RUNBENCHMARKS = false
START = true
SUSPEND = false
PREEMPT = false
KILL = false
SCHEDD_INTERVAL = 5
NEGOTIATOR_INTERVAL = 2
NEGOTIATOR_MIN_INTERVAL = 1
NEGOTIATOR_CYCLE_DELAY = 2
STARTER_UPDATE_INTERVAL = 5
SHADOW_QUEUE_UPDATE_INTERVAL = 10
UPDATE_INTERVAL = 5
SCHEDD_JOB_QUEUE_LOG_FLUSH_DELAY = 1
# Daemons whose master is gone stop within seconds.
PARENT_CHECK_INTERVAL = 5
SHUTDOWN_GRACEFUL_TIMEOUT = 20
SHUTDOWN_FAST_TIMEOUT = 15

# --- htcondordb, in ScheddSync mode ---
HTCONDORDB = {{.Bin.HTCondorDB}}
HTCONDORDB_ARGS = -listen 127.0.0.1:0
HTCONDORDB_SYNC_SCHEDD = true
VALID_SPOOL_FILES = $(VALID_SPOOL_FILES) htcondordb sessions_*
HTCONDORDB_TABLE_IRI_INCIDENTS_OWNER = condor@$(UID_DOMAIN)
HTCONDORDB_TABLE_IRI_EVENTS_OWNER = condor@$(UID_DOMAIN)
HTCONDORDB_TABLE_IRI_SERVICE_OWNER = condor@$(UID_DOMAIN)
HTCONDORDB_TABLE_IRI_ALLOCATIONS_OWNER = condor@$(UID_DOMAIN)
HTCONDORDB_TABLE_IRI_ALLOCATION_CHANGES_OWNER = condor@$(UID_DOMAIN)
HTCONDORDB_TABLE_IRI_USAGE_LEDGER_OWNER = condor@$(UID_DOMAIN)
HTCONDORDB_TABLE_IRI_USAGE_RUNNING_OWNER = condor@$(UID_DOMAIN)
HTCONDORDB_TABLE_IRI_METRICS_OWNER = condor@$(UID_DOMAIN)
HTCONDORDB_TABLE_IRI_IDENTITY_LINKS_OWNER = condor@$(UID_DOMAIN)

# --- htcondor-iri, co-located; the demo's front end serves
# {{.PublicURL}} and passes everything but /idp to it ---
IRI = {{.Bin.Self}}
IRI_ARGS = serve
IRI_LOG = $(LOG)/IriLog
# The tools (condor_restart -daemon IRI, htcondor-iri test-token) find the
# server's command socket here.
IRI_ADDRESS_FILE = $(LOG)/.iri_address
IRI_BACKEND = AP
IRI_TOPOLOGY = COLOCATED
IRI_LISTEN = 127.0.0.1:{{.IRIPort}}
# Plain HTTP on loopback behind the demo's front end.
IRI_TLS_CERTIFICATE_FILE =
IRI_TLS_KEY_FILE =
IRI_PUBLIC_URL = {{.PublicURL}}
IRI_DROP_PRIVILEGES = false
IRI_STATE_DIR = $(LOCAL_DIR)/state
IRI_FACILITY_NAME = HTCondor Demo
IRI_FACILITY_SHORT_NAME = demo
IRI_SITE_LOCATION = Madison, WI, United States
IRI_COMPUTE_RESOURCES = pool
IRI_COMPUTE_pool_DESCRIPTION = The demo's personal HTCondor pool
IRI_COMPUTE_pool_QUEUE = default debug
IRI_FILESYSTEMS = home scratch
IRI_FILESYSTEM_home_ROOT = $(LOCAL_DIR)/fs/home
IRI_FILESYSTEM_scratch_ROOT = $(LOCAL_DIR)/fs/scratch
IRI_TASK_EXECUTABLE = {{.Bin.Self}}
IRI_AUTH_PROVIDERS = demo
IRI_AUTH_demo_TYPE = oidc
IRI_AUTH_demo_ISSUER = {{.Issuer}}
IRI_AUTH_demo_AUDIENCE = {{.PublicURL}}
IRI_AUTH_demo_MAPFILE = $(LOCAL_DIR)/idp/users.map
IRI_ACCOUNT_SOURCE = htcondor
IRI_ACCOUNT_PROJECT_MAP = $(LOCAL_DIR)/projects.map
IRI_ACCOUNT_DEFAULT_ALLOCATION = 1000
# Every browser and client reaches the server from 127.0.0.1, through the
# demo's front end: one address for the per-address request limit.
IRI_RATE_LIMIT_CLIENT_RATE = 200
IRI_RATE_LIMIT_CLIENT_BURST = 2000
# The web interface, where the binary has one.
IRI_WEB_ENABLE = true
IRI_WEB_PROVIDER = demo
IRI_WEB_CLIENT_ID = {{.WebClientID}}
IRI_WEB_SCOPES = openid profile email
IRI_ADMINS = {{.Admin}}
{{if .Extra}}
# --- the caller's additions (Options.Config) ---
{{.Extra}}
{{end}}`))

func writeConfig(path string, p configParams) error {
	var sb strings.Builder
	if err := configTemplate.Execute(&sb, p); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(sb.String()), 0o644)
}

// signingKeyMask is the XOR mask HTCondor stores signing keys with.
var signingKeyMask = []byte{0xde, 0xad, 0xbe, 0xef}

// ensureSigningKey writes the pool signing key, POOL, when there is none:
// 64 random printable characters, stored as condor_store_cred would.
func ensureSigningKey(dir string) error {
	path := filepath.Join(dir, "POOL")
	if st, err := os.Stat(path); err == nil && st.Size() > 0 {
		return nil
	}
	raw := make([]byte, 48)
	if _, err := rand.Read(raw); err != nil {
		return err
	}
	key := []byte(base64.StdEncoding.EncodeToString(raw))
	for i := range key {
		key[i] ^= signingKeyMask[i%len(signingKeyMask)]
	}
	return os.WriteFile(path, key, 0o600)
}
