package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	htcconfig "github.com/htcondor/golang-htcondor/config"

	"github.com/bbockelm/htcondor-iri/auth/testtoken"
	"github.com/bbockelm/htcondor-iri/backend/cecompute"
	"github.com/bbockelm/htcondor-iri/backend/tasks"
	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/idguard"
	"github.com/bbockelm/htcondor-iri/internal/privdrop"
	"github.com/bbockelm/htcondor-iri/internal/selftest"
	"github.com/bbockelm/htcondor-iri/store/keystore"
)

const selfTestUsage = `usage: htcondor-iri self-test [-config FILE] [-json] [-e2e [-token FILE | -user NAME | -provider NAME -sub SUBJECT [-claim NAME=VALUE ...]]]

Checks the deployment: configuration, the schedd and htcondordb, the
batch system a CE routes to, filesystems, authentication providers, TLS
and, off-host, the SciTokens issuer. Run it as root on the server's host,
with the server's configuration. Exit status 1 when any check fails.

-e2e also submits a small job through the server's own API, follows it to
completion, downloads its output with a filesystem task and removes it.
It needs a token: -token FILE, or a test token minted from the running
server (IRI_TEST_TOKENS = true): -user NAME mints one with subject NAME
for the first provider, -provider and -sub choose both.
`

func runSelfTest(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("self-test", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, selfTestUsage); fs.PrintDefaults() }
	file := fs.String("config", "", "root HTCondor configuration file (default: $CONDOR_CONFIG)")
	asJSON := fs.Bool("json", false, "write the report as JSON")
	e2e := fs.Bool("e2e", false, "also run a job end to end through the API")
	tokenFile := fs.String("token", "", "e2e: a file holding the bearer token")
	user := fs.String("user", "", "e2e: mint a test token with this subject (for the first provider unless -provider)")
	provider := fs.String("provider", "", "e2e: the provider to mint a test token for")
	sub := fs.String("sub", "", "e2e: the test token's subject")
	address := fs.String("address", "", "e2e: the server's command address for test tokens (default: IRI_ADDRESS_FILE)")
	base := fs.String("url", "", "e2e: the server's URL (default: IRI_PUBLIC_URL, else IRI_LISTEN on this host)")
	caFile := fs.String("ca", "", "e2e: PEM CA certificates to trust for the server's HTTPS")
	deadline := fs.Duration("timeout", 10*time.Minute, "e2e: how long the job may take")
	dir := fs.String("dir", "", "e2e: the directory to work in (default: a new one in the user's storage location)")
	claims := claimFlags{}
	fs.Var(claims, "claim", "e2e: an extra claim for the test token, NAME=VALUE (repeatable)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fs.Usage()
		return 2
	}

	quietLibraries()
	ctx := context.Background()
	env := selftest.Env{Version: version}
	cfg, err := loadConfig(*file)
	env.Config, env.ConfigErr = cfg, err
	if cfg != nil {
		// The ids as the server would publish them; nothing is written.
		env.IDsErr = cfg.ResolveIDs(false)
		if hc, ok := cfg.Params().(*htcconfig.Config); ok {
			env.Keys = hc.Keys()
			env.RawValue = hc.RawValue
		}
		setupSelfTestEnv(ctx, cfg, &env)
		if env.IDsErr == nil && env.ConnErr == nil && env.Mirror != nil {
			env.Orphans = func(ctx context.Context) ([]idguard.Orphan, error) { return orphanedIDs(ctx, cfg) }
		}
	}
	report := selftest.Run(ctx, env)

	if *e2e && cfg != nil {
		runSelfTestE2E(ctx, cfg, report, e2eFlags{
			tokenFile: *tokenFile, user: *user, provider: *provider, sub: *sub, claims: claims,
			address: *address, base: *base, caFile: *caFile, deadline: *deadline, dir: *dir,
		})
	}

	if *asJSON {
		err = report.WriteJSON(stdout)
	} else {
		err = report.WriteText(stdout)
	}
	if err != nil {
		fmt.Fprintf(stderr, "htcondor-iri self-test: %v\n", err)
		return 1
	}
	if report.Failed() {
		return 1
	}
	return 0
}

// setupSelfTestEnv connects env to the schedd, htcondordb, the CE's route
// check and the issuer's keystore, as serve would, without changing
// anything.
func setupSelfTestEnv(ctx context.Context, cfg *config.Config, env *selftest.Env) {
	var remote condor.Credentials
	if cfg.GrantsFromHTCondorAPI() {
		c, _, err := commandCredentials(ctx, cfg)
		if err != nil {
			env.ConnErr = err
		} else {
			remote = c
		}
	} else if cfg.Topology == config.TopologyRemote {
		path := filepath.Join(cfg.StateDir, keystore.FileName)
		if _, err := os.Stat(path); err != nil {
			env.ConnErr = fmt.Errorf("the issuer's keystore %s: %w (the server creates it at its first start)", path, err)
			env.IssuerKeys = func(context.Context) ([]keystore.Key, error) { return nil, env.ConnErr }
		} else if ks, err := openKeystore(ctx, cfg); err != nil {
			env.ConnErr = err
			env.IssuerKeys = func(context.Context) ([]keystore.Key, error) { return nil, err }
		} else {
			// Opening may add a wrapping for a new signing key; the
			// server reads the keystore as its own account.
			if privdrop.Applies(cfg.DropPrivileges) {
				if id, err := privdrop.Lookup(ctx, cfg.ServiceUser); err == nil {
					_ = ks.Chown(id.UID, id.GID)
				}
			}
			env.IssuerKeys = ks.Keys
			iss, err := newIssuer(cfg, ks)
			if err != nil {
				env.ConnErr = err
			} else {
				remote = iss
			}
		}
	}
	if env.ConnErr == nil {
		conn, err := condorConn(cfg, remote)
		if err != nil {
			env.ConnErr = err
		} else {
			env.Schedd = selftest.ConnSchedd{Conn: conn}
			if conn.Mirror() != nil {
				env.Mirror = selftest.ConnMirror{Conn: conn}
			}
			if cfg.Backend == config.BackendCE && cfg.Topology == config.TopologyRemote {
				// As serve does off-host: a route-check job on the CE.
				env.Routes = &cecompute.TaskRouteChecker{
					Queue:      tasks.NewCondorQueue(conn, slog.Default()),
					Executable: cfg.Tasks.Executable,
					Logger:     slog.Default(),
				}
			}
		}
	}
	if cfg.Backend == config.BackendCE && cfg.Topology == config.TopologyColocated {
		env.Routes = &cecompute.ExecRouteChecker{Command: cfg.CE.RouterInfo}
		env.Collector = selftest.LocateSchedd
	}
	if cfg.TLSCertFile != "" || cfg.Topology == config.TopologyRemote {
		env.PublicHTTP = serverClient(cfg, "", 20*time.Second)
	}
}

type e2eFlags struct {
	tokenFile, user, provider, sub, address, base, caFile, dir string
	claims                                                     map[string]any
	deadline                                                   time.Duration
}

func runSelfTestE2E(ctx context.Context, cfg *config.Config, report *selftest.Report, f e2eFlags) {
	compute, filesystem, err := selftest.PickResources(cfg)
	if err != nil {
		report.Fail("e2e", "resources", "configure IRI_COMPUTE_RESOURCES and IRI_FILESYSTEMS", "%v", err)
		return
	}
	baseURL := f.base
	if baseURL == "" {
		baseURL = localURL(cfg)
	}
	if err := selftest.CheckBaseURL(baseURL); err != nil {
		report.Fail("e2e", "url", "pass -url with the server's https URL, or run on the server's host so IRI_LISTEN is reached over loopback", "%s: %v", baseURL, err)
		return
	}
	token, remove, err := e2eToken(ctx, cfg, report, f)
	if err != nil {
		report.Fail("e2e", "token", "pass -token FILE, or set IRI_TEST_TOKENS = true on the server and pass -user NAME", "%v", err)
		return
	}
	defer remove()
	selftest.RunE2E(ctx, report, selftest.E2E{
		BaseURL:    baseURL,
		Token:      token,
		Client:     serverClient(cfg, f.caFile, 60*time.Second),
		Compute:    compute,
		Filesystem: filesystem,
		Dir:        f.dir,
		Deadline:   f.deadline,
	})
}

// e2eToken returns the token for -e2e and a function that, for a minted
// test token, removes its key from the server.
func e2eToken(ctx context.Context, cfg *config.Config, report *selftest.Report, f e2eFlags) (string, func(), error) {
	none := func() {}
	if f.tokenFile != "" {
		b, err := os.ReadFile(f.tokenFile)
		if err != nil {
			return "", none, err
		}
		tok := strings.TrimSpace(string(b))
		if tok == "" {
			return "", none, fmt.Errorf("%s is empty", f.tokenFile)
		}
		return tok, none, nil
	}
	sub := f.sub
	if sub == "" {
		sub = f.user
	}
	if sub == "" {
		return "", none, errors.New("no token: pass -token FILE, -user NAME, or -provider NAME -sub SUBJECT")
	}
	tctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	life := f.deadline + 5*time.Minute
	if life > testtoken.MaxLifetime {
		life = testtoken.MaxLifetime
	}
	tok, rep, err := mintTestToken(tctx, cfg, tokenRequest{address: f.address, provider: f.provider, subject: sub, claims: f.claims, lifetime: life})
	if err != nil {
		return "", none, fmt.Errorf("minting a test token: %w", err)
	}
	report.Pass("e2e", "test-token", "test key %s installed for provider %s until %s", rep.KeyID, rep.Provider, rep.Expires.Format(time.RFC3339))
	remove := func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if _, err := removeTestKey(rctx, cfg, f.address, rep.Provider, rep.KeyID); err != nil {
			report.Warn("e2e", "test-token", "it expires at "+rep.Expires.Format(time.RFC3339)+"; `htcondor-iri test-token -provider "+rep.Provider+" -remove "+rep.KeyID+"` removes it now",
				"test key %s was not removed: %v", rep.KeyID, err)
			return
		}
		report.Pass("e2e", "test-token", "test key %s removed", rep.KeyID)
	}
	return tok, remove, nil
}

// localURL is the server's URL: IRI_PUBLIC_URL, else IRI_LISTEN on this
// host.
func localURL(cfg *config.Config) string {
	if cfg.PublicURL != "" {
		return cfg.PublicURL
	}
	scheme := "http"
	if cfg.TLSCertFile != "" {
		scheme = "https"
	}
	host, port, err := net.SplitHostPort(cfg.Listen)
	if err != nil {
		return scheme + "://" + cfg.Listen
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

// serverClient is an HTTP client for the server's own URLs. It trusts the
// system's roots, the certificates in IRI_TLS_CERTIFICATE_FILE and in
// caFile, and checks the certificate against IRI_PUBLIC_URL's host even
// when it connects to the listener directly.
func serverClient(cfg *config.Config, caFile string, timeout time.Duration) *http.Client {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	for _, f := range []string{cfg.TLSCertFile, caFile} {
		if f == "" {
			continue
		}
		if b, err := os.ReadFile(f); err == nil {
			pool.AppendCertsFromPEM(b)
		}
	}
	tc := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	if u, err := url.Parse(cfg.PublicURL); err == nil && u.Hostname() != "" {
		tc.ServerName = u.Hostname()
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = tc
	return &http.Client{Timeout: timeout, Transport: tr}
}
