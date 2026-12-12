package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/htcondor/cedar/security"
	cedarserver "github.com/htcondor/cedar/server"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	htcconfig "github.com/htcondor/golang-htcondor/config"

	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/auth/amsc"
	"github.com/bbockelm/htcondor-iri/auth/testtoken"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/iriaudit"
)

// registerTestTokenCommand registers the test-token key installation on
// the daemon's cedar command server. current returns the server's
// configuration and authenticator chain as they are now (the chain nil
// when no provider is configured); it is called for every request, so a
// reconfiguration applies at once. The command answers only while
// IRI_TEST_TOKENS is true, and srv must have an Authorizer. record, when
// set, records each request in the daemon's audit journal.
func registerTestTokenCommand(srv *cedarserver.Server, current func() (*config.Config, *auth.Chain), log *slog.Logger, record func(context.Context, audit.AppEvent)) error {
	return testtoken.Register(srv, testtoken.Options{
		Installer: func() testtoken.Installer {
			if _, chain := current(); chain != nil {
				return chain
			}
			return nil
		},
		Enabled: func() bool {
			cfg, _ := current()
			return cfg != nil && cfg.TestTokens
		},
		LocalOnly: func() bool {
			cfg, _ := current()
			return cfg == nil || cfg.TestTokensLocalOnly
		},
		Logger: log,
		Audit:  auditTestKeyInstall(log, record),
	})
}

// applyTestTokenSetting removes every temporary key from chain when
// IRI_TEST_TOKENS is false in cfg. The daemon calls it after a
// reconfiguration that keeps its chain.
func applyTestTokenSetting(cfg *config.Config, chain *auth.Chain, log *slog.Logger) {
	if cfg.TestTokens || chain == nil {
		return
	}
	if n := chain.DropTemporaryKeys("IRI_TEST_TOKENS is false"); n > 0 {
		log.Warn("test tokens disabled: temporary verification keys removed", "count", n)
	}
}

// auditTestKeyInstall records each test-token request (query, install,
// remove), done or refused, in the daemon's audit journal (record) as
// app.iri.testkey, and in the server's log.
func auditTestKeyInstall(log *slog.Logger, record func(context.Context, audit.AppEvent)) func(testtoken.Event) {
	return func(ev testtoken.Event) {
		if record != nil {
			record(context.Background(), testKeyEvent(ev))
		}
		attrs := []any{
			"action", ev.Action, "provider", ev.Provider, "subject", ev.Subject,
			"kid", ev.KeyID, "alg", ev.Algorithm, "peer", ev.Peer, "user", ev.User,
		}
		if !ev.Expires.IsZero() {
			attrs = append(attrs, "expires", ev.Expires.UTC().Format(time.RFC3339))
		}
		if ev.Err != "" {
			attrs = append(attrs, "refused", ev.Err)
		}
		log.Info("audit: test-token key installation", attrs...)
	}
}

// testKeyEvent is ev as an audit event: Actor is the peer's
// authenticated identity, Subject the key id; never a key or a token.
func testKeyEvent(ev testtoken.Event) audit.AppEvent {
	e := audit.AppEvent{
		Time: ev.Time, Type: iriaudit.TestKey, Actor: ev.User, Peer: ev.Peer, Subject: ev.KeyID,
		Outcome: audit.OutcomeSuccess,
		Details: map[string]any{"Action": ev.Action, "Provider": ev.Provider},
	}
	if ev.Subject != "" {
		e.Details["TokenSubject"] = ev.Subject
	}
	if ev.Algorithm != "" {
		e.Details["Algorithm"] = ev.Algorithm
	}
	if !ev.Expires.IsZero() {
		e.Details["Expires"] = ev.Expires.Unix()
	}
	if ev.Err != "" {
		e.Outcome, e.Reason, e.Error = audit.OutcomeDenied, "refused", ev.Err
	}
	return e
}

// claimFlags collects repeated -claim k=v flags.
type claimFlags map[string]any

func (c claimFlags) String() string { return "" }

func (c claimFlags) Set(s string) error {
	k, v, ok := strings.Cut(s, "=")
	if !ok || k == "" {
		return errors.New("want NAME=VALUE")
	}
	if testtoken.Reserved(k) {
		return fmt.Errorf("claim %q is set by the tool", k)
	}
	// Numbers and booleans keep their JSON types.
	if v == "true" || v == "false" {
		c[k] = v == "true"
	} else if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		c[k] = n
	} else {
		c[k] = v
	}
	return nil
}

// tokenRequest is what mintTestToken needs.
type tokenRequest struct {
	address  string // the server's command address; "" reads IRI_ADDRESS_FILE
	provider string // "" means the first provider
	subject  string
	claims   map[string]any
	lifetime time.Duration
}

// serverAddress returns the server's cedar command address: given, or the
// first line of IRI_ADDRESS_FILE.
func serverAddress(cfg *config.Config, given string) (string, error) {
	if given != "" {
		return given, nil
	}
	path, _ := cfg.Param("IRI_ADDRESS_FILE")
	if path == "" {
		return "", errors.New("the server's command address is unknown: pass -address <sinful>, or set IRI_ADDRESS_FILE")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("IRI_ADDRESS_FILE: %w", err)
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	if sc.Scan() && strings.TrimSpace(sc.Text()) != "" {
		return strings.TrimSpace(sc.Text()), nil
	}
	return "", fmt.Errorf("IRI_ADDRESS_FILE %s is empty", path)
}

// testTokenSecurity is the client security configuration for the
// test-token command: authentication, encryption and integrity required.
func testTokenSecurity(cfg *config.Config) (*security.SecurityConfig, error) {
	hc, ok := cfg.Params().(*htcconfig.Config)
	if !ok {
		return nil, errors.New("the configuration was not read from HTCondor configuration files")
	}
	sec, err := htcondor.GetSecurityConfig(hc, testtoken.Command, "CLIENT")
	if err != nil {
		return nil, err
	}
	sec.Authentication = security.SecurityRequired
	sec.Encryption = security.SecurityRequired
	sec.Integrity = security.SecurityRequired
	return sec, nil
}

// removeTestKey asks the running server to remove a test key.
func removeTestKey(ctx context.Context, cfg *config.Config, address, provider, kid string) (testtoken.Reply, error) {
	addr, err := serverAddress(cfg, address)
	if err != nil {
		return testtoken.Reply{}, err
	}
	sec, err := testTokenSecurity(cfg)
	if err != nil {
		return testtoken.Reply{}, err
	}
	return testtoken.Call(ctx, addr, sec, testtoken.RemoveRequest(provider, kid))
}

// mintTestToken installs a temporary key in the running server and signs
// a token with it.
func mintTestToken(ctx context.Context, cfg *config.Config, req tokenRequest) (string, testtoken.Reply, error) {
	if req.provider == "" {
		if len(cfg.AuthProviders) == 0 {
			return "", testtoken.Reply{}, errors.New("no authentication provider is configured (IRI_AUTH_PROVIDERS)")
		}
		req.provider = cfg.AuthProviders[0].Name
	}
	var prov *config.AuthProvider
	for i := range cfg.AuthProviders {
		if strings.EqualFold(cfg.AuthProviders[i].Name, req.provider) {
			prov = &cfg.AuthProviders[i]
		}
	}
	if prov == nil {
		return "", testtoken.Reply{}, fmt.Errorf("no provider %q in IRI_AUTH_PROVIDERS", req.provider)
	}
	if prov.Type == config.AuthAmscKeycard {
		if _, ok := req.claims[amsc.ProjectClaim]; !ok {
			return "", testtoken.Reply{}, fmt.Errorf("provider %s is amsc_keycard: pass -claim %s=<project>", prov.Name, amsc.ProjectClaim)
		}
	}
	addr, err := serverAddress(cfg, req.address)
	if err != nil {
		return "", testtoken.Reply{}, err
	}
	sec, err := testTokenSecurity(cfg)
	if err != nil {
		return "", testtoken.Reply{}, err
	}

	info, err := testtoken.Call(ctx, addr, sec, testtoken.QueryRequest(prov.Name))
	if err != nil {
		return "", testtoken.Reply{}, err
	}
	alg, err := testtoken.PickAlgorithm(info.Algorithms)
	if err != nil {
		return "", testtoken.Reply{}, err
	}
	priv, err := testtoken.GenerateKey(alg)
	if err != nil {
		return "", testtoken.Reply{}, err
	}
	ireq, err := testtoken.InstallRequest(prov.Name, req.subject, priv.Public(), req.lifetime)
	if err != nil {
		return "", testtoken.Reply{}, err
	}
	rep, err := testtoken.Call(ctx, addr, sec, ireq)
	if err != nil {
		return "", testtoken.Reply{}, err
	}
	if len(rep.Audiences) == 0 {
		return "", testtoken.Reply{}, fmt.Errorf("provider %s has no audience", rep.Provider)
	}
	tok, err := testtoken.Mint(priv, testtoken.Claims{
		Issuer:   rep.Issuer,
		Subject:  req.subject,
		Audience: rep.Audiences[:1],
		Expires:  rep.Expires,
		Extra:    req.claims,
	}, time.Now())
	return tok, rep, err
}

const testTokenUsage = `usage: htcondor-iri test-token -provider NAME -sub SUBJECT [-claim NAME=VALUE ...] [-lifetime 10m] [-address SINFUL] [-config FILE]
       htcondor-iri test-token -provider NAME -remove KID [-address SINFUL] [-config FILE]

Mints a token that the running server accepts as if the provider had
issued it. A new key pair is made; the server is asked, over its cedar
command port with ADMINISTRATOR authorization, to trust the public key for
the provider's issuer until the token expires (at most 1h). The server
keeps it in memory only, and accepts only tokens for SUBJECT that map to
an unprivileged account. The token is printed on standard output, the
key's id on standard error; -remove KID removes the key before it expires.

The server must have IRI_TEST_TOKENS = true. For an amsc_keycard provider,
pass -claim amsc_project_context=<project>.
`

func runTestToken(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("test-token", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, testTokenUsage); fs.PrintDefaults() }
	file := fs.String("config", "", "root HTCondor configuration file (default: $CONDOR_CONFIG)")
	provider := fs.String("provider", "", "the authentication provider (an IRI_AUTH_PROVIDERS entry)")
	sub := fs.String("sub", "", "the token's subject")
	lifetime := fs.Duration("lifetime", testtoken.DefaultLifetime, "the token's and the key's lifetime (at most 1h)")
	address := fs.String("address", "", "the server's command address (default: from IRI_ADDRESS_FILE)")
	remove := fs.String("remove", "", "remove the test key with this id instead of minting a token")
	claims := claimFlags{}
	fs.Var(claims, "claim", "an extra claim, NAME=VALUE (repeatable)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	quietLibraries()
	if *remove != "" {
		if *provider == "" || *sub != "" || len(claims) > 0 {
			fs.Usage()
			return 2
		}
		cfg, err := loadConfig(*file)
		if err != nil {
			fmt.Fprintf(stderr, "htcondor-iri test-token: %v\n", err)
			return 1
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		rep, err := removeTestKey(ctx, cfg, *address, *provider, *remove)
		if err != nil {
			fmt.Fprintf(stderr, "htcondor-iri test-token: %v\n", err)
			return 1
		}
		fmt.Fprintf(stderr, "key %s removed from provider %s\n", rep.KeyID, rep.Provider)
		return 0
	}
	if *provider == "" || *sub == "" {
		fs.Usage()
		return 2
	}
	if *lifetime <= 0 || *lifetime > testtoken.MaxLifetime {
		fmt.Fprintf(stderr, "htcondor-iri test-token: -lifetime must be between 1s and %s\n", testtoken.MaxLifetime)
		return 2
	}
	cfg, err := loadConfig(*file)
	if err != nil {
		fmt.Fprintf(stderr, "htcondor-iri test-token: %v\n", err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	tok, rep, err := mintTestToken(ctx, cfg, tokenRequest{address: *address, provider: *provider, subject: *sub, claims: claims, lifetime: *lifetime})
	if err != nil {
		fmt.Fprintf(stderr, "htcondor-iri test-token: %v\n", err)
		return 1
	}
	fmt.Fprintf(stderr, "key %s installed for provider %s (issuer %s) until %s\n", rep.KeyID, rep.Provider, rep.Issuer, rep.Expires.Format(time.RFC3339))
	fmt.Fprintln(stdout, tok)
	return 0
}
