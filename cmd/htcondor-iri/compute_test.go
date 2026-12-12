package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/security"
	htcondor "github.com/htcondor/golang-htcondor"

	"github.com/bbockelm/htcondor-iri/account/allocation"
	htcacct "github.com/bbockelm/htcondor-iri/account/htcondor"
	"github.com/bbockelm/htcondor-iri/account/none"
	"github.com/bbockelm/htcondor-iri/backend/apcompute"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/principal"
	"github.com/bbockelm/htcondor-iri/store"
)

func TestBuildComputeNone(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg, err := config.FromParams(params{"IRI_FACILITY_NAME": "Test", "IRI_FACILITY_SHORT_NAME": "test"})
	if err != nil {
		t.Fatal(err)
	}
	c, err := buildCompute(cfg, newConditionalConn(cfg, nil), nil, log)
	if c != nil || err != nil {
		t.Errorf("no compute resource: %v %v", c, err)
	}
}

// writeConfig writes a co-located HTCondor configuration file with a
// compute resource, holding lines too.
func writeConfig(t *testing.T, lines ...string) string {
	t.Helper()
	t.Setenv("CONDOR_CONFIG", "ONLY_ENV")
	dir := t.TempDir()
	p := filepath.Join(dir, "condor_config")
	body := "IRI_FACILITY_NAME = Test\nIRI_FACILITY_SHORT_NAME = test\n" +
		"IRI_COMPUTE_RESOURCES = pool\nIRI_FILESYSTEMS = home\nIRI_FILESYSTEM_home_ROOT = " + dir + "\n" +
		strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestBuildComputeColocated(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	// Without a signing key: refused at startup.
	cfg, err := loadConfig(writeConfig(t, "SEC_PASSWORD_DIRECTORY =", "COLLECTOR_HOST = localhost:9618"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := buildCompute(cfg, newConditionalConn(cfg, nil), nil, log); err == nil || !strings.Contains(err.Error(), "SEC_PASSWORD_DIRECTORY") {
		t.Errorf("no signing key: %v", err)
	}

	// With everything: an AP backend, built without contacting anything.
	cfg, err = loadConfig(writeConfig(t,
		"SEC_PASSWORD_DIRECTORY = "+t.TempDir(), "TRUST_DOMAIN = test.example", "UID_DOMAIN = test.example",
		"COLLECTOR_HOST = localhost:9618"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := buildCompute(cfg, newConditionalConn(cfg, nil), nil, log)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c.(*apcompute.Backend); !ok {
		t.Errorf("compute is %T", c)
	}
}

// Off-host, the shared connection presents the server's own SciTokens,
// and only through SCITOKENS.
func TestConnRemote(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg, err := loadConfig(remoteConfig(t, "COLLECTOR_HOST = ap.example.org\nIRI_COMPUTE_RESOURCES = pool\n"))
	if err != nil {
		t.Fatal(err)
	}

	// No issuer: no connection, so no compute.
	conn := newConditionalConn(cfg, nil)
	if conn.err == nil || !strings.Contains(conn.err.Error(), "issuer") {
		t.Errorf("no issuer: %v", conn.err)
	}
	if _, err := buildCompute(cfg, conn, nil, log); err == nil {
		t.Error("compute built without a connection")
	}

	iss, closeIssuer, err := remoteIssuer(context.Background(), cfg, log, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeIssuer()
	conn = newConditionalConn(cfg, iss)
	if conn.err != nil {
		t.Fatal(conn.err)
	}
	if c, err := buildCompute(cfg, conn, nil, log); err != nil || c == nil {
		t.Fatalf("compute: %v %v", c, err)
	}
	checked := 0
	for _, tc := range []struct{ name, sub string }{{"alice", "alice"}, {"", cfg.Issuer.ServiceUser}} {
		var ctx context.Context
		if tc.name == "" {
			ctx, err = conn.c.AsService(context.Background())
		} else {
			ctx, err = conn.c.AsUser(context.Background(), tc.name)
		}
		if err != nil {
			t.Fatal(err)
		}
		sec, ok := htcondor.GetSecurityConfigFromContext(ctx)
		if !ok {
			t.Fatal("no security config in the context")
		}
		if !slices.Equal(sec.AuthMethods, []security.AuthMethod{security.AuthSciTokens}) {
			t.Errorf("%s: methods %v", tc.sub, sec.AuthMethods)
		}
		claims := jwtClaims(t, sec.Token)
		if claims["iss"] != iss.URL() || claims["sub"] != tc.sub {
			t.Errorf("token iss %v sub %v, want %s %s", claims["iss"], claims["sub"], iss.URL(), tc.sub)
		}
		checked++
	}
	if checked != 2 {
		t.Errorf("checked %d tokens", checked)
	}
}

// jwtClaims decodes a JWT's payload without verifying it.
func jwtClaims(t *testing.T, tok string) map[string]any {
	t.Helper()
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("token has %d parts", len(parts))
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestAccountProjects(t *testing.T) {
	ctx := context.Background()
	p := principal.Principal{LocalUser: "alice", Project: "amsc-alice"}
	if accountProjects(nil) != nil {
		t.Error("no account source: want nil, the token's project only")
	}
	got, err := accountProjects(none.Source{})(ctx, p)
	if err != nil || !slices.Equal(got, []string{"amsc-alice"}) {
		t.Errorf("none: %q %v", got, err)
	}
	src, err := htcacct.New(htcacct.Options{Mirror: failingMirror{}, ProjectMap: mapOf{"alice": {"Physics"}},
		Allocations: allocation.NewStore(store.NewMemory(), "fac")})
	if err != nil {
		t.Fatal(err)
	}
	// The htcondor source answers from its map without reading jobs.
	got, err = accountProjects(src)(ctx, p)
	if err != nil || !slices.Equal(got, []string{"Physics", "amsc-alice"}) {
		t.Errorf("htcondor: %q %v", got, err)
	}
	if allocationChecker(src) == nil || allocationChecker(none.Source{}) != nil {
		t.Error("the htcondor source has an allocation check, none has not")
	}
}

type mapOf map[string][]string

func (m mapOf) Projects(u string) ([]string, error) { return m[u], nil }

type failingMirror struct{}

func (failingMirror) Query(context.Context, string, string, []string, int) ([]*classad.ClassAd, error) {
	return nil, errors.New("no mirror")
}
