package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/iriaudit"
	"github.com/bbockelm/htcondor-iri/iri"
)

// remoteConfig writes a REMOTE-topology configuration with its own
// signing key and state directory, and returns its path.
func remoteConfig(t *testing.T, extra string) string {
	t.Helper()
	t.Setenv("CONDOR_CONFIG", "ONLY_ENV")
	dir := t.TempDir()
	pw := filepath.Join(dir, "passwords.d")
	if err := os.MkdirAll(pw, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pw, "POOL"), []byte("a-signing-key-for-tests"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "condor_config")
	conf := "IRI_FACILITY_NAME = Test\nIRI_FACILITY_SHORT_NAME = test\n" +
		"IRI_TOPOLOGY = REMOTE\nIRI_SCHEDD_NAME = ap.example.org\n" +
		"IRI_PUBLIC_URL = https://iri.example.org:8443\n" +
		"IRI_STATE_DIR = " + filepath.Join(dir, "state") + "\n" +
		"SEC_PASSWORD_DIRECTORY = " + pw + "\n" + extra
	if err := writeFile(path, conf); err != nil {
		t.Fatal(err)
	}
	return path
}

const wantMapfileLine = `SCITOKENS ^https://iri\.example\.org:8443/issuer,([A-Za-z_][A-Za-z0-9_.-]*)$ \1`

func TestIssuerCLI(t *testing.T) {
	conf := remoteConfig(t, "")
	reported := reports(t)
	issuer := func(args ...string) (int, string, string) {
		return runCmd(append(append([]string{"issuer"}, args...), "-config", conf)...)
	}

	code, out, errs := issuer("schedd-config", "-mapfile-line")
	if code != 0 || strings.TrimSpace(out) != wantMapfileLine {
		t.Fatalf("schedd-config -mapfile-line: %d %q %s", code, out, errs)
	}

	code, out, errs = issuer("init")
	if code != 0 || !strings.Contains(out, "generated a RS256 key") || !strings.Contains(out, "generated a ML-DSA-44 key") {
		t.Fatalf("init: %d %s %s", code, out, errs)
	}
	for _, want := range []string{wantMapfileLine, "SCITOKENS_SERVER_AUDIENCE = $(SCITOKENS_SERVER_AUDIENCE) ap.example.org",
		"https://iri.example.org:8443/issuer/jwks"} {
		if !strings.Contains(out, want) {
			t.Errorf("init output lacks %q:\n%s", want, out)
		}
	}
	if code, out, _ = issuer("init"); code != 0 || !strings.Contains(out, "already holds keys") {
		t.Errorf("second init: %d %s", code, out)
	}

	code, out, _ = issuer("list")
	if code != 0 || !strings.Contains(out, "signs:     RS256") || !strings.Contains(out, "standby:   ML-DSA-44") ||
		strings.Count(out, "active (signing)") != 1 || strings.Count(out, " standby ") != 1 || !strings.Contains(out, "sealed by: POOL") {
		t.Fatalf("list: %d\n%s", code, out)
	}

	if code, out, errs = issuer("rotate"); code != 0 || !strings.Contains(out, "added RS256 key") || !strings.Contains(out, "added ML-DSA-44 key") {
		t.Fatalf("rotate: %d %s %s", code, out, errs)
	}
	var actions []string
	for _, e := range *reported {
		if e.Type != iriaudit.IssuerKey || e.Subject == "" {
			t.Errorf("reported %+v", e)
		}
		actions = append(actions, e.Details["Action"].(string)+" "+e.Details["Algorithm"].(string))
	}
	if strings.Join(actions, ", ") != "init RS256, init ML-DSA-44, rotated RS256, rotated ML-DSA-44" {
		t.Errorf("reported %q", actions)
	}
	code, out, _ = issuer("list")
	if code != 0 || !strings.Contains(out, "pending") || !strings.Contains(out, "retiring (signing)") {
		t.Fatalf("list after rotate: %d\n%s", code, out)
	}

	code, out, _ = issuer("jwks")
	var set struct{ Keys []map[string]any }
	if code != 0 || json.Unmarshal([]byte(out), &set) != nil || len(set.Keys) != 4 {
		t.Fatalf("jwks: %d %s", code, out)
	}
	for _, k := range set.Keys {
		for _, private := range []string{"d", "p", "q", "priv"} {
			if _, ok := k[private]; ok {
				t.Errorf("jwks key %v carries %q", k["kid"], private)
			}
		}
	}
	if code, out, _ = issuer("rotate", "-algorithm", "ml-dsa-44"); code != 0 || strings.Count(out, "added ") != 1 || !strings.Contains(out, "added ML-DSA-44 key") {
		t.Errorf("rotate -algorithm ml-dsa-44: %d %s", code, out)
	}
	if code, _, errs = issuer("rotate", "-algorithm", "ES256"); code != 1 || !strings.Contains(errs, "not one of the configured algorithms") {
		t.Errorf("rotate -algorithm ES256: %d %s", code, errs)
	}

	if code, out, errs = issuer("rotate", "-now"); code != 0 || !strings.Contains(out, "added RS256 key") {
		t.Fatalf("rotate -now: %d %s %s", code, out, errs)
	}
	newKID := strings.Fields(strings.TrimPrefix(out, "added RS256 key "))[0]
	newKID = strings.TrimSuffix(newKID, ";")
	code, out, _ = issuer("list")
	var signing string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "(signing)") {
			signing = l
		}
	}
	if code != 0 || !strings.Contains(signing, newKID) {
		t.Errorf("after rotate -now the signing key is %q:\n%s", signing, out)
	}

	if code, _, _ := issuer("bogus"); code != 2 {
		t.Errorf("unknown subcommand: %d", code)
	}
	if code, _, errs := runCmd("issuer"); code != 2 || !strings.Contains(errs, "rotate") {
		t.Errorf("no subcommand: %d %q", code, errs)
	}
}

func TestIssuerCLIRefusals(t *testing.T) {
	// Co-located: there is no issuer.
	t.Setenv("CONDOR_CONFIG", "ONLY_ENV")
	coloc := filepath.Join(t.TempDir(), "coloc.conf")
	if err := writeFile(coloc, "IRI_FACILITY_NAME = Test\nIRI_FACILITY_SHORT_NAME = test\n"); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := runCmd("issuer", "list", "-config", coloc); code != 1 || !strings.Contains(errs, "REMOTE") {
		t.Errorf("co-located: %d %q", code, errs)
	}

	// A keystore whose signing key is gone: refused, and no new signing
	// key is made in its place.
	conf := remoteConfig(t, "")
	if code, _, errs := runCmd("issuer", "init", "-config", conf); code != 0 {
		t.Fatalf("init: %s", errs)
	}
	pw := filepath.Join(filepath.Dir(conf), "passwords.d", "POOL")
	if err := os.Remove(pw); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"init", "list"} {
		code, _, errs := runCmd("issuer", sub, "-config", conf)
		if code != 1 || !strings.Contains(errs, "SEC_PASSWORD_DIRECTORY") {
			t.Errorf("%s with the signing key gone: %d %q", sub, code, errs)
		}
		if _, err := os.Stat(pw); !os.IsNotExist(err) {
			t.Errorf("%s made a signing key in place of the lost one: %v", sub, err)
		}
	}

	// A different signing key cannot open the keystore, and nothing is
	// replaced.
	conf = remoteConfig(t, "")
	if code, _, errs := runCmd("issuer", "init", "-config", conf); code != 0 {
		t.Fatalf("init: %s", errs)
	}
	pw = filepath.Join(filepath.Dir(conf), "passwords.d", "POOL")
	if err := os.WriteFile(pw, []byte("another-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := runCmd("issuer", "list", "-config", conf); code != 1 || !strings.Contains(errs, "cannot be opened") {
		t.Errorf("wrong signing key: %d %q", code, errs)
	}
}

// A fresh off-host host has no signing key: init and serve make one, as
// HTCondor's collector makes POOL, and seal the new keystore with it. list
// does not.
func TestHostSigningKeyAtFirstNeed(t *testing.T) {
	for _, first := range []string{"init", "serve"} {
		conf := remoteConfig(t, "")
		dir := filepath.Dir(conf)
		pw := filepath.Join(dir, "passwords.d")
		if err := os.RemoveAll(pw); err != nil {
			t.Fatal(err)
		}
		pool := filepath.Join(pw, "POOL")

		if code, _, errs := runCmd("issuer", "list", "-config", conf); code != 1 || !strings.Contains(errs, "SEC_PASSWORD_DIRECTORY") {
			t.Errorf("%s: list with no signing key: %d %q", first, code, errs)
		}
		if _, err := os.Stat(pool); !os.IsNotExist(err) {
			t.Fatalf("%s: list made a signing key: %v", first, err)
		}

		switch first {
		case "init":
			code, out, errs := runCmd("issuer", "init", "-config", conf)
			if code != 0 || !strings.Contains(out, "generated this host's signing key "+pool) || !strings.Contains(out, "generated a RS256 key") {
				t.Fatalf("init: %d %s %s", code, out, errs)
			}
		case "serve":
			cfg, err := config.LoadFile(conf)
			if err != nil {
				t.Fatal(err)
			}
			var log strings.Builder
			_, closeIssuer, err := remoteIssuer(context.Background(), cfg, slog.New(slog.NewTextHandler(&log, nil)), nil)
			if err != nil {
				t.Fatal(err)
			}
			closeIssuer()
			if !strings.Contains(log.String(), "generated this host's signing key") || !strings.Contains(log.String(), pool) {
				t.Errorf("serve's log does not name the new signing key:\n%s", log.String())
			}
		}

		for path, mode := range map[string]os.FileMode{pw: 0o700, pool: 0o600} {
			st, err := os.Stat(path)
			if err != nil {
				t.Fatalf("%s: %v", first, err)
			}
			if st.Mode().Perm() != mode {
				t.Errorf("%s: %s has mode %v, want %v", first, path, st.Mode().Perm(), mode)
			}
		}
		key, err := os.ReadFile(pool)
		if err != nil || len(key) != 64 {
			t.Fatalf("%s: POOL holds %d bytes (%v), want 64", first, len(key), err)
		}

		// The keystore is sealed with it: a second run opens it and makes
		// nothing new, and the key is the one written.
		code, out, errs := runCmd("issuer", "init", "-config", conf)
		if code != 0 || strings.Contains(out, "signing key") || !strings.Contains(out, "already holds keys") {
			t.Errorf("%s: second init: %d %s %s", first, code, out, errs)
		}
		if again, _ := os.ReadFile(pool); string(again) != string(key) {
			t.Errorf("%s: the signing key changed", first)
		}
		code, out, _ = runCmd("issuer", "list", "-config", conf)
		if code != 0 || !strings.Contains(out, "sealed by: POOL") {
			t.Errorf("%s: list: %d %s", first, code, out)
		}
	}
}

// The key is written as HTCondor writes one: scrambled with 0xDEADBEEF, so
// HTCondor and golang-htcondor read back the random bytes.
func TestScrambleSigningKey(t *testing.T) {
	key := []byte{0x00, 0x01, 0xff, 0x10, 0x20}
	got := scrambleSigningKey(key)
	want := []byte{0xDE, 0xAC, 0x41, 0xFF, 0xFE}
	if string(got) != string(want) {
		t.Errorf("scrambled = %x, want %x", got, want)
	}
	if string(scrambleSigningKey(got)) != string(key) {
		t.Error("scrambling twice does not give the key back")
	}
}

// serve's REMOTE setup: the keystore gets its first key, and the mounted
// routes publish it while everything else reaches the API handler.
func TestRemoteIssuerSetup(t *testing.T) {
	conf := remoteConfig(t, "")
	cfg, err := config.LoadFile(conf)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	iss, closeIssuer, err := remoteIssuer(context.Background(), cfg, log, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeIssuer()
	api := 0
	h := iss.Mount(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { api++ }))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/issuer/jwks", nil))
	var set struct{ Keys []struct{ Kty, Alg string } }
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &set) != nil || len(set.Keys) != 2 ||
		set.Keys[0].Alg != "RS256" || set.Keys[1].Kty != "AKP" || set.Keys[1].Alg != "ML-DSA-44" {
		t.Fatalf("jwks: %d %s", rec.Code, rec.Body)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/issuer/.well-known/openid-configuration", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"jwks_uri": "https://iri.example.org:8443/issuer/jwks"`) {
		t.Fatalf("metadata: %d %s", rec.Code, rec.Body)
	}
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v2/facility", nil))
	if api != 1 {
		t.Errorf("API handler called %d times", api)
	}
	tok, err := iss.UserToken(context.Background(), "alice")
	if err != nil || strings.Count(tok, ".") != 2 {
		t.Errorf("UserToken: %v", err)
	}
	if tok, err := iss.ServiceToken(context.Background()); err != nil || tok == "" {
		t.Errorf("ServiceToken: %v", err)
	}
}

// In front of an HTCondor-CE, schedd-config prints the CE's form: the
// mapfile line with its regular expression between slashes (the CE sets
// CERTIFICATE_MAPFILE_ASSUME_HASH_KEYS), htcondordb's SCITOKENS, and the
// local universe for task and route-check jobs, which the package's
// commented-out snippet carries word for word.
func TestIssuerScheddConfigCE(t *testing.T) {
	conf := remoteConfig(t, "IRI_BACKEND = CE\n")
	const wantLine = `SCITOKENS /^https:\/\/iri\.example\.org:8443\/issuer,([A-Za-z_][A-Za-z0-9_.-]*)$/ \1`
	code, out, errs := runCmd("issuer", "schedd-config", "-mapfile-line", "-config", conf)
	if code != 0 || strings.TrimSpace(out) != wantLine {
		t.Fatalf("schedd-config -mapfile-line: %d %q %s", code, out, errs)
	}
	code, out, errs = runCmd("issuer", "schedd-config", "-config", conf)
	if code != 0 {
		t.Fatalf("schedd-config: %d %s", code, errs)
	}
	start := ceStartLocalUniverse("/usr/sbin/htcondor-iri")
	for _, want := range []string{
		"\n" + wantLine + "\n",
		"\nSCITOKENS_SERVER_AUDIENCE = $(SCITOKENS_SERVER_AUDIENCE) ap.example.org\n",
		"\nHTCONDORDB.SEC_DEFAULT_AUTHENTICATION_METHODS = $(SEC_DEFAULT_AUTHENTICATION_METHODS), SCITOKENS\n",
		"\n" + start + "\n",
		"condor_ce_reconfig", "/etc/condor-ce/mapfiles.d/",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("schedd-config lacks %q:\n%s", want, out)
		}
	}
	// Nothing the AP form says about /etc/condor.
	if strings.Contains(out, "/etc/condor/") || strings.Contains(out, "CERTIFICATE_MAPFILE =") {
		t.Errorf("CE schedd-config names the AP's files:\n%s", out)
	}
	// Each uncommented line is HTCondor configuration or the mapfile line.
	var cfgLines int
	for _, l := range strings.Split(out, "\n") {
		if l == "" || strings.HasPrefix(l, "#") || l == wantLine {
			continue
		}
		if !strings.Contains(l, " = ") {
			t.Errorf("not a configuration line: %q", l)
		}
		cfgLines++
	}
	// Three: the package's 60-htcondor-iri.conf already gives the tables
	// to htcondor-iri.
	if cfgLines != 3 {
		t.Errorf("%d configuration lines, want 3:\n%s", cfgLines, out)
	}
	// The package's 60-htcondor-iri.conf gives htcondordb's tables to
	// condor, the co-located server, and to htcondor-iri, the off-host
	// one; schedd-config names any other IRI_SERVICE_USER itself.
	pkg60, err := os.ReadFile(filepath.Join("..", "..", "packaging", "condor-ce", "60-htcondor-iri.conf"))
	if err != nil {
		t.Fatal(err)
	}
	pkgAP, err := os.ReadFile(filepath.Join("..", "..", "packaging", "condor", "60-htcondor-iri.conf"))
	if err != nil {
		t.Fatal(err)
	}
	other := remoteConfig(t, "IRI_BACKEND = CE\nIRI_SERVICE_USER = iri\n")
	code, otherOut, errs := runCmd("issuer", "schedd-config", "-config", other)
	if code != 0 {
		t.Fatalf("schedd-config with IRI_SERVICE_USER = iri: %d %s", code, errs)
	}
	if len(ownedTables) != 9 {
		t.Errorf("%d owned tables, want 9", len(ownedTables))
	}
	for _, table := range ownedTables {
		knob := "HTCONDORDB_TABLE_" + strings.ToUpper(table) + "_OWNER = "
		for name, pkg := range map[string][]byte{"CE": pkg60, "AP": pkgAP} {
			if !strings.Contains(string(pkg), "\n"+knob+"condor@$(UID_DOMAIN), htcondor-iri@$(UID_DOMAIN)\n") {
				t.Errorf("the %s package's 60-htcondor-iri.conf lacks %s", name, knob)
			}
		}
		if strings.Contains(out, knob) {
			t.Errorf("schedd-config sets %s, which the package already sets:\n%s", knob, out)
		}
		if !strings.Contains(otherOut, "\n"+knob+"iri@$(UID_DOMAIN)\n") {
			t.Errorf("schedd-config with IRI_SERVICE_USER = iri lacks %siri@$(UID_DOMAIN):\n%s", knob, otherOut)
		}
	}

	pkg, err := os.ReadFile(filepath.Join("..", "..", "packaging", "condor-ce", "62-htcondor-iri-offhost.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(pkg), "\n#"+start+"\n") {
		t.Errorf("the packaged snippet's START_LOCAL_UNIVERSE differs from schedd-config's:\n%s", start)
	}
	for _, l := range strings.Split(string(pkg), "\n") {
		if l != "" && !strings.HasPrefix(l, "#") {
			t.Errorf("the packaged snippet has an active line: %q", l)
		}
	}
}

// Off-host with no IRI_PUBLIC_URL, behind a trusted proxy: the proxy's
// X-Forwarded-* name the API's links, but the issuer's metadata, key set
// and tokens name only the configured issuer URL, whatever the request.
func TestIssuerIgnoresRequestOrigin(t *testing.T) {
	conf := remoteConfig(t, "IRI_PUBLIC_URL =\nIRI_ISSUER_URL = https://iri.example.org/issuer\nIRI_TRUSTED_PROXIES = 192.0.2.0/24\n")
	cfg, err := config.LoadFile(conf)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PublicURL != "" || len(cfg.TrustedProxies) != 1 {
		t.Fatalf("public %q proxies %v", cfg.PublicURL, cfg.TrustedProxies)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	iss, closeIssuer, err := remoteIssuer(context.Background(), cfg, log, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeIssuer()
	h := iss.Mount(iri.New(iri.Deps{
		Catalog:        cfg.Catalog(time.Now()),
		PublicURL:      cfg.PublicURL,
		TrustedProxies: cfg.TrustedProxies,
		Logger:         log,
	}))
	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil) // from 192.0.2.1, trusted
		req.Host = "elsewhere.example.net"
		req.Header.Set("X-Forwarded-Host", "elsewhere.example.net")
		req.Header.Set("X-Forwarded-Proto", "http")
		req.Header.Set("X-Forwarded-Prefix", "/elsewhere")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// The API honors the trusted proxy's headers...
	if rec := get("/api/v2/facility"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "http://elsewhere.example.net/elsewhere/api/v2/") {
		t.Fatalf("facility from a trusted proxy: %d %s", rec.Code, rec.Body)
	}
	// ...the issuer does not.
	paths := iss.Paths()
	for _, p := range paths {
		rec := get(p)
		if rec.Code != 200 || strings.Contains(rec.Body.String(), "elsewhere") {
			t.Errorf("%s: %d %s", p, rec.Code, rec.Body)
		}
		if strings.Contains(p, "jwks") {
			continue
		}
		var m struct {
			Issuer  string `json:"issuer"`
			JWKSURI string `json:"jwks_uri"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil ||
			m.Issuer != "https://iri.example.org/issuer" || m.JWKSURI != "https://iri.example.org/issuer/jwks" {
			t.Errorf("%s: metadata %+v (%v)", p, m, err)
		}
	}
	if len(paths) != 3 {
		t.Errorf("issuer paths %v", paths)
	}
	tok, err := iss.UserToken(context.Background(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("token has %d parts", len(parts))
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims struct {
		Iss string `json:"iss"`
		Aud any    `json:"aud"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatal(err)
	}
	aud := fmt.Sprint(claims.Aud)
	if claims.Iss != "https://iri.example.org/issuer" || (aud != "ap.example.org" && aud != "[ap.example.org]") ||
		strings.Contains(string(payload), "elsewhere") {
		t.Errorf("token iss %q aud %v", claims.Iss, claims.Aud)
	}
}

// With IRI_USER_CREDENTIALS = htcondor-api there is no issuer: only
// schedd-config runs, and it prints the table owners and the service
// token's command, without a mapfile line or SciTokens settings.
func TestIssuerGrantMode(t *testing.T) {
	conf := remoteConfig(t, "IRI_USER_CREDENTIALS = htcondor-api\n"+
		"IRI_AUTH_PROVIDERS = site\nIRI_AUTH_site_TYPE = htcondor_api\nIRI_AUTH_site_ISSUER = https://ap.example.org\n"+
		"IRI_WEB_ENABLE = true\nIRI_WEB_PROVIDER = site\nIRI_WEB_CLIENT_ID = iri\n")
	issuer := func(args ...string) (int, string, string) {
		return runCmd(append(append([]string{"issuer"}, args...), "-config", conf)...)
	}
	for _, sub := range []string{"init", "list", "rotate", "jwks"} {
		if code, _, errs := issuer(sub); code != 1 || !strings.Contains(errs, "runs no SciTokens issuer") {
			t.Errorf("%s: %d %q", sub, code, errs)
		}
	}
	code, out, errs := issuer("schedd-config")
	if code != 0 {
		t.Fatalf("schedd-config: %d %s", code, errs)
	}
	// The package's 60-htcondor-iri.conf already gives the tables to
	// htcondor-iri: no configuration lines at all.
	for _, line := range strings.Split(out, "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			t.Errorf("unexpected configuration line %q", line)
		}
	}
	if !strings.Contains(out, "nothing to add") {
		t.Errorf("schedd-config does not say the package covers the owners:\n%s", out)
	}
	if !strings.Contains(out, "condor_token_create -identity htcondor-iri@<UID_DOMAIN> -authz READ -authz WRITE") ||
		strings.Contains(out, "CERTIFICATE_MAPFILE =") {
		t.Errorf("schedd-config:\n%s", out)
	}
	if code, out, errs := issuer("schedd-config", "-mapfile-line"); code != 0 || out != "" || !strings.Contains(errs, "no CERTIFICATE_MAPFILE line") {
		t.Errorf("-mapfile-line: %d %q %q", code, out, errs)
	}

	// Another IRI_SERVICE_USER: the owner lines name it.
	other := remoteConfig(t, "IRI_USER_CREDENTIALS = htcondor-api\nIRI_SERVICE_USER = iri\n"+
		"IRI_AUTH_PROVIDERS = site\nIRI_AUTH_site_TYPE = htcondor_api\nIRI_AUTH_site_ISSUER = https://ap.example.org\n"+
		"IRI_WEB_ENABLE = true\nIRI_WEB_PROVIDER = site\nIRI_WEB_CLIENT_ID = iri\n")
	code, out, errs = runCmd("issuer", "schedd-config", "-config", other)
	if code != 0 {
		t.Fatalf("schedd-config with IRI_SERVICE_USER = iri: %d %s", code, errs)
	}
	owners := 0
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "HTCONDORDB_TABLE_IRI_") && strings.HasSuffix(line, "_OWNER = iri@$(UID_DOMAIN)") {
			owners++
		} else if line != "" && !strings.HasPrefix(line, "#") {
			t.Errorf("unexpected configuration line %q", line)
		}
	}
	if owners != len(ownedTables) {
		t.Errorf("%d owner lines, want %d:\n%s", owners, len(ownedTables), out)
	}
	if !strings.Contains(out, "condor_reconfig") {
		t.Errorf("schedd-config with IRI_SERVICE_USER = iri:\n%s", out)
	}
}
