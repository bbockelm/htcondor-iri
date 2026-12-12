package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htcondor-iri/account/directory"
	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/auth/jwtauth"
	"github.com/bbockelm/htcondor-iri/identity"
	"github.com/bbockelm/htcondor-iri/internal/admin"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/daemoncmd"
	"github.com/bbockelm/htcondor-iri/internal/reload"
	"github.com/bbockelm/htcondor-iri/internal/suspension"
	"github.com/bbockelm/htcondor-iri/store"
	"github.com/bbockelm/htcondor-iri/webui"
)

// identityParts are the identity links and the account directory, built
// once at start and kept across reconfigs.
type identityParts struct {
	links  *identity.Store
	linker *identity.Linker
	// guard checks each request's account; its Checker is nil when
	// IRI_ACCOUNT_DIRECTORY_CHECK is false.
	guard *suspension.Guard
	// linkSecrets are the providers' LINK_CLIENT_SECRET_FILE contents,
	// read as root, by provider name.
	linkSecrets map[string]string
}

func init() {
	// The identity commands' link and unlink events.
	daemoncmd.AllowReport(identity.AuditLinked, identity.AuditUnlinked, identity.AuditLinkRefused)
}

// linkDB is the store of the identity links: htcondordb, or memory with
// IRI_IDENTITY_STORE = memory. Without htcondordb the server refuses to
// start when anything uses links (a provider with LINKS, or SCIM); when
// nothing does, the links are kept in memory.
func linkDB(cfg *config.Config, conn *conditionalConn, log *slog.Logger) (identity.DB, error) {
	if cfg.Links.Store == config.IdentityStoreMemory {
		log.Warn("IRI_IDENTITY_STORE = memory: identity links are kept in memory only, and lost at a restart")
		return store.NewMemory(), nil
	}
	if conn == nil || conn.err != nil || conn.c == nil || conn.c.Mirror() == nil {
		why := "no htcondordb is configured (COLLECTOR_HOST or IRI_HTCONDORDB_ADDRESS)"
		if conn != nil && conn.err != nil {
			why = conn.err.Error()
		}
		if cfg.LinksUsed() {
			return nil, fmt.Errorf("identity links need htcondordb: %s; IRI_IDENTITY_STORE = memory keeps them in memory, for demos and tests", why)
		}
		return store.NewMemory(), nil
	}
	return store.Mirror{Locator: conn.c.Mirror(), Gate: conn.c.MirrorGate()}, nil
}

// readLinkSecrets reads each linking provider's LINK_CLIENT_SECRET_FILE;
// it runs before the server gives up root.
func readLinkSecrets(cfg *config.Config) (map[string]string, error) {
	out := map[string]string{}
	for _, ap := range cfg.AuthProviders {
		if !ap.Links {
			continue
		}
		path, _ := cfg.Param(ap.Knob("LINK_CLIENT_SECRET_FILE"))
		if path == "" {
			continue
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", ap.Knob("LINK_CLIENT_SECRET_FILE"), err)
		}
		secret := strings.TrimSpace(string(b))
		if secret == "" {
			return nil, fmt.Errorf("%s is empty", ap.Knob("LINK_CLIENT_SECRET_FILE"))
		}
		out[ap.Name] = secret
	}
	return out, nil
}

// buildIdentity builds the link store and linker over conn's htcondordb,
// and the account directory's check. chain returns the current
// authentication chain.
func buildIdentity(cfg *config.Config, conn *conditionalConn, chain func() *auth.Chain, record func(context.Context, audit.AppEvent),
	onChange func(directory.Change), log *slog.Logger) (*identityParts, error) {
	db, err := linkDB(cfg, conn, log)
	if err != nil {
		return nil, err
	}
	links := identity.NewStore(db, cfg.Links.CacheTTL, nil)
	ip := &identityParts{links: links, guard: &suspension.Guard{Host: webui.ScheddHost(cfg), Record: record}}
	if cfg.Directory.Check {
		backend, err := directoryBackend(cfg, conn, log)
		if err != nil {
			return nil, err
		}
		checker, err := directory.New(directory.Options{
			Backend: backend, TTL: cfg.Directory.CacheTTL, MaxStale: cfg.Directory.MaxStaleness, Required: cfg.Directory.Required,
			OnChange: onChange, Logger: log,
		})
		if err != nil {
			return nil, err
		}
		ip.guard.Checker = checker
	} else {
		log.Warn("IRI_ACCOUNT_DIRECTORY_CHECK = false: requests are not checked against the account directory")
	}
	ip.linker = identity.NewLinker(identity.LinkerOptions{
		Store: links,
		Reserved: func() identity.Reserved {
			if c := chain(); c != nil {
				return c.Reserved()
			}
			return identity.ReservedFrom(identity.Lookup(cfg.Param), cfg.ServiceUser)
		},
		Enabled: func(provider string) (string, bool) {
			c := chain()
			if c == nil {
				return "", false
			}
			ls, ok := c.LinkSettings(provider)
			return ls.Issuer, ok && ls.Enabled
		},
		Standing: ip.guard.Standing,
		Record:   record,
	})
	return ip, nil
}

// directoryBackend is IRI_ACCOUNT_DIRECTORY's backend: the schedd's user
// records, or the SCIM directory with the schedd as its fallback.
func directoryBackend(cfg *config.Config, conn *conditionalConn, log *slog.Logger) (directory.Backend, error) {
	uid, _ := cfg.Param("UID_DOMAIN")
	schedd := &directory.Schedd{UIDDomain: uid, Logger: log, Records: func(ctx context.Context) (directory.UserRecords, context.Context, error) {
		if conn == nil || conn.err != nil {
			err := errors.New("no schedd connection")
			if conn != nil && conn.err != nil {
				err = conn.err
			}
			return nil, nil, err
		}
		sd, err := conn.c.Schedd(ctx)
		if err != nil {
			return nil, nil, err
		}
		sctx, err := conn.c.AsService(ctx)
		if err != nil {
			return nil, nil, err
		}
		return scheddRecords{sd}, sctx, nil
	}}
	if cfg.Directory.Kind != config.DirectorySCIM {
		return schedd, nil
	}
	tok, err := reload.New(cfg.Directory.TokenFile, readTokenFile)
	if err != nil {
		return nil, fmt.Errorf("IRI_ACCOUNT_DIRECTORY_TOKEN_FILE: %w", err)
	}
	client, err := jwtauth.HTTPClient(cfg.Directory.CAFile, directoryTimeout)
	if err != nil {
		return nil, fmt.Errorf("IRI_ACCOUNT_DIRECTORY_CA_FILE: %w", err)
	}
	scim := &directory.SCIM{Client: &directory.HTTPClient{BaseURL: cfg.Directory.URL, Token: tok, HTTP: client}, ScheddName: cfg.ScheddName}
	if cfg.Directory.Fallback == config.FallbackNone {
		return scim, nil
	}
	return &directory.Fallback{Primary: scim, Secondary: schedd, Logger: log}, nil
}

// directoryTimeout bounds one SCIM request.
const directoryTimeout = 10 * time.Second

// scheddRecords reads a schedd's user records. golang-htcondor's
// Schedd.QueryUserRecords reads each record as its own message, while the
// schedd sends them all in one, so it fails once a record exists.
type scheddRecords struct{ s *htcondor.Schedd }

func (r scheddRecords) QueryUserRecords(ctx context.Context, o *htcondor.UserRecordQueryOptions) ([]htcondor.UserRecord, error) {
	return directory.QueryUserRecords(ctx, r.s.Address(), o)
}

// readTokenFile reads a bearer credential file.
func readTokenFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", errors.New("the file is empty")
	}
	return tok, nil
}

// linkProviders are the chain's providers that take links, for the web
// interface.
func linkProviders(chain *auth.Chain, secrets map[string]string) []webui.LinkProvider {
	if chain == nil {
		return nil
	}
	var out []webui.LinkProvider
	for _, ls := range chain.Linkable() {
		prover, ok := chain.Prover(ls.Provider)
		if !ok {
			continue
		}
		out = append(out, webui.LinkProvider{Settings: ls, Prover: prover, ClientSecret: secrets[ls.Provider]})
	}
	return out
}

// adminIdentities are the identity operations for the admin layer.
func (ip *identityParts) adminIdentities(chain func() *auth.Chain) *admin.Identities {
	if ip == nil {
		return nil
	}
	return &admin.Identities{Linker: ip.linker, Providers: func() map[string]string {
		out := map[string]string{}
		if c := chain(); c != nil {
			for _, ls := range c.Linkable() {
				out[ls.Provider] = ls.Issuer
			}
		}
		return out
	}}
}

// suspensionHooks end a suspended account's web sessions and streams.
func (s *server) suspensionHooks() suspension.Hooks {
	return suspension.Hooks{
		EndSessions: func(user string) int {
			if w := s.webRevoker(); w != nil {
				return w.RevokeUser(user)
			}
			return 0
		},
		CloseStreams: func(user string) {
			s.mu.Lock()
			w := s.backends.web
			s.mu.Unlock()
			if w != nil {
				w.CloseStreams(user)
			}
		},
		Record: s.rec.Record,
	}
}

// checkScheddConfig warns when the schedd's UID_DOMAIN is not the
// server's (its user records then never match, so no account is seen
// suspended) or its QUEUE_SUPER_USERS lists accounts the server does not
// reserve (off-host, the server reads only its own configuration).
func (s *server) checkScheddConfig(ctx context.Context, cfg *config.Config, log *slog.Logger) {
	conn := s.rp.conn
	if conn == nil || conn.err != nil || conn.c == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	sd, err := conn.c.Schedd(ctx)
	if err != nil {
		log.Warn("the schedd's UID_DOMAIN and QUEUE_SUPER_USERS cannot be compared with the server's", "error", err)
		return
	}
	sctx, err := conn.c.AsService(ctx)
	if err != nil {
		return
	}
	uid, _ := cfg.Param("UID_DOMAIN")
	reserved := identity.ReservedFrom(identity.Lookup(cfg.Param), cfg.ServiceUser)
	if c := s.chain.Load(); c != nil {
		reserved = c.Reserved()
	}
	problem, supers, err := directory.ScheddConfig(sctx, sd.ConfigVal, uid, func(u string) bool { return reserved[u] })
	switch {
	case err != nil:
		log.Warn("the schedd's UID_DOMAIN and QUEUE_SUPER_USERS cannot be compared with the server's", "error", err)
	case problem != "" && cfg.Directory.Check:
		log.Error("account directory: "+problem, "fix", "set UID_DOMAIN in the server's configuration to the schedd's")
	}
	if len(supers) > 0 {
		log.Warn("the schedd's QUEUE_SUPER_USERS lists accounts the server does not reserve; add them to the server's QUEUE_SUPER_USERS so no login, link or mapping names them",
			"accounts", supers)
	}
}
