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
// IRI_STATUS_STORE = memory or without htcondordb.
func linkDB(cfg *config.Config, conn *conditionalConn, log *slog.Logger) identity.DB {
	if cfg.StatusStore == config.StatusStoreMemory {
		log.Warn("IRI_STATUS_STORE = memory: identity links are kept in memory only")
		return store.NewMemory()
	}
	if conn == nil || conn.err != nil || conn.c == nil || conn.c.Mirror() == nil {
		log.Warn("no htcondordb: identity links are kept in memory only")
		return store.NewMemory()
	}
	return store.Mirror{Locator: conn.c.Mirror(), Gate: conn.c.MirrorGate()}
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
	links := identity.NewStore(linkDB(cfg, conn, log), cfg.Links.CacheTTL, nil)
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
	schedd := &directory.Schedd{UIDDomain: uid, Records: func(ctx context.Context) (directory.UserRecords, context.Context, error) {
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
