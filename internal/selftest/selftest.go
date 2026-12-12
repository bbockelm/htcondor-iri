package selftest

import (
	"context"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"time"

	"github.com/htcondor/golang-htcondor/webapi/dbmirror"

	"github.com/bbockelm/htcondor-iri/backend/cecompute"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/idguard"
	"github.com/bbockelm/htcondor-iri/store/keystore"
)

// Schedd is the schedd as the self-test sees it, as the server's own
// account.
type Schedd interface {
	// Ping authenticates at READ and returns the identity the schedd
	// mapped the server's credential to.
	Ping(ctx context.Context) (user string, err error)
	// Version returns the schedd's name and CondorVersion from its
	// collector ad.
	Version(ctx context.Context) (name, version string, err error)
	// ConfigVal returns the schedd's own value of a configuration knob.
	ConfigVal(ctx context.Context, name string) (string, bool, error)
}

// Mirror is htcondordb, as the server's own account.
type Mirror interface {
	// Discover returns htcondordb's advertised location and freshness.
	Discover(ctx context.Context) (*dbmirror.Info, error)
	// Open opens and releases one authenticated session.
	Open(ctx context.Context) error
}

// Env is what the checks run against. Nil fields skip the checks that need
// them.
type Env struct {
	// Config is the loaded configuration; nil when it did not load, with
	// ConfigErr saying why.
	Config    *config.Config
	ConfigErr error
	// Keys are the names of every knob in the configuration; nil skips
	// the unknown-knob check.
	Keys []string
	// RawValue returns a knob's unexpanded value; a knob another knob
	// uses as $(NAME) is not flagged as unknown. Nil skips that.
	RawValue func(string) (string, bool)

	// Schedd and Mirror reach HTCondor as the server's account; nil with
	// ConnErr when there is no connection.
	Schedd  Schedd
	Mirror  Mirror
	ConnErr error

	// Routes is the CE's route check (co-located CE).
	Routes cecompute.RouteChecker
	// Collector locates a schedd in another pool (a CE's HTCondor route):
	// it returns nil when the pool's collector lists the schedd.
	Collector func(ctx context.Context, pool, schedd string) error

	// Run runs a command on this host and returns its combined output.
	Run func(ctx context.Context, name string, args ...string) ([]byte, error)
	// LookPath finds a command on PATH.
	LookPath func(string) (string, error)
	Stat     func(string) (fs.FileInfo, error)
	ReadFile func(string) ([]byte, error)

	// HTTPClient builds the client for an authentication provider: its
	// CA file and timeout. Nil uses jwtauth.HTTPClient.
	HTTPClient func(caFile string, timeout time.Duration) (*http.Client, error)
	// PublicHTTP fetches IRI_PUBLIC_URL and the issuer; nil uses a client
	// with the system's roots.
	PublicHTTP *http.Client

	// IDsErr is why the ids in effect could not be read (Config's IDs are
	// then the derived ones).
	IDsErr error
	// Orphans returns the resource ids stored records name that no
	// configured resource has; nil skips that check.
	Orphans func(ctx context.Context) ([]idguard.Orphan, error)

	// IssuerKeys reads the off-host issuer's keystore.
	IssuerKeys func(ctx context.Context) ([]keystore.Key, error)

	// Version is this binary's version.
	Version string
	Now     func() time.Time
	// Timeout bounds each network check. Default 20 s.
	Timeout time.Duration
}

func (e *Env) defaults() {
	if e.Run == nil {
		e.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, name, args...).CombinedOutput()
		}
	}
	if e.LookPath == nil {
		e.LookPath = exec.LookPath
	}
	if e.Stat == nil {
		e.Stat = os.Stat
	}
	if e.ReadFile == nil {
		e.ReadFile = os.ReadFile
	}
	if e.Now == nil {
		e.Now = time.Now
	}
	if e.Timeout <= 0 {
		e.Timeout = 20 * time.Second
	}
	if e.PublicHTTP == nil {
		e.PublicHTTP = &http.Client{Timeout: e.Timeout}
	}
}

// Run runs every check that applies to the configuration and returns the
// report.
func Run(ctx context.Context, e Env) *Report {
	e.defaults()
	r := &Report{}
	checkConfig(r, &e)
	if e.Config == nil {
		return r
	}
	checkBackend(ctx, r, &e)
	checkIDs(ctx, r, &e)
	checkFilesystems(ctx, r, &e)
	checkAuth(ctx, r, &e)
	checkTLS(ctx, r, &e)
	checkIssuer(ctx, r, &e)
	return r
}

// timeout returns ctx bounded by the per-check timeout.
func (e *Env) timeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, e.Timeout)
}
