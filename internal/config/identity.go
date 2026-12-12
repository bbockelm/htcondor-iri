package config

import (
	"path/filepath"
	"strings"
	"time"
)

// Links configures identity linking (IRI_LINK_*).
type Links struct {
	// SessionMaxAge (IRI_LINK_SESSION_MAX_AGE, seconds, default 900) is
	// the age of a web login past which it must log in again to link.
	SessionMaxAge time.Duration
	// CacheTTL (IRI_LINK_CACHE_TTL, seconds, default 30) is how long a
	// link lookup is cached in each process.
	CacheTTL time.Duration
	// Store (IRI_IDENTITY_STORE) keeps the links: htcondordb (the
	// default) or memory (lost on restart; for demos and tests).
	Store string
}

// Identity stores.
const (
	IdentityStoreHTCondorDB = "htcondordb"
	IdentityStoreMemory     = "memory"
)

// Account directories.
const (
	DirectorySchedd = "schedd"
	DirectorySCIM   = "scim"
	FallbackNone    = "none"
)

// Directory configures the account directory and the per-request
// suspension check (IRI_ACCOUNT_DIRECTORY*).
type Directory struct {
	// Kind (IRI_ACCOUNT_DIRECTORY) is DirectorySchedd (default) or
	// DirectorySCIM.
	Kind string
	// URL, TokenFile and CAFile (IRI_ACCOUNT_DIRECTORY_URL, _TOKEN_FILE,
	// _CA_FILE) reach the SCIM directory.
	URL, TokenFile, CAFile string
	// Fallback (IRI_ACCOUNT_DIRECTORY_FALLBACK) is DirectorySchedd
	// (default) or FallbackNone: what scim mode reads when SCIM cannot be
	// reached.
	Fallback string
	// Check (IRI_ACCOUNT_DIRECTORY_CHECK, default true) checks each
	// request's account.
	Check bool
	// CacheTTL (IRI_ACCOUNT_DIRECTORY_CACHE_TTL, default 30 s) is how long
	// an answer is used.
	CacheTTL time.Duration
	// MaxStaleness (IRI_ACCOUNT_DIRECTORY_MAX_STALENESS, default 120 s) is
	// how long an answer is used while the directory cannot be reached.
	MaxStaleness time.Duration
	// Required (IRI_ACCOUNT_DIRECTORY_REQUIRED, default false) refuses an
	// account with no record.
	Required bool
}

// SCIM serves the SCIM identities extension (IRI_SCIM_*).
type SCIM struct {
	// Enable (IRI_SCIM_ENABLE, default false) serves /scim/v2/Users.
	Enable bool
	// ClientsFile (IRI_SCIM_CLIENTS_FILE) lists the clients: one
	// "<name> <sha256 of the bearer secret, hex>" per line.
	ClientsFile string
}

func (r *reader) links() Links {
	l := Links{
		SessionMaxAge: r.seconds("IRI_LINK_SESSION_MAX_AGE", 900),
		CacheTTL:      r.seconds("IRI_LINK_CACHE_TTL", 30),
		Store:         strings.ToLower(r.str("IRI_IDENTITY_STORE", IdentityStoreHTCondorDB)),
	}
	if l.Store != IdentityStoreHTCondorDB && l.Store != IdentityStoreMemory {
		r.errf("IRI_IDENTITY_STORE", "must be htcondordb or memory, not %q", l.Store)
	}
	return l
}

// LinksUsed reports whether anything reads or writes identity links: a
// provider with IRI_AUTH_<p>_LINKS, or the SCIM identities extension.
func (c *Config) LinksUsed() bool {
	if c.SCIM.Enable {
		return true
	}
	for _, ap := range c.AuthProviders {
		if ap.Links {
			return true
		}
	}
	return false
}

func (r *reader) directory(c *Config) Directory {
	d := Directory{
		Kind:         strings.ToLower(r.str("IRI_ACCOUNT_DIRECTORY", DirectorySchedd)),
		URL:          strings.TrimRight(r.str("IRI_ACCOUNT_DIRECTORY_URL", ""), "/"),
		TokenFile:    r.str("IRI_ACCOUNT_DIRECTORY_TOKEN_FILE", ""),
		CAFile:       r.str("IRI_ACCOUNT_DIRECTORY_CA_FILE", ""),
		Fallback:     strings.ToLower(r.str("IRI_ACCOUNT_DIRECTORY_FALLBACK", DirectorySchedd)),
		Check:        r.boolean("IRI_ACCOUNT_DIRECTORY_CHECK", true),
		CacheTTL:     r.seconds("IRI_ACCOUNT_DIRECTORY_CACHE_TTL", 30),
		MaxStaleness: r.seconds("IRI_ACCOUNT_DIRECTORY_MAX_STALENESS", 120),
		Required:     r.boolean("IRI_ACCOUNT_DIRECTORY_REQUIRED", false),
	}
	switch d.Kind {
	case DirectorySchedd:
		for _, k := range []string{"IRI_ACCOUNT_DIRECTORY_URL", "IRI_ACCOUNT_DIRECTORY_TOKEN_FILE", "IRI_ACCOUNT_DIRECTORY_CA_FILE"} {
			if v, _ := r.raw(k); v != "" {
				c.Warnings = append(c.Warnings, k+" is read only with IRI_ACCOUNT_DIRECTORY = scim")
			}
		}
	case DirectorySCIM:
		r.required("IRI_ACCOUNT_DIRECTORY_URL", d.URL)
		if d.URL != "" {
			r.httpURL("IRI_ACCOUNT_DIRECTORY_URL", d.URL)
		}
		r.required("IRI_ACCOUNT_DIRECTORY_TOKEN_FILE", d.TokenFile)
		for k, v := range map[string]string{"IRI_ACCOUNT_DIRECTORY_TOKEN_FILE": d.TokenFile, "IRI_ACCOUNT_DIRECTORY_CA_FILE": d.CAFile} {
			if v != "" && !filepath.IsAbs(v) {
				r.errf(k, "%q is not an absolute path", v)
			}
		}
	default:
		r.errf("IRI_ACCOUNT_DIRECTORY", "must be schedd or scim, not %q", d.Kind)
	}
	if d.Fallback != DirectorySchedd && d.Fallback != FallbackNone {
		r.errf("IRI_ACCOUNT_DIRECTORY_FALLBACK", "must be schedd or none, not %q", d.Fallback)
	}
	if d.MaxStaleness < d.CacheTTL {
		r.errf("IRI_ACCOUNT_DIRECTORY_MAX_STALENESS", "%d s is shorter than IRI_ACCOUNT_DIRECTORY_CACHE_TTL (%d s)",
			int(d.MaxStaleness/time.Second), int(d.CacheTTL/time.Second))
	}
	return d
}

func (r *reader) scim() SCIM {
	s := SCIM{
		Enable:      r.boolean("IRI_SCIM_ENABLE", false),
		ClientsFile: r.str("IRI_SCIM_CLIENTS_FILE", ""),
	}
	if s.Enable {
		r.required("IRI_SCIM_CLIENTS_FILE", s.ClientsFile)
	}
	if s.ClientsFile != "" && !filepath.IsAbs(s.ClientsFile) {
		r.errf("IRI_SCIM_CLIENTS_FILE", "%q is not an absolute path", s.ClientsFile)
	}
	return s
}

// linkKnobs checks a provider's IRI_AUTH_<p>_LINK_* knobs (package auth
// reads them).
func (r *reader) linkKnobs(ap AuthProvider) {
	if v, _ := r.raw(ap.Knob("LINK_MAX_AGE")); v != "" {
		r.seconds(ap.Knob("LINK_MAX_AGE"), 300)
	}
	r.boolean(ap.Knob("LINK_REQUIRE_AUTH_TIME"), true)
	id := r.str(ap.Knob("LINK_CLIENT_ID"), "")
	secret := r.str(ap.Knob("LINK_CLIENT_SECRET_FILE"), "")
	switch {
	case secret != "" && id == "":
		r.errf(ap.Knob("LINK_CLIENT_SECRET_FILE"), "is set but %s is not", ap.Knob("LINK_CLIENT_ID"))
	case secret != "" && !filepath.IsAbs(secret):
		r.errf(ap.Knob("LINK_CLIENT_SECRET_FILE"), "%q is not an absolute path", secret)
	}
}
