package webui

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/auth/oidc"
	"github.com/bbockelm/htcondor-iri/internal/config"
	docs "github.com/bbockelm/htcondor-iri/internal/docsstandin"
)

// FromConfig returns the Options for cfg's IRI_WEB_* knobs: login through
// the provider IRI_WEB_PROVIDER names in chain, the admins, the
// resources and the documentation with this deployment's values. It
// reads IRI_WEB_CLIENT_SECRET_FILE, so it runs before the server gives up
// root. Mirror, Status and Health are the caller's to fill.
func FromConfig(cfg *config.Config, chain *auth.Chain) (Options, error) {
	w := cfg.Web
	if chain == nil {
		return Options{}, errors.New("IRI_WEB_PROVIDER: no authentication provider is configured")
	}
	p, ok := chain.Provider(w.Provider)
	if !ok {
		return Options{}, fmt.Errorf("IRI_WEB_PROVIDER: no provider %q", w.Provider)
	}
	op, ok := p.(*oidc.Authenticator)
	if !ok {
		return Options{}, fmt.Errorf("IRI_WEB_PROVIDER: provider %q is not of type oidc", w.Provider)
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
	var resources []Resource
	for _, r := range cfg.Resources() {
		resources = append(resources, Resource{ID: r.ID, Name: r.Name, Kind: r.Kind})
	}
	return Options{
		PublicURL: cfg.PublicURL,
		Facility:  cfg.Facility.Name,
		Login: Login{
			Provider:     op,
			ProviderName: w.Provider,
			ClientID:     w.ClientID,
			ClientSecret: secret,
			Scopes:       w.Scopes,
			RedirectURL:  w.RedirectURL(cfg.PublicURL),
		},
		Admins:          w.Admins,
		SessionLifetime: w.SessionLifetime,
		ActivityWindow:  w.ActivityWindow,
		Resources:       resources,
		Docs:            &Docs{FS: docs.FS, Replacements: DocsReplacements(cfg)},
	}, nil
}

// DocsReplacements maps each canonical example value of the
// documentation's vocabulary to this deployment's value. A value the
// deployment does not have (the issuer URL outside the REMOTE topology)
// is left as written.
func DocsReplacements(cfg *config.Config) []Replacement {
	out := make([]Replacement, 0, len(docs.Vocabulary))
	for _, t := range docs.Vocabulary {
		out = append(out, Replacement{Example: t.Example, Value: docsValue(cfg, t.Example)})
	}
	return out
}

// docsValue is the deployment's value for one canonical example, "" for
// one it has none for or does not know.
func docsValue(cfg *config.Config, example string) string {
	switch example {
	case "https://iri.example.org/issuer":
		if cfg.Topology == config.TopologyRemote {
			return cfg.Issuer.URL
		}
	case "https://iri.example.org":
		return strings.TrimRight(cfg.PublicURL, "/")
	case "ap.example.org":
		return scheddHost(cfg)
	case "Example Facility":
		return cfg.Facility.Name
	}
	return ""
}

// scheddHost is the host of the schedd the server fronts: the host part
// of IRI_SCHEDD_NAME or IRI_SCHEDD_ADDRESS, else (co-located) this host.
func scheddHost(cfg *config.Config) string {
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
