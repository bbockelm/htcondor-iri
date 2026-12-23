package config

import (
	"slices"
	"strings"
)

// IRI_USER_CREDENTIALS values.
const (
	// UserCredentialsIssuer: the server's own SciTokens issuer, which the
	// schedd's host trusts through a CERTIFICATE_MAPFILE line.
	UserCredentialsIssuer = "issuer"
	// UserCredentialsHTCondorAPI: each user's grant, given at web login
	// through htcondor-api, whose access tokens are IDTOKENs signed by the
	// schedd's host.
	UserCredentialsHTCondorAPI = "htcondor-api"
)

// HTCondorAPIGrantScopes are IRI_WEB_SCOPES' default with
// IRI_USER_CREDENTIALS = htcondor-api: a refresh token, IDTOKEN access
// tokens, and the levels the server acts at.
var HTCondorAPIGrantScopes = []string{"openid", "offline_access", HTCondorAPIIDTokenScope, "condor:/READ", "condor:/WRITE"}

// HTCondorAPIIDTokenScope asks htcondor-api for IDTOKEN access tokens.
const HTCondorAPIIDTokenScope = "htcondor:idtoken"

// GrantsFromHTCondorAPI reports whether users' credentials are the grants
// they give through htcondor-api.
func (c *Config) GrantsFromHTCondorAPI() bool {
	return c.Topology == TopologyRemote && c.UserCredentials == UserCredentialsHTCondorAPI
}

func (r *reader) userCredentials(c *Config) string {
	v := strings.ToLower(r.str("IRI_USER_CREDENTIALS", UserCredentialsIssuer))
	switch {
	case v != UserCredentialsIssuer && v != UserCredentialsHTCondorAPI:
		r.errf("IRI_USER_CREDENTIALS", "must be %s or %s, not %q", UserCredentialsIssuer, UserCredentialsHTCondorAPI, v)
		return UserCredentialsIssuer
	case v != UserCredentialsIssuer && c.Topology != TopologyRemote:
		c.Warnings = append(c.Warnings, "IRI_USER_CREDENTIALS is read only with IRI_TOPOLOGY = REMOTE; co-located, the server signs IDTOKENs itself")
		return UserCredentialsIssuer
	}
	return v
}

// checkGrantMode checks what IRI_USER_CREDENTIALS = htcondor-api needs:
// browser login through an htcondor_api provider, which is how users give
// their grants.
func (r *reader) checkGrantMode(c *Config) {
	if !c.GrantsFromHTCondorAPI() {
		return
	}
	var web *AuthProvider
	for i := range c.AuthProviders {
		if strings.EqualFold(c.AuthProviders[i].Name, c.Web.Provider) {
			web = &c.AuthProviders[i]
		}
	}
	switch {
	case c.Backend == BackendCE:
		r.errf("IRI_USER_CREDENTIALS", "htcondor-api is supported only with IRI_BACKEND = AP")
		return
	case !c.Web.Enable:
		r.errf("IRI_USER_CREDENTIALS", "htcondor-api needs IRI_WEB_ENABLE = true: users connect their accounts by logging in to the web interface")
		return
	case web == nil || web.Type != AuthHTCondorAPI:
		r.errf("IRI_USER_CREDENTIALS", "htcondor-api needs IRI_WEB_PROVIDER to name an htcondor_api provider")
		return
	}
	if c.Links.Store == IdentityStoreMemory {
		c.Warnings = append(c.Warnings, "IRI_IDENTITY_STORE = memory: users' htcondor-api grants are kept in memory and lost at a restart; users then log in again")
	}
	if slices.Contains(c.Web.Scopes, HTCondorAPIIdentityScope) {
		r.errf("IRI_WEB_SCOPES", "%s grants no access to the account; with IRI_USER_CREDENTIALS = htcondor-api leave IRI_WEB_SCOPES unset (default %s)",
			HTCondorAPIIdentityScope, strings.Join(HTCondorAPIGrantScopes, " "))
		return
	}
	for _, want := range []string{"offline_access", HTCondorAPIIDTokenScope} {
		if !slices.Contains(c.Web.Scopes, want) {
			c.Warnings = append(c.Warnings, "IRI_WEB_SCOPES lacks "+want+": with IRI_USER_CREDENTIALS = htcondor-api the login needs it to give the server a grant")
		}
	}
}
