package config

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// webParams is a minimal configuration with the web interface on.
func webParams(kv ...string) params {
	base := with(minimal(),
		"IRI_PUBLIC_URL", "https://iri.example.org",
		"IRI_AUTH_PROVIDERS", "amsc cilogon",
		"IRI_AUTH_amsc_TYPE", "amsc_keycard",
		"IRI_AUTH_amsc_ISSUER", "https://keycard.example.org",
		"IRI_AUTH_amsc_AUDIENCE", "https://iri.example.org",
		"IRI_AUTH_amsc_PROJECT_MAP", "/etc/htcondor-iri/amsc.json",
		"IRI_AUTH_cilogon_TYPE", "oidc",
		"IRI_AUTH_cilogon_ISSUER", "https://cilogon.org",
		"IRI_AUTH_cilogon_AUDIENCE", "cilogon:/client_id/abc",
		"IRI_AUTH_cilogon_MAPFILE", "/etc/htcondor-iri/cilogon.map",
		"IRI_WEB_ENABLE", "true",
		"IRI_WEB_PROVIDER", "CILogon",
		"IRI_WEB_CLIENT_ID", "cilogon:/client_id/web",
	)
	return with(base, kv...)
}

func TestWebDefaults(t *testing.T) {
	c, err := FromParams(minimal())
	if err != nil {
		t.Fatal(err)
	}
	w := c.Web
	if w.Enable {
		t.Error("web interface on by default")
	}
	if !slices.Equal(w.Scopes, []string{"openid"}) || w.SessionLifetime != 8*time.Hour || w.ActivityWindow != 14*24*time.Hour {
		t.Errorf("defaults %+v", w)
	}
}

func TestWebEnabled(t *testing.T) {
	c, err := FromParams(webParams(
		"IRI_WEB_CLIENT_SECRET_FILE", "/etc/htcondor-iri/web-secret",
		"IRI_WEB_SCOPES", "openid, email org.cilogon.userinfo",
		"IRI_WEB_ADMINS", "alice, ops.admin",
		"IRI_WEB_SESSION_LIFETIME", "3600",
		"IRI_WEB_ACTIVITY_WINDOW", "86400",
	))
	if err != nil {
		t.Fatal(err)
	}
	w := c.Web
	if !w.Enable || w.Provider != "cilogon" || w.ClientID != "cilogon:/client_id/web" || w.ClientSecretFile != "/etc/htcondor-iri/web-secret" {
		t.Errorf("web %+v", w)
	}
	if !slices.Equal(w.Scopes, []string{"openid", "email", "org.cilogon.userinfo"}) {
		t.Errorf("scopes %q", w.Scopes)
	}
	if !slices.Equal(c.Admins, []string{"alice", "ops.admin"}) {
		t.Errorf("admins %q", c.Admins)
	}
	if w.SessionLifetime != time.Hour || w.ActivityWindow != 24*time.Hour {
		t.Errorf("durations %v %v", w.SessionLifetime, w.ActivityWindow)
	}
	if got := w.RedirectURL(c.PublicURL); got != "https://iri.example.org/login/callback" {
		t.Errorf("redirect %q", got)
	}
}

func TestWebLoopbackHTTP(t *testing.T) {
	for _, u := range []string{"http://localhost:8443", "http://127.0.0.1:18480", "http://[::1]:8443"} {
		if _, err := FromParams(webParams("IRI_PUBLIC_URL", u)); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
}

func TestWebRefusals(t *testing.T) {
	cases := []struct {
		name string
		kv   []string
		knob string
	}{
		{"no provider", []string{"IRI_WEB_PROVIDER", ""}, "IRI_WEB_PROVIDER"},
		{"unknown provider", []string{"IRI_WEB_PROVIDER", "github"}, "IRI_WEB_PROVIDER"},
		{"amsc provider", []string{"IRI_WEB_PROVIDER", "amsc"}, "IRI_WEB_PROVIDER"},
		{"no client id", []string{"IRI_WEB_CLIENT_ID", ""}, "IRI_WEB_CLIENT_ID"},
		{"relative secret", []string{"IRI_WEB_CLIENT_SECRET_FILE", "secret"}, "IRI_WEB_CLIENT_SECRET_FILE"},
		{"no openid scope", []string{"IRI_WEB_SCOPES", "email profile"}, "IRI_WEB_SCOPES"},
		{"bad admin", []string{"IRI_WEB_ADMINS", "alice bob;rm"}, "IRI_WEB_ADMINS"},
		{"bad lifetime", []string{"IRI_WEB_SESSION_LIFETIME", "0"}, "IRI_WEB_SESSION_LIFETIME"},
		{"bad window", []string{"IRI_WEB_ACTIVITY_WINDOW", "a week"}, "IRI_WEB_ACTIVITY_WINDOW"},
		{"no public url", []string{"IRI_PUBLIC_URL", ""}, "IRI_PUBLIC_URL"},
		{"public url with path", []string{"IRI_PUBLIC_URL", "https://gw.example.org/iri"}, "IRI_PUBLIC_URL"},
		{"plain http", []string{"IRI_PUBLIC_URL", "http://iri.example.org"}, "IRI_PUBLIC_URL"},
		{"bad enable", []string{"IRI_WEB_ENABLE", "maybe"}, "IRI_WEB_ENABLE"},
		{"keys without discovery", []string{"IRI_AUTH_cilogon_JWKS_URL", "https://cilogon.org/oauth2/certs"}, "IRI_WEB_PROVIDER"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := FromParams(webParams(tc.kv...))
			var ce *Error
			if !errors.As(err, &ce) {
				t.Fatalf("err = %v, want a configuration error", err)
			}
			if len(ce.Problems) != 1 || !strings.HasPrefix(ce.Problems[0], tc.knob+":") {
				t.Errorf("problems %q, want exactly one naming %s", ce.Problems, tc.knob)
			}
		})
	}
}

// With the web interface off, its knobs are not checked beyond their
// syntax: a deployment can keep them in place while it is off.
func TestWebDisabledIgnoresProvider(t *testing.T) {
	if _, err := FromParams(webParams("IRI_WEB_ENABLE", "false", "IRI_WEB_PROVIDER", "nope", "IRI_PUBLIC_URL", "")); err != nil {
		t.Fatal(err)
	}
}

// TestWebProviderWithDiscovery: JWKS_URL is fine beside a DISCOVERY_URL,
// which names the endpoints browser login needs.
func TestWebProviderWithDiscovery(t *testing.T) {
	_, err := FromParams(webParams(
		"IRI_AUTH_cilogon_JWKS_URL", "https://cilogon.org/oauth2/certs",
		"IRI_AUTH_cilogon_DISCOVERY_URL", "https://cilogon.org/.well-known/openid-configuration"))
	if err != nil {
		t.Fatal(err)
	}
}

func TestAdmins(t *testing.T) {
	cases := []struct {
		name    string
		kv      []string
		want    []string
		warning string
	}{
		{"none", nil, nil, ""},
		{"IRI_ADMINS", []string{"IRI_ADMINS", "alice, ops"}, []string{"alice", "ops"}, ""},
		{"former name", []string{"IRI_WEB_ADMINS", "ops"}, []string{"ops"}, "IRI_WEB_ADMINS is deprecated"},
		{"both", []string{"IRI_ADMINS", "alice", "IRI_WEB_ADMINS", "ops"}, []string{"alice"}, "IRI_WEB_ADMINS is ignored"},
	}
	for _, c := range cases {
		cfg, err := FromParams(with(minimal(), c.kv...))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if !slices.Equal(cfg.Admins, c.want) {
			t.Errorf("%s: admins %q, want %q", c.name, cfg.Admins, c.want)
		}
		warned := ""
		for _, w := range cfg.Warnings {
			if strings.Contains(w, "IRI_WEB_ADMINS") {
				warned = w
			}
		}
		if (c.warning == "") != (warned == "") || !strings.Contains(warned, c.warning) {
			t.Errorf("%s: warning %q, want %q", c.name, warned, c.warning)
		}
	}
	// Applies without the web interface.
	if _, err := FromParams(with(minimal(), "IRI_ADMINS", "alice bob;rm")); err == nil || !strings.Contains(err.Error(), "IRI_ADMINS") {
		t.Errorf("bad IRI_ADMINS: %v", err)
	}
}

// TestWebHTCondorAPIScopes: an htcondor_api login asks for
// htcondor:identity by default; openid alone is accepted (htcondor-api
// releases without the scope), and htcondor:identity with any scope but
// openid is refused, as htcondor-api refuses it.
func TestWebHTCondorAPIScopes(t *testing.T) {
	site := func(kv ...string) params {
		return webParams(append([]string{
			"IRI_AUTH_PROVIDERS", "amsc cilogon site",
			"IRI_AUTH_site_TYPE", "htcondor_api",
			"IRI_AUTH_site_ISSUER", "https://ap.example.org",
			"IRI_WEB_PROVIDER", "site",
			"IRI_WEB_SCOPES", "",
		}, kv...)...)
	}
	cases := 0
	for scopes, want := range map[string][]string{
		"":                         {"htcondor:identity"},
		"openid":                   {"openid"},
		"htcondor:identity openid": {"htcondor:identity", "openid"},
	} {
		cases++
		c, err := FromParams(site("IRI_WEB_SCOPES", scopes))
		if err != nil {
			t.Errorf("IRI_WEB_SCOPES %q: %v", scopes, err)
			continue
		}
		if !slices.Equal(c.Web.Scopes, want) {
			t.Errorf("IRI_WEB_SCOPES %q: scopes %q, want %q", scopes, c.Web.Scopes, want)
		}
	}
	for _, scopes := range []string{"htcondor:identity mcp:read", "openid htcondor:identity email"} {
		cases++
		_, err := FromParams(site("IRI_WEB_SCOPES", scopes))
		var ce *Error
		if !errors.As(err, &ce) || len(ce.Problems) != 1 || !strings.HasPrefix(ce.Problems[0], "IRI_WEB_SCOPES:") {
			t.Errorf("IRI_WEB_SCOPES %q: %v, want one problem naming IRI_WEB_SCOPES", scopes, err)
		}
	}
	if cases != 5 {
		t.Fatalf("%d cases", cases)
	}
}
