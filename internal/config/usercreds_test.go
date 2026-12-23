package config

import (
	"slices"
	"strings"
	"testing"
)

// grantParams is a REMOTE configuration whose users connect through an
// htcondor_api web login.
func grantParams(kv ...string) params {
	base := with(remote(),
		"IRI_USER_CREDENTIALS", "htcondor-api",
		"IRI_AUTH_PROVIDERS", "site",
		"IRI_AUTH_site_TYPE", "htcondor_api",
		"IRI_AUTH_site_ISSUER", "https://ap.example.org",
		"IRI_WEB_ENABLE", "true",
		"IRI_WEB_PROVIDER", "site",
		"IRI_WEB_CLIENT_ID", "iri",
	)
	return with(base, kv...)
}

func hasWarning(c *Config, sub string) bool {
	return slices.ContainsFunc(c.Warnings, func(w string) bool { return strings.Contains(w, sub) })
}

// TestUserCredentials: the default is the issuer; htcondor-api needs an
// htcondor_api web login, asks for the grant's scopes, and needs no
// issuer settings.
func TestUserCredentials(t *testing.T) {
	c, err := FromParams(remote())
	if err != nil || c.UserCredentials != UserCredentialsIssuer || c.GrantsFromHTCondorAPI() {
		t.Fatalf("default: %q %v", c.UserCredentials, err)
	}
	// A schedd name with no host gives the issuer no audience, which this
	// mode does not need.
	p := grantParams("IRI_SCHEDD_NAME", "schedd@")
	c, err = FromParams(p)
	if err != nil {
		t.Fatal(err)
	}
	if !c.GrantsFromHTCondorAPI() || !slices.Equal(c.Web.Scopes, HTCondorAPIGrantScopes) || c.ServiceUser != "htcondor-iri" {
		t.Errorf("htcondor-api: grants %v, scopes %q, service user %q", c.GrantsFromHTCondorAPI(), c.Web.Scopes, c.ServiceUser)
	}

	n := 0
	for _, tc := range []struct {
		name string
		p    params
		want string
	}{
		{"bad value", with(remote(), "IRI_USER_CREDENTIALS", "mapfile"), "IRI_USER_CREDENTIALS"},
		{"no web", grantParams("IRI_WEB_ENABLE", "false"), "IRI_USER_CREDENTIALS"},
		{"oidc web login", with(grantParams(), "IRI_AUTH_PROVIDERS", "site cilogon", "IRI_AUTH_cilogon_TYPE", "oidc",
			"IRI_AUTH_cilogon_ISSUER", "https://cilogon.org", "IRI_AUTH_cilogon_AUDIENCE", "x", "IRI_AUTH_cilogon_MAPFILE", "/m",
			"IRI_WEB_PROVIDER", "cilogon"), "IRI_USER_CREDENTIALS"},
		{"identity scope", grantParams("IRI_WEB_SCOPES", "htcondor:identity"), "IRI_WEB_SCOPES"},
		{"ce backend", grantParams("IRI_BACKEND", "CE"), "supported only with IRI_BACKEND = AP"},
	} {
		n++
		_, err := FromParams(tc.p)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want an error naming %s", tc.name, err, tc.want)
		}
	}

	c, err = FromParams(grantParams("IRI_WEB_SCOPES", "openid condor:/READ", "IRI_IDENTITY_STORE", "memory"))
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"lacks offline_access", "lacks htcondor:idtoken", "IRI_IDENTITY_STORE = memory"} {
		n++
		if !hasWarning(c, w) {
			t.Errorf("no warning %q in %q", w, c.Warnings)
		}
	}
	c, err = FromParams(with(minimal(), "IRI_USER_CREDENTIALS", "htcondor-api"))
	n++
	if err != nil || c.UserCredentials != UserCredentialsIssuer || !hasWarning(c, "IRI_USER_CREDENTIALS is read only") {
		t.Errorf("co-located: %q %v %q", c.UserCredentials, err, c.Warnings)
	}
	if n != 9 {
		t.Fatalf("%d cases", n)
	}
}
