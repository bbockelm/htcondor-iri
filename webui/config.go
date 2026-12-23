package webui

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/auth/htcapi"
	"github.com/bbockelm/htcondor-iri/auth/oidc"
	"github.com/bbockelm/htcondor-iri/docs"
	"github.com/bbockelm/htcondor-iri/internal/config"
)

// FromConfig returns the Options for cfg's IRI_WEB_* knobs: login through
// the provider IRI_WEB_PROVIDER names in chain, the admins, the
// resources and the documentation with this deployment's values. It
// reads IRI_WEB_CLIENT_SECRET_FILE, so it runs before the server gives up
// root. Mirror, Status, Health and the rest of About are the caller's to
// fill.
func FromConfig(cfg *config.Config, chain *auth.Chain) (Options, error) {
	w := cfg.Web
	if chain == nil {
		return Options{}, errors.New("IRI_WEB_PROVIDER: no authentication provider is configured")
	}
	p, ok := chain.Provider(w.Provider)
	if !ok {
		return Options{}, fmt.Errorf("IRI_WEB_PROVIDER: no provider %q", w.Provider)
	}
	var login Login
	switch v := p.(type) {
	case *oidc.Authenticator:
		login.Provider = v
	case *htcapi.Provider:
		login.Site = v
	default:
		return Options{}, fmt.Errorf("IRI_WEB_PROVIDER: provider %q is not of type oidc or htcondor_api", w.Provider)
	}
	var secret string
	if w.ClientSecretFile != "" {
		b, err := os.ReadFile(w.ClientSecretFile)
		if err != nil {
			return Options{}, fmt.Errorf("IRI_WEB_CLIENT_SECRET_FILE: %w", err)
		}
		secret = strings.TrimSpace(string(b))
		if secret == "" {
			return Options{}, errors.New("IRI_WEB_CLIENT_SECRET_FILE is empty")
		}
	}
	return Options{
		PublicURL: cfg.PublicURL,
		Facility:  cfg.Facility.Name,
		Login: Login{
			Provider:     login.Provider,
			Site:         login.Site,
			ProviderName: w.Provider,
			ClientID:     w.ClientID,
			ClientSecret: secret,
			Scopes:       w.Scopes,
			RedirectURL:  w.RedirectURL(cfg.PublicURL),
		},
		Reserved: chain.Reserved(),
		Linking: Linking{
			SessionMaxAge: cfg.Links.SessionMaxAge,
			RedirectURL:   w.LinkRedirectURL(cfg.PublicURL),
		},
		Admins:          cfg.Admins,
		SessionLifetime: w.SessionLifetime,
		SessionFile:     filepath.Join(cfg.StateDir, SessionFileName),
		Limits:          Limits{Upload: cfg.Tasks.UploadLimit, Download: cfg.Tasks.DownloadLimit, View: cfg.Tasks.ViewLimit},
		ActivityWindow:  w.ActivityWindow,
		Resources:       resourcesOf(cfg),
		Docs:            &Docs{FS: docs.FS, Values: DocsValues(cfg)},
		About:           About{Backend: string(cfg.Backend), Topology: string(cfg.Topology)},
	}, nil
}

// resourcesOf is cfg's resources as the pages show them: the queues a job
// may name on each compute resource and each filesystem's root.
func resourcesOf(cfg *config.Config) []Resource {
	var resources []Resource
	for _, r := range cfg.Resources() {
		res := Resource{ID: r.ID, Name: r.Name, Kind: r.Kind}
		// Only an HTCondor-CE's routes may pass multi-node jobs to a batch
		// system; with IRI_CE_MULTINODE = auto the API decides per job.
		res.MultiNode = r.Kind == config.KindCompute && cfg.Backend == config.BackendCE && cfg.CE.MultiNode != config.CEMultiNodeNo
		if r.Kind == config.KindFilesystem {
			res.Root = r.Detail
		}
		resources = append(resources, res)
	}
	for _, cr := range cfg.Compute {
		i := slices.IndexFunc(resources, func(r Resource) bool { return r.ID == cr.ID })
		if i < 0 {
			continue
		}
		if cfg.Backend == config.BackendCE {
			// The resource is the batch queue; a job names none.
			resources[i].BatchQueue = cr.Queue
			continue
		}
		for _, q := range cr.QueueNames() {
			if q == "*" {
				resources[i].AnyQueue = true
				continue
			}
			resources[i].Queues = append(resources[i].Queues, q)
		}
	}
	return resources
}

// SessionFileName is the session file's name in IRI_STATE_DIR.
const SessionFileName = "web-sessions.json"

// DocsValues are this deployment's values for the documentation's
// canonical examples. The issuer URL is given only in the REMOTE topology,
// the only one with an issuer; a value the deployment does not have is
// left out, and the pages keep the canonical value.
func DocsValues(cfg *config.Config) map[docs.Key]string {
	v := map[docs.Key]string{
		docs.KeyPublicURL:    cfg.PublicURL,
		docs.KeyScheddHost:   ScheddHost(cfg),
		docs.KeyFacilityName: cfg.Facility.Name,
	}
	if cfg.Topology == config.TopologyRemote {
		v[docs.KeyIssuerURL] = cfg.Issuer.URL
	}
	return v
}

// ScheddHost is the host of the schedd the server fronts: the host part
// of IRI_SCHEDD_NAME or IRI_SCHEDD_ADDRESS, else (co-located) this host.
func ScheddHost(cfg *config.Config) string {
	if n := cfg.ScheddName; n != "" {
		return n[strings.LastIndexByte(n, '@')+1:]
	}
	if a := cfg.ScheddAddress; a != "" {
		// A sinful string, <host:port?...>.
		if u, err := url.Parse("x://" + strings.Trim(a, "<>")); err == nil && u.Hostname() != "" {
			return u.Hostname()
		}
	}
	if h, ok := cfg.Param("FULL_HOSTNAME"); ok && h != "" {
		return h
	}
	return ""
}
