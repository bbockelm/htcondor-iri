package config

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func remote() params {
	return with(minimal(), "IRI_TOPOLOGY", "REMOTE", "IRI_SCHEDD_NAME", "ap.example.org",
		"IRI_PUBLIC_URL", "https://iri.example.org")
}

func TestIssuerDefaults(t *testing.T) {
	c, err := FromParams(remote())
	if err != nil {
		t.Fatal(err)
	}
	is := c.Issuer
	if is.URL != "https://iri.example.org/issuer" || is.Audience != "ap.example.org" ||
		is.TokenLifetime != 20*time.Minute || is.KeyLead != 15*time.Minute || is.ServiceUser != "htcondor-iri" {
		t.Errorf("defaults = %+v", is)
	}
	if is.KeyRetain() != 25*time.Minute {
		t.Errorf("retain = %v", is.KeyRetain())
	}
	if is.Algorithm != "RS256" || !slices.Equal(is.Standby, []string{"ML-DSA-44"}) ||
		!slices.Equal(is.Algorithms(), []string{"RS256", "ML-DSA-44"}) {
		t.Errorf("algorithms = %s + %v", is.Algorithm, is.Standby)
	}
	// A schedd named name@host gives the host as the audience.
	c, err = FromParams(with(remote(), "IRI_SCHEDD_NAME", "iri@ap2.example.org"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Issuer.Audience != "ap2.example.org" {
		t.Errorf("audience = %q", c.Issuer.Audience)
	}
}

func TestIssuerExplicit(t *testing.T) {
	c, err := FromParams(with(remote(),
		"IRI_ISSUER_URL", "https://other.example.org:8443/iss/",
		"IRI_ISSUER_AUDIENCE", "ANY",
		"IRI_ISSUER_TOKEN_LIFETIME", "600",
		"IRI_ISSUER_KEY_LEAD", "60",
		"IRI_ISSUER_ALGORITHM", "es256",
		"IRI_ISSUER_STANDBY_ALGORITHMS", "RS256, ml-dsa-65 ES256,RS256",
		"IRI_SERVICE_USER", "irisvc"))
	if err != nil {
		t.Fatal(err)
	}
	is := c.Issuer
	if is.URL != "https://other.example.org:8443/iss" || is.Audience != "ANY" ||
		is.TokenLifetime != 10*time.Minute || is.KeyLead != time.Minute || is.ServiceUser != "irisvc" {
		t.Errorf("issuer = %+v", is)
	}
	if is.Algorithm != "ES256" || !slices.Equal(is.Standby, []string{"RS256", "ML-DSA-65"}) {
		t.Errorf("algorithms = %s + %v", is.Algorithm, is.Standby)
	}
}

func TestIssuerRefusals(t *testing.T) {
	for _, tc := range []struct {
		name string
		p    params
		knob string
	}{
		{"no url", with(remote(), "IRI_PUBLIC_URL", ""), "IRI_ISSUER_URL"},
		{"http url", with(remote(), "IRI_ISSUER_URL", "http://iri.example.org/issuer"), "IRI_ISSUER_URL"},
		{"query", with(remote(), "IRI_ISSUER_URL", "https://iri.example.org/issuer?x=1"), "IRI_ISSUER_URL"},
		{"under api", with(remote(), "IRI_ISSUER_URL", "https://iri.example.org/api/v2/issuer"), "IRI_ISSUER_URL"},
		{"public url is http", with(remote(), "IRI_PUBLIC_URL", "http://iri.example.org"), "IRI_ISSUER_URL"},
		{"no audience", with(remote(), "IRI_SCHEDD_NAME", "", "IRI_SCHEDD_ADDRESS", "<10.0.0.1:9618>"), "IRI_ISSUER_AUDIENCE"},
		{"algorithm", with(remote(), "IRI_ISSUER_ALGORITHM", "HS256"), "IRI_ISSUER_ALGORITHM"},
		{"standby", with(remote(), "IRI_ISSUER_STANDBY_ALGORITHMS", "RS256 ES384"), "IRI_ISSUER_STANDBY_ALGORITHMS"},
		{"lifetime", with(remote(), "IRI_ISSUER_TOKEN_LIFETIME", "0"), "IRI_ISSUER_TOKEN_LIFETIME"},
		{"lead", with(remote(), "IRI_ISSUER_KEY_LEAD", "soon"), "IRI_ISSUER_KEY_LEAD"},
		{"service user", with(remote(), "IRI_SERVICE_USER", "svc@example.org"), "IRI_SERVICE_USER"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := FromParams(tc.p)
			if err == nil || !strings.Contains(err.Error(), tc.knob) {
				t.Fatalf("err = %v, want one naming %s", err, tc.knob)
			}
		})
	}
}

// The issuer knobs are not required co-located.
func TestIssuerIgnoredColocated(t *testing.T) {
	c, err := FromParams(minimal())
	if err != nil {
		t.Fatal(err)
	}
	if c.Issuer.URL != "" || c.Issuer.Audience != "" {
		t.Errorf("issuer = %+v", c.Issuer)
	}
}
