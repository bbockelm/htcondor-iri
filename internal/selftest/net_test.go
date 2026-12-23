package selftest

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/bbockelm/htcondor-iri/store/keystore"
)

// idp is an OIDC provider's discovery document and key set, with a
// settable Date header.
type idp struct {
	srv      *httptest.Server
	issuer   string // the discovery document's issuer; default the URL
	jwksCode int
	keys     []jose.JSONWebKey
	date     time.Time
	fetches  int
}

func newIdP(t *testing.T) *idp {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p := &idp{jwksCode: http.StatusOK, date: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
		keys: []jose.JSONWebKey{{Key: &k.PublicKey, KeyID: "k1", Algorithm: "ES256", Use: "sig"}}}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.fetches++
		w.Header().Set("Date", p.date.Format(http.TimeFormat))
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			iss := p.issuer
			if iss == "" {
				iss = p.srv.URL
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": iss, "jwks_uri": p.srv.URL + "/jwks"})
		case "/jwks":
			w.WriteHeader(p.jwksCode)
			_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: p.keys})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func authEnv(t *testing.T, p *idp, mapfile string) Env {
	t.Helper()
	if mapfile == "" {
		mapfile = filepath.Join(t.TempDir(), "mapfile")
		if err := os.WriteFile(mapfile, []byte(`SCITOKENS "`+p.srv.URL+`,alice" alice`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	e := noHost(load(t, knobs("IRI_AUTH_PROVIDERS", "idp", "IRI_AUTH_idp_TYPE", "oidc",
		"IRI_AUTH_idp_ISSUER", p.srv.URL, "IRI_AUTH_idp_AUDIENCE", "https://iri.example.org", "IRI_AUTH_idp_MAPFILE", mapfile)))
	e.HTTPClient = func(string, time.Duration) (*http.Client, error) { return p.srv.Client(), nil }
	e.Now = func() time.Time { return p.date.Add(time.Second) }
	e.defaults()
	return e
}

func TestAuthProvider(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name   string
		mod    func(*idp, *Env)
		check  string
		status Status
		sub    string
	}{
		{"config", func(*idp, *Env) {}, "idp/config", Pass, "oidc provider"},
		{"discovery", func(*idp, *Env) {}, "idp/discovery", Pass, "answers"},
		{"jwks", func(*idp, *Env) {}, "idp/jwks", Pass, "1 signing keys"},
		{"clock", func(*idp, *Env) {}, "idp/clock", Pass, "within 1s"},
		{"skew warns", func(p *idp, e *Env) { e.Now = func() time.Time { return p.date.Add(10 * time.Second) } }, "idp/clock", Warn, "10s off"},
		{"skew fails", func(p *idp, e *Env) { e.Now = func() time.Time { return p.date.Add(-2 * time.Minute) } }, "idp/clock", Fail, "beyond the 30s leeway"},
		{"wrong issuer", func(p *idp, _ *Env) { p.issuer = "https://other.example.net" }, "idp/discovery", Fail, `names issuer "https://other.example.net"`},
		{"jwks down", func(p *idp, _ *Env) { p.jwksCode = http.StatusBadGateway }, "idp/jwks", Fail, "HTTP status 502"},
		{"no keys", func(p *idp, _ *Env) { p.keys = nil }, "idp/jwks", Fail, "no usable signing key"},
		{"unreachable", func(p *idp, _ *Env) { p.srv.Close() }, "idp/discovery", Fail, "discovery document"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := newIdP(t)
			e := authEnv(t, p, "")
			c.mod(p, &e)
			r := &Report{}
			checkAuth(ctx, r, &e)
			want(t, r, "auth", c.check, c.status, c.sub)
		})
	}

	t.Run("bad mapfile", func(t *testing.T) {
		p := newIdP(t)
		e := authEnv(t, p, filepath.Join(t.TempDir(), "missing"))
		r := &Report{}
		checkAuth(ctx, r, &e)
		want(t, r, "auth", "idp/config", Fail, "missing")
		if p.fetches != 0 {
			t.Errorf("fetched %d times after a configuration failure", p.fetches)
		}
	})
}

// certFiles writes a self-signed certificate for names, valid from nb to
// na, and its key.
func certFiles(t *testing.T, nb, na time.Time, names ...string) (string, string) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: nb, NotAfter: na, DNSNames: names, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	kd, err := x509.MarshalECPrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cf, kf := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(cf, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kf, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd}), 0o600); err != nil {
		t.Fatal(err)
	}
	return cf, kf
}

func TestTLS(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	day := 24 * time.Hour
	cases := []struct {
		name   string
		nb, na time.Duration
		host   string
		pub    string
		check  string
		status Status
		sub    string
	}{
		{"valid", -day, 90 * day, "iri.example.org", "https://iri.example.org", "validity", Pass, "valid until"},
		{"name", -day, 90 * day, "iri.example.org", "https://iri.example.org", "name", Pass, "names iri.example.org"},
		{"private CA", -day, 90 * day, "iri.example.org", "https://iri.example.org", "chain", Warn, `issued by "test CA"`},
		{"expiring", -day, 5 * day, "iri.example.org", "https://iri.example.org", "validity", Warn, "expires in 120h"},
		{"expired", -90 * day, -day, "iri.example.org", "https://iri.example.org", "validity", Fail, "expired"},
		{"not yet valid", day, 90 * day, "iri.example.org", "https://iri.example.org", "validity", Fail, "not valid until"},
		{"wrong host", -day, 90 * day, "other.example.net", "https://iri.example.org", "name", Fail, "does not name iri.example.org"},
		{"no public URL", -day, 90 * day, "iri.example.org", "", "name", Warn, "IRI_PUBLIC_URL is unset"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cf, kf := certFiles(t, now.Add(c.nb), now.Add(c.na), c.host)
			kv := []string{"IRI_TLS_CERTIFICATE_FILE", cf, "IRI_TLS_KEY_FILE", kf}
			if c.pub != "" {
				kv = append(kv, "IRI_PUBLIC_URL", c.pub)
			}
			e := noHost(load(t, knobs(kv...)))
			e.defaults()
			r := &Report{}
			checkTLS(ctx, r, &e)
			want(t, r, "tls", c.check, c.status, c.sub)
		})
	}

	t.Run("key mismatch", func(t *testing.T) {
		cf, _ := certFiles(t, now.Add(-day), now.Add(day), "iri.example.org")
		_, kf := certFiles(t, now.Add(-day), now.Add(day), "iri.example.org")
		e := noHost(load(t, knobs("IRI_TLS_CERTIFICATE_FILE", cf, "IRI_TLS_KEY_FILE", kf)))
		e.defaults()
		r := &Report{}
		checkTLS(ctx, r, &e)
		want(t, r, "tls", "certificate", Fail, "")
	})

	t.Run("plain HTTP", func(t *testing.T) {
		e := noHost(load(t, knobs("IRI_PUBLIC_URL", "http://iri.example.org")))
		e.defaults()
		r := &Report{}
		checkTLS(ctx, r, &e)
		want(t, r, "tls", "listener", Warn, "in the clear")
	})

	t.Run("behind a proxy", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.NotFoundHandler())
		defer srv.Close()
		e := noHost(load(t, knobs("IRI_PUBLIC_URL", srv.URL)))
		e.defaults()
		r := &Report{}
		checkTLS(ctx, r, &e)
		want(t, r, "tls", "name", Pass, "names 127.0.0.1")
		want(t, r, "tls", "validity", Pass, srv.URL)
	})
}

// issuerServer serves an issuer's discovery document and key set.
func issuerServer(t *testing.T, kids ...string) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/issuer/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": srv.URL + "/issuer", "jwks_uri": srv.URL + "/issuer/jwks"})
		case "/issuer/jwks":
			var keys []map[string]string
			for _, k := range kids {
				keys = append(keys, map[string]string{"kid": k, "alg": "RS256"})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestIssuer(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	active := keystore.Key{ID: "k1", Algorithm: "RS256", ActiveFrom: now.Add(-time.Hour)}
	pending := keystore.Key{ID: "k2", Algorithm: "RS256", ActiveFrom: now.Add(time.Hour)}
	cases := []struct {
		name   string
		keys   []keystore.Key
		served []string
		schedd Status
		check  string
		status Status
		sub    string
	}{
		{"keys", []keystore.Key{active}, []string{"k1"}, Pass, "keys", Pass, "RS256 (signing): 1 published"},
		{"jwks", []keystore.Key{active}, []string{"k1"}, Pass, "jwks", Pass, "publishes 1 key"},
		{"trust", []keystore.Key{active}, []string{"k1"}, Pass, "schedd-trust", Pass, "mapped its token"},
		{"no keys", nil, nil, Pass, "keys", Fail, "no published key"},
		{"pending only", []keystore.Key{pending}, []string{"k2"}, Pass, "keys", Fail, "no RS256 key is active yet"},
		{"unpublished", []keystore.Key{active, pending}, []string{"k1"}, Pass, "jwks", Warn, "lacks key(s) k2"},
		{"schedd refused", []keystore.Key{active}, []string{"k1"}, Fail, "schedd-trust", Fail, "did not accept a token"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := issuerServer(t, c.served...)
			e := noHost(load(t, knobs("IRI_TOPOLOGY", "REMOTE", "IRI_SCHEDD_NAME", "ap.example.org",
				"IRI_ISSUER_URL", srv.URL+"/issuer")))
			e.PublicHTTP = srv.Client()
			e.IssuerKeys = func(context.Context) ([]keystore.Key, error) { return c.keys, nil }
			e.defaults()
			r := &Report{}
			if c.schedd == Pass {
				r.Pass("schedd", "reachable", "ok")
			} else {
				r.Fail("schedd", "reachable", "fix", "PERMISSION DENIED")
			}
			checkIssuer(ctx, r, &e)
			res := want(t, r, "issuer", c.check, c.status, c.sub)
			if c.name == "schedd refused" && !strings.Contains(res.Fix, "SCITOKENS") {
				t.Errorf("the fix should give the mapfile line: %q", res.Fix)
			}
		})
	}

	t.Run("not served", func(t *testing.T) {
		e := noHost(load(t, knobs("IRI_TOPOLOGY", "REMOTE", "IRI_SCHEDD_NAME", "ap.example.org",
			"IRI_ISSUER_URL", "https://127.0.0.1:1/issuer")))
		e.IssuerKeys = func(context.Context) ([]keystore.Key, error) { return []keystore.Key{active}, nil }
		e.defaults()
		r := &Report{}
		checkIssuer(ctx, r, &e)
		want(t, r, "issuer", "jwks", Fail, "openid-configuration")
	})

	t.Run("htcondor-api grants", func(t *testing.T) {
		e := noHost(load(t, knobs("IRI_TOPOLOGY", "REMOTE", "IRI_SCHEDD_NAME", "ap.example.org",
			"IRI_USER_CREDENTIALS", "htcondor-api", "IRI_AUTH_PROVIDERS", "site", "IRI_AUTH_site_TYPE", "htcondor_api",
			"IRI_AUTH_site_ISSUER", "https://ap.example.org", "IRI_WEB_ENABLE", "true", "IRI_WEB_PROVIDER", "site",
			"IRI_WEB_CLIENT_ID", "iri", "IRI_PUBLIC_URL", "https://iri.example.org")))
		e.defaults()
		r := &Report{}
		checkIssuer(ctx, r, &e)
		want(t, r, "issuer", "mode", Pass, "runs no SciTokens issuer")
		if len(r.Results) != 1 {
			t.Errorf("checks beside the mode:\n%s", text(r))
		}
	})

	t.Run("co-located", func(t *testing.T) {
		e := noHost(load(t, knobs()))
		e.defaults()
		r := &Report{}
		checkIssuer(ctx, r, &e)
		if len(r.Results) != 0 {
			t.Errorf("co-located has no issuer checks:\n%s", text(r))
		}
	})
}
