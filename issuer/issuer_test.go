package issuer

import (
	"context"
	"crypto"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/htcondor/cedar/security"

	"github.com/bbockelm/htcondor-iri/store/keystore"
)

// fakeKeys is a Keys whose set the test changes.
type fakeKeys struct {
	mu    sync.Mutex
	keys  []keystore.Key
	reads int
}

func (f *fakeKeys) Keys(context.Context) ([]keystore.Key, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return slices.Clone(f.keys), nil
}

func (f *fakeKeys) set(keys ...keystore.Key) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys = keys
}

func newKey(t *testing.T, activeFrom time.Time) keystore.Key {
	t.Helper()
	return newKeyAlg(t, keystore.RS256, activeFrom)
}

func newKeyAlg(t *testing.T, alg string, activeFrom time.Time) keystore.Key {
	t.Helper()
	s, err := keystore.Generate(alg)
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, 32)
	if keystore.IsMLDSA(alg) {
		if _, err := rand.Read(id); err != nil {
			t.Fatal(err)
		}
	} else {
		jwk := jose.JSONWebKey{Key: s.Public()}
		if id, err = jwk.Thumbprint(crypto.SHA256); err != nil {
			t.Fatal(err)
		}
	}
	return keystore.Key{ID: base64.RawURLEncoding.EncodeToString(id), Algorithm: alg, Signer: s,
		Created: activeFrom, ActiveFrom: activeFrom}
}

// server is an https server mounting an issuer at /issuer, plus a
// fallthrough handler that records requests.
type server struct {
	*httptest.Server
	iss      *Issuer
	fellThru []string
}

func newServer(t *testing.T, keys Keys, now func() time.Time, mutate func(*Options)) *server {
	t.Helper()
	s := &server{}
	var h http.Handler
	s.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	t.Cleanup(s.Close)
	o := Options{URL: s.URL + "/issuer", Audience: "ap.example.org", ServiceUser: "htcondor-iri",
		Keys: keys, Lifetime: 10 * time.Minute, Now: now}
	if mutate != nil {
		mutate(&o)
	}
	iss, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	s.iss = iss
	h = iss.Mount(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.fellThru = append(s.fellThru, r.URL.Path)
		w.WriteHeader(http.StatusTeapot)
	}))
	return s
}

func (s *server) verify(tok string, audiences []string, now time.Time) (*security.SciTokenClaims, error) {
	return security.VerifySciToken(context.Background(), tok, security.SciTokenVerifyOptions{
		Accept:     security.AcceptIssuers(s.iss.URL()),
		Audiences:  audiences,
		HTTPClient: s.Client(),
		Now:        func() time.Time { return now },
	})
}

func payload(t *testing.T, tok string) (header, claims map[string]any) {
	t.Helper()
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWS: %q", tok)
	}
	dec := func(s string) map[string]any {
		b, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	return dec(parts[0]), dec(parts[1])
}

// A user token carries what HTCondor's SciTokens authentication needs, and
// cedar's verifier (which follows scitokens-cpp) accepts it after fetching
// the issuer metadata and key set from the issuer's own routes.
func TestUserTokenVerifiesLikeHTCondor(t *testing.T) {
	for _, alg := range []string{keystore.RS256, keystore.ES256} {
		t.Run(alg, func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			keys := &fakeKeys{}
			k := newKeyAlg(t, alg, now.Add(-time.Hour))
			keys.set(k)
			srv := newServer(t, keys, func() time.Time { return now }, func(o *Options) { o.Algorithm = alg })

			tok, err := srv.iss.UserToken(context.Background(), "alice")
			if err != nil {
				t.Fatal(err)
			}
			if !security.IsSciToken(tok) {
				t.Fatal("cedar does not recognise the token as a SciToken")
			}
			h, c := payload(t, tok)
			if h["alg"] != alg || h["kid"] != k.ID || h["typ"] != "JWT" {
				t.Errorf("header = %v", h)
			}
			if c["iss"] != srv.URL+"/issuer" || c["sub"] != "alice" || c["aud"] != "ap.example.org" ||
				c["scope"] != "condor:/READ condor:/WRITE" || c["ver"] != "scitoken:2.0" {
				t.Errorf("claims = %v", c)
			}
			iat, nbf, exp := c["iat"].(float64), c["nbf"].(float64), c["exp"].(float64)
			if int64(iat) != now.Unix() || nbf != iat || int64(exp-iat) != 600 {
				t.Errorf("iat %v nbf %v exp %v", iat, nbf, exp)
			}
			if jti, _ := c["jti"].(string); len(jti) != 32 {
				t.Errorf("jti = %v", c["jti"])
			}

			got, err := srv.verify(tok, []string{"ap.example.org"}, now)
			if err != nil {
				t.Fatalf("VerifySciToken: %v", err)
			}
			if got.Subject != "alice" || got.Issuer != srv.iss.URL() {
				t.Errorf("verified %+v", got)
			}
			if !slices.Contains(got.AuthorizationLimits, "READ") || !slices.Contains(got.AuthorizationLimits, "WRITE") {
				t.Errorf("authorization limits = %v", got.AuthorizationLimits)
			}

			// A schedd whose SCITOKENS_SERVER_AUDIENCE does not list the
			// audience, or lists nothing, refuses it.
			for _, auds := range [][]string{{"other.example.org"}, nil} {
				if _, err := srv.verify(tok, auds, now); err == nil {
					t.Errorf("accepted with server audiences %v", auds)
				}
			}
			// Expired.
			if _, err := srv.verify(tok, []string{"ap.example.org"}, now.Add(11*time.Minute)); err == nil {
				t.Error("accepted an expired token")
			}
		})
	}
}

// With Audience ANY, a schedd with no SCITOKENS_SERVER_AUDIENCE (HTCondor's
// default) accepts the token.
func TestAnyAudience(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	keys := &fakeKeys{}
	keys.set(newKey(t, now.Add(-time.Minute)))
	srv := newServer(t, keys, func() time.Time { return now }, func(o *Options) { o.Audience = AnyAudience })
	tok, err := srv.iss.UserToken(context.Background(), "bob")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.verify(tok, nil, now); err != nil {
		t.Fatalf("VerifySciToken: %v", err)
	}
}

func TestServiceToken(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	keys := &fakeKeys{}
	keys.set(newKey(t, now.Add(-time.Minute)))
	srv := newServer(t, keys, func() time.Time { return now }, nil)
	tok, err := srv.iss.ServiceToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_, c := payload(t, tok)
	if c["sub"] != "htcondor-iri" || c["scope"] != "condor:/READ" {
		t.Errorf("claims = %v", c)
	}
	got, err := srv.verify(tok, []string{"ap.example.org"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(got.AuthorizationLimits, "WRITE") || !slices.Contains(got.AuthorizationLimits, "READ") {
		t.Errorf("service token limits = %v", got.AuthorizationLimits)
	}
	// The service account is not a user a request can act as.
	if _, err := srv.iss.UserToken(context.Background(), "htcondor-iri"); err == nil {
		t.Error("UserToken minted for the service account")
	}
}

func TestRefusedUsers(t *testing.T) {
	keys := &fakeKeys{}
	keys.set(newKey(t, time.Now().Add(-time.Minute)))
	srv := newServer(t, keys, nil, nil)
	for _, u := range []string{"", "root", "condor", "alice@example.org", "a b", "../alice", "-x", "alice,bob",
		strings.Repeat("a", 65), "alice\n"} {
		if _, err := srv.iss.UserToken(context.Background(), u); err == nil {
			t.Errorf("minted for %q", u)
		}
	}
	for _, u := range []string{"alice", "bob_2", "first.last", "_svc", strings.Repeat("a", 64)} {
		if _, err := srv.iss.UserToken(context.Background(), u); err != nil {
			t.Errorf("refused %q: %v", u, err)
		}
	}
	if keys.reads == 0 {
		t.Error("keys never read")
	}
}

// Tokens are cached per subject until less than a fifth of their life
// remains, and never outlive a key switch.
func TestCacheAndRotation(t *testing.T) {
	t0 := time.Now().Truncate(time.Second)
	now := t0
	clock := func() time.Time { return now }
	keys := &fakeKeys{}
	k1 := newKey(t, t0.Add(-time.Hour))
	keys.set(k1)
	srv := newServer(t, keys, clock, func(o *Options) { o.Reload = time.Minute })
	ctx := context.Background()
	kidOf := func(tok string) string { h, _ := payload(t, tok); return h["kid"].(string) }

	a1, _ := srv.iss.UserToken(ctx, "alice")
	b1, _ := srv.iss.UserToken(ctx, "bob")
	if a1 == b1 {
		t.Fatal("alice and bob share a token")
	}
	now = t0.Add(7 * time.Minute) // 3 of 10 minutes left: reuse
	if a2, _ := srv.iss.UserToken(ctx, "alice"); a2 != a1 {
		t.Error("token not reused")
	}
	now = t0.Add(8*time.Minute + time.Second) // under 2 minutes left: new token
	a3, _ := srv.iss.UserToken(ctx, "alice")
	if a3 == a1 {
		t.Error("token reused past four fifths of its life")
	}

	// Rotation: k2 is published at once, signs from t0+15m; k1 retires
	// 25 minutes after that.
	switchAt := t0.Add(15 * time.Minute)
	k2 := newKey(t, switchAt)
	k1r := k1
	k1r.RetireAt = switchAt.Add(25 * time.Minute)
	keys.set(k1r, k2)
	now = t0.Add(10 * time.Minute) // past the reload interval
	set, err := srv.iss.JWKS(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := kids(set); !slices.Equal(got, []string{k1.ID, k2.ID}) {
		t.Errorf("JWKS before the switch = %v", got)
	}
	if kid := kidOf(mustToken(t, srv.iss, "carol")); kid != k1.ID {
		t.Errorf("signed with %s before the switch", kid)
	}
	now = switchAt.Add(time.Minute)
	a4 := mustToken(t, srv.iss, "alice")
	if kidOf(a4) != k2.ID {
		t.Errorf("alice's token after the switch is signed with %s", kidOf(a4))
	}
	// A token cached from before the switch is not reused after it.
	b2 := mustToken(t, srv.iss, "bob")
	if kidOf(b2) != k2.ID {
		t.Errorf("bob's cached k1 token outlived the switch")
	}
	now = switchAt.Add(25 * time.Minute)
	set, _ = srv.iss.JWKS(ctx)
	if got := kids(set); !slices.Equal(got, []string{k2.ID}) {
		t.Errorf("JWKS after retirement = %v", got)
	}
}

func mustToken(t *testing.T, i *Issuer, user string) string {
	t.Helper()
	tok, err := i.UserToken(context.Background(), user)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func kids(set JWKS) []string {
	var out []string
	for _, raw := range set.Keys {
		var k struct{ Kid string }
		if err := json.Unmarshal(raw, &k); err != nil {
			panic(err)
		}
		out = append(out, k.Kid)
	}
	return out
}

// A token signed just before a switch verifies against the published set
// until the old key retires.
func TestOldKeyVerifiesAfterSwitch(t *testing.T) {
	t0 := time.Now().Truncate(time.Second)
	now := t0
	keys := &fakeKeys{}
	k1 := newKey(t, t0.Add(-time.Hour))
	keys.set(k1)
	srv := newServer(t, keys, func() time.Time { return now }, func(o *Options) { o.Reload = time.Second })
	old := mustToken(t, srv.iss, "alice")

	k2 := newKey(t, t0)
	k1.RetireAt = t0.Add(15 * time.Minute)
	keys.set(k1, k2)
	now = t0.Add(5 * time.Minute)
	if _, err := srv.verify(old, []string{"ap.example.org"}, now); err != nil {
		t.Fatalf("old token after the switch: %v", err)
	}
}

func TestNoActiveKey(t *testing.T) {
	now := time.Now()
	keys := &fakeKeys{}
	srv := newServer(t, keys, func() time.Time { return now }, nil)
	if _, err := srv.iss.UserToken(context.Background(), "alice"); err == nil {
		t.Error("minted with no keys")
	}
	keys.set(newKey(t, now.Add(time.Hour))) // only a pending key
	srv2 := newServer(t, keys, func() time.Time { return now }, nil)
	if _, err := srv2.iss.UserToken(context.Background(), "alice"); err == nil {
		t.Error("minted with a key whose signing period has not begun")
	}
	set, err := srv2.iss.JWKS(context.Background())
	if err != nil || len(set.Keys) != 1 {
		t.Errorf("pending key not published: %v %v", kids(set), err)
	}
}

func TestRoutes(t *testing.T) {
	keys := &fakeKeys{}
	k := newKey(t, time.Now().Add(-time.Minute))
	keys.set(k)
	srv := newServer(t, keys, nil, nil)
	get := func(path string) (int, http.Header, []byte) {
		resp, err := srv.Client().Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header, b
	}
	for _, p := range []string{"/issuer/.well-known/openid-configuration", "/.well-known/oauth-authorization-server/issuer"} {
		code, h, b := get(p)
		var m Metadata
		if code != 200 || h.Get("Content-Type") != "application/json" || json.Unmarshal(b, &m) != nil {
			t.Fatalf("%s: %d %s", p, code, b)
		}
		if m.Issuer != srv.URL+"/issuer" || m.JWKSURI != srv.URL+"/issuer/jwks" {
			t.Errorf("%s: %+v", p, m)
		}
	}
	code, _, b := get("/issuer/jwks")
	var set jose.JSONWebKeySet
	if code != 200 || json.Unmarshal(b, &set) != nil || len(set.Keys) != 1 || set.Keys[0].KeyID != k.ID {
		t.Fatalf("jwks: %d %s", code, b)
	}
	if !set.Keys[0].IsPublic() || set.Keys[0].Algorithm != "RS256" || set.Keys[0].Use != "sig" {
		t.Errorf("jwks key %+v", set.Keys[0])
	}
	if strings.Contains(string(b), `"d"`) {
		t.Error("JWKS carries private key material")
	}
	for _, p := range []string{"/api/v2/facility", "/issuer/other", "/jwks"} {
		if code, _, _ := get(p); code != http.StatusTeapot {
			t.Errorf("%s: %d, want the fallthrough handler", p, code)
		}
	}
	if len(srv.fellThru) != 3 {
		t.Errorf("fell through %v", srv.fellThru)
	}
	// Methods other than GET are not the issuer's.
	resp, err := srv.Client().Post(srv.URL+"/issuer/jwks", "text/plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode == 200 {
		t.Error("POST to the JWKS succeeded")
	}
}

func TestNewRefusals(t *testing.T) {
	keys := &fakeKeys{}
	for _, o := range []Options{
		{URL: "http://iri.example.org/issuer", Audience: "a", Keys: keys},
		{URL: "https://iri.example.org/issuer?x", Audience: "a", Keys: keys},
		{URL: "issuer", Audience: "a", Keys: keys},
		{URL: "https://iri.example.org/issuer", Keys: keys},
		{URL: "https://iri.example.org/issuer", Audience: "a"},
	} {
		if _, err := New(o); err == nil {
			t.Errorf("New(%+v) succeeded", o)
		}
	}
}

func TestMapfileLine(t *testing.T) {
	const iss = "https://iri.example.org:8443/issuer"
	line := MapfileLine(iss + "/")
	want := `SCITOKENS ^https://iri\.example\.org:8443/issuer,([A-Za-z_][A-Za-z0-9_.-]*)$ \1`
	if line != want {
		t.Fatalf("line =\n%s\nwant\n%s", line, want)
	}
	hashLine := MapfileLineHashKeys(iss)
	wantHash := `SCITOKENS /^https:\/\/iri\.example\.org:8443\/issuer,([A-Za-z_][A-Za-z0-9_.-]*)$/ \1`
	if hashLine != wantHash {
		t.Fatalf("hash-keys line =\n%s\nwant\n%s", hashLine, wantHash)
	}
	// The schedd reads three whitespace-separated fields; by default the
	// second is the regular expression as written. With hash keys it is
	// what lies between the slashes, with \/ read as /.
	fields := strings.Fields(line)
	if len(fields) != 3 || fields[0] != "SCITOKENS" || fields[2] != `\1` {
		t.Fatalf("fields = %q", fields)
	}
	hashFields := strings.Fields(hashLine)
	hashRE := strings.ReplaceAll(strings.TrimSuffix(strings.TrimPrefix(hashFields[1], "/"), "/"), `\/`, "/")
	for _, pat := range []string{fields[1], hashRE} {
		re := regexp.MustCompile(pat)
		for name, ok := range map[string]bool{
			iss + ",alice":             true,
			iss + ",first.last":        true,
			iss + ",alice@example.org": false,
			iss + ",":                  false,
			iss + "x,alice":            false,
			"https://iri.example.org:8443/issuer/x,alice":     false,
			"https://iriXexample.org:8443/issuer,alice":       false,
			"https://elsewhere.example.org/" + iss + ",alice": false,
		} {
			if re.MatchString(name) != ok {
				t.Errorf("%s: %q matched = %v", pat, name, !ok)
			}
		}
		if m := re.FindStringSubmatch(iss + ",alice"); m[1] != "alice" {
			t.Errorf("captured %q", m[1])
		}
	}
}

func TestAuthMethods(t *testing.T) {
	i, err := New(Options{URL: "https://iri.example.org/issuer", Audience: "a", Keys: &fakeKeys{}})
	if err != nil {
		t.Fatal(err)
	}
	if got := i.AuthMethods(); !slices.Equal(got, []security.AuthMethod{security.AuthSciTokens}) {
		t.Errorf("AuthMethods = %v", got)
	}
}

// A key rotated in with no lead in the same second as its predecessor
// ties on both times; the one not scheduled to retire signs.
func TestSigningKeySameSecond(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	old := keystore.Key{ID: "old", Algorithm: keystore.RS256, Created: now, ActiveFrom: now, RetireAt: now.Add(time.Hour)}
	fresh := keystore.Key{ID: "new", Algorithm: keystore.RS256, Created: now, ActiveFrom: now}
	for _, keys := range [][]keystore.Key{{old, fresh}, {fresh, old}} {
		k, err := SigningKey(keys, now, keystore.RS256)
		if err != nil || k.ID != "new" {
			t.Errorf("order %s,%s: signing %q %v", keys[0].ID, keys[1].ID, k.ID, err)
		}
	}
}
