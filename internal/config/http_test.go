package config

import (
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestHTTPKnobs(t *testing.T) {
	c, err := FromParams(minimal())
	if err != nil {
		t.Fatal(err)
	}
	if want := (HTTP{MaxRequestBytes: 1 << 20, ReadTimeout: 5 * time.Minute, WriteTimeout: 5 * time.Minute, IdleTimeout: 2 * time.Minute}); c.HTTP != want {
		t.Errorf("defaults %+v, want %+v", c.HTTP, want)
	}
	c, err = FromParams(with(minimal(), "IRI_MAX_REQUEST_BYTES", "4096", "IRI_HTTP_READ_TIMEOUT", "10",
		"IRI_HTTP_WRITE_TIMEOUT", "20", "IRI_HTTP_IDLE_TIMEOUT", "30"))
	if err != nil {
		t.Fatal(err)
	}
	if want := (HTTP{MaxRequestBytes: 4096, ReadTimeout: 10 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: 30 * time.Second}); c.HTTP != want {
		t.Errorf("set %+v, want %+v", c.HTTP, want)
	}
	_, err = FromParams(with(minimal(), "IRI_MAX_REQUEST_BYTES", "0", "IRI_HTTP_WRITE_TIMEOUT", "soon"))
	var ce *Error
	if !errors.As(err, &ce) || len(ce.Problems) != 2 {
		t.Errorf("err = %v, want two problems", err)
	}
}

func TestTrustedProxies(t *testing.T) {
	c, err := FromParams(minimal())
	if err != nil {
		t.Fatal(err)
	}
	if len(c.TrustedProxies) != 0 {
		t.Errorf("default %v, want none", c.TrustedProxies)
	}
	c, err = FromParams(with(minimal(), "IRI_TRUSTED_PROXIES", "127.0.0.1, 10.0.0.0/8 ::1\tfd00::/8"))
	if err != nil {
		t.Fatal(err)
	}
	want := []netip.Prefix{
		netip.MustParsePrefix("127.0.0.1/32"), netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("::1/128"), netip.MustParsePrefix("fd00::/8"),
	}
	if !slices.Equal(c.TrustedProxies, want) {
		t.Errorf("parsed %v, want %v", c.TrustedProxies, want)
	}
	if len(c.Warnings) != 2 {
		t.Errorf("warnings %q, want only the minimal configuration's two", c.Warnings)
	}

	_, err = FromParams(with(minimal(), "IRI_TRUSTED_PROXIES", "proxy.example.org, 10.1.2.3/8, fe80::1%eth0, 10.0.0.0/33"))
	var ce *Error
	if !errors.As(err, &ce) || len(ce.Problems) != 4 {
		t.Fatalf("err = %v, want four problems", err)
	}
	for _, p := range ce.Problems {
		if !strings.HasPrefix(p, "IRI_TRUSTED_PROXIES: ") {
			t.Errorf("problem %q does not name the knob", p)
		}
	}

	c, err = FromParams(with(minimal(), "IRI_TRUSTED_PROXIES", "127.0.0.1", "IRI_PUBLIC_URL", "https://iri.example.org"))
	if err != nil {
		t.Fatal(err)
	}
	// With IRI_PUBLIC_URL set, the proxies still name the client the rate
	// limits count, so the knob is not idle and earns no warning.
	if slices.ContainsFunc(c.Warnings, func(w string) bool { return strings.Contains(w, "IRI_TRUSTED_PROXIES") }) {
		t.Errorf("warnings %q mention IRI_TRUSTED_PROXIES", c.Warnings)
	}
	if len(c.TrustedProxies) != 1 {
		t.Errorf("parsed %v, want one network", c.TrustedProxies)
	}
}
