package config

import (
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Web configures the browser interface (IRI_WEB_*): login through one of
// the oidc authentication providers, a user's own activity, the admin
// views, the documentation and the API reference.
type Web struct {
	// Enable (IRI_WEB_ENABLE, default false) serves the web interface
	// beside the API. Off, every path outside the API answers as before.
	Enable bool
	// Provider (IRI_WEB_PROVIDER) names the IRI_AUTH_PROVIDERS entry, of
	// type oidc or htcondor_api, that browsers log in through. An oidc
	// provider's issuer, keys, CA file and mapfile are the ones bearer
	// tokens use.
	Provider string
	// ClientID (IRI_WEB_CLIENT_ID) is the OAuth2 client registered with
	// the provider's issuer for this server; ID tokens are accepted only
	// with this audience. Its redirect URL is <IRI_PUBLIC_URL>/login/callback.
	ClientID string
	// ClientSecretFile (IRI_WEB_CLIENT_SECRET_FILE) holds the client's
	// secret. Empty: a public client (PKCE alone).
	ClientSecretFile string
	// Scopes (IRI_WEB_SCOPES) are requested at login: default openid, or
	// htcondor:identity with an htcondor_api provider, or
	// HTCondorAPIGrantScopes with IRI_USER_CREDENTIALS = htcondor-api.
	Scopes []string
	// SessionLifetime (IRI_WEB_SESSION_LIFETIME, seconds, default 28800)
	// is how long a login lasts.
	SessionLifetime time.Duration
	// ActivityWindow (IRI_WEB_ACTIVITY_WINDOW, seconds, default 1209600)
	// is how far back the activity pages read history.
	ActivityWindow time.Duration
}

// HTCondorAPIIdentityScope is IRI_WEB_SCOPES' default with an
// htcondor_api web provider.
const HTCondorAPIIdentityScope = "htcondor:identity"

// LinkRedirectURL is the browser-link callback registered with an
// external issuer's link client.
func (w Web) LinkRedirectURL(publicURL string) string {
	return strings.TrimRight(publicURL, "/") + "/link/callback"
}

// RedirectURL is the login callback registered with the issuer.
func (w Web) RedirectURL(publicURL string) string {
	return strings.TrimRight(publicURL, "/") + "/login/callback"
}

func (r *reader) web(c *Config) Web {
	w := Web{
		Enable:           r.boolean("IRI_WEB_ENABLE", false),
		Provider:         r.str("IRI_WEB_PROVIDER", ""),
		ClientID:         r.str("IRI_WEB_CLIENT_ID", ""),
		ClientSecretFile: r.str("IRI_WEB_CLIENT_SECRET_FILE", ""),
		Scopes:           splitList(r.str("IRI_WEB_SCOPES", "openid")),
		SessionLifetime:  r.seconds("IRI_WEB_SESSION_LIFETIME", 28800),
		ActivityWindow:   r.seconds("IRI_WEB_ACTIVITY_WINDOW", 1209600),
	}
	if !w.Enable {
		return w
	}
	var webType AuthType
	if w.Provider == "" {
		r.errf("IRI_WEB_PROVIDER", "is required with IRI_WEB_ENABLE (an oidc or htcondor_api entry of IRI_AUTH_PROVIDERS)")
	} else {
		var found *AuthProvider
		for i := range c.AuthProviders {
			if strings.EqualFold(c.AuthProviders[i].Name, w.Provider) {
				found = &c.AuthProviders[i]
			}
		}
		switch {
		case found == nil:
			r.errf("IRI_WEB_PROVIDER", "%q is not an entry of IRI_AUTH_PROVIDERS", w.Provider)
		case found.Type == AuthHTCondorAPI:
			w.Provider, webType = found.Name, AuthHTCondorAPI
		case found.Type != AuthOIDC:
			r.errf("IRI_WEB_PROVIDER", "%q is of type %s; browser login needs an oidc or htcondor_api provider", w.Provider, found.Type)
		case r.str(found.Knob("JWKS_URL"), "") != "" && r.str(found.Knob("DISCOVERY_URL"), "") == "":
			r.errf("IRI_WEB_PROVIDER", "%q has %s and no %s: browser login needs the discovery document's authorization and token endpoints",
				w.Provider, found.Knob("JWKS_URL"), found.Knob("DISCOVERY_URL"))
		default:
			w.Provider, webType = found.Name, AuthOIDC
		}
	}
	r.required("IRI_WEB_CLIENT_ID", w.ClientID)
	if w.ClientSecretFile != "" && !filepath.IsAbs(w.ClientSecretFile) {
		r.errf("IRI_WEB_CLIENT_SECRET_FILE", "%q is not an absolute path", w.ClientSecretFile)
	}
	hasOpenID := false
	for _, s := range w.Scopes {
		hasOpenID = hasOpenID || s == "openid"
	}
	scopesSet := r.str("IRI_WEB_SCOPES", "") != ""
	switch {
	case webType == AuthHTCondorAPI && !scopesSet && c.GrantsFromHTCondorAPI():
		// The grant the server acts as the user with.
		w.Scopes = slices.Clone(HTCondorAPIGrantScopes)
	case webType == AuthHTCondorAPI && !scopesSet:
		// htcondor-api's identity scope: a token that answers whoami and
		// nothing else.
		w.Scopes = []string{HTCondorAPIIdentityScope}
	case webType == AuthOIDC && !hasOpenID:
		r.errf("IRI_WEB_SCOPES", "must include openid")
	case webType == AuthHTCondorAPI && slices.Contains(w.Scopes, HTCondorAPIIdentityScope):
		for _, s := range w.Scopes {
			if s != HTCondorAPIIdentityScope && s != "openid" {
				r.errf("IRI_WEB_SCOPES", "%s goes with no scope but openid; htcondor-api refuses a login asking for %s too", HTCondorAPIIdentityScope, s)
				break
			}
		}
	}
	switch u, err := url.Parse(c.PublicURL); {
	case c.PublicURL == "":
		r.errf("IRI_PUBLIC_URL", "is required with IRI_WEB_ENABLE: the login callback is registered with the issuer at <IRI_PUBLIC_URL>/login/callback")
	case err != nil:
	case u.Path != "" && u.Path != "/":
		r.errf("IRI_PUBLIC_URL", "%q: with IRI_WEB_ENABLE the server must be reached at the root of its host, not under a path", c.PublicURL)
	case u.Scheme != "https" && !loopback(u.Hostname()):
		r.errf("IRI_PUBLIC_URL", "%q: with IRI_WEB_ENABLE it must be https (session cookies are Secure); http is accepted only for localhost", c.PublicURL)
	}
	return w
}

// admins reads IRI_ADMINS, the local accounts allowed the admin
// operations of the API and the web interface's admin pages. IRI_WEB_ADMINS,
// its former name, is read when IRI_ADMINS is not set.
func (r *reader) admins(c *Config) []string {
	if r.p == nil {
		return nil
	}
	knob := "IRI_ADMINS"
	v, set := r.p.Get(knob)
	old, oldSet := r.p.Get("IRI_WEB_ADMINS")
	switch {
	case set && oldSet:
		c.Warnings = append(c.Warnings, "IRI_WEB_ADMINS is ignored: IRI_ADMINS is set")
	case oldSet:
		knob, v = "IRI_WEB_ADMINS", old
		c.Warnings = append(c.Warnings, "IRI_WEB_ADMINS is deprecated: rename it IRI_ADMINS")
	}
	list := splitList(strings.TrimSpace(v))
	for _, a := range list {
		if !accountRE.MatchString(a) {
			r.errf(knob, "%q is not a local account name", a)
		}
	}
	return list
}

// accountRE matches a local account name.
var accountRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`)

// loopback reports whether host names this machine (for development
// over plain http, where browsers still keep Secure cookies).
func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// splitList splits an HTCondor list value (commas and/or white space).
func splitList(s string) []string {
	return strings.FieldsFunc(s, func(c rune) bool { return c == ',' || c == ' ' || c == '\t' })
}
