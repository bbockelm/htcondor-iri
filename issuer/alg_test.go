package issuer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/store/keystore"
)

// fetchJWKS reads the key set the issuer serves, as kid -> JWK members.
func fetchJWKS(t *testing.T, srv *server) map[string]map[string]any {
	t.Helper()
	resp, err := srv.Client().Get(srv.iss.JWKSURL())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var set struct {
		Keys []map[string]any `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&set); err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]any{}
	for _, k := range set.Keys {
		out[k["kid"].(string)] = k
	}
	return out
}

// Standby keys are published beside the signing key and never sign; a key
// of an algorithm that is neither is not published.
func TestStandbyPublishedNotSigning(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	rs, ml, es := newKeyAlg(t, keystore.RS256, now.Add(-time.Hour)), newKeyAlg(t, keystore.MLDSA44, now.Add(-time.Hour)),
		newKeyAlg(t, keystore.ES256, now.Add(-time.Hour))
	keys := &fakeKeys{}
	keys.set(rs, ml, es)
	srv := newServer(t, keys, func() time.Time { return now }, func(o *Options) {
		o.Algorithm, o.Standby = keystore.RS256, []string{"ml-dsa-44", keystore.RS256}
	})
	if got := srv.iss.Algorithms(); !slices.Equal(got, []string{keystore.RS256, keystore.MLDSA44}) {
		t.Fatalf("algorithms = %v", got)
	}
	set := fetchJWKS(t, srv)
	if len(set) != 2 || set[rs.ID] == nil || set[ml.ID] == nil {
		t.Fatalf("published %v, want the RS256 and ML-DSA-44 keys", set)
	}
	if akp := set[ml.ID]; akp["kty"] != "AKP" || akp["alg"] != keystore.MLDSA44 || akp["pub"] == "" || akp["priv"] != nil {
		t.Errorf("ML-DSA JWK = %v", akp)
	}
	tok, err := srv.iss.UserToken(context.Background(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	if h, _ := payload(t, tok); h["alg"] != keystore.RS256 || h["kid"] != rs.ID {
		t.Errorf("header = %v", h)
	}
	// HTCondor's verifier accepts it although the set holds an AKP key.
	if _, err := srv.verify(tok, []string{"ap.example.org"}, now); err != nil {
		t.Fatalf("verify with an AKP key in the set: %v", err)
	}
	if algs := srv.iss.Metadata().IDTokenSigningAlgValuesSupported; !slices.Equal(algs, []string{keystore.RS256, keystore.MLDSA44}) {
		t.Errorf("metadata algorithms = %v", algs)
	}
}

// Making a standby algorithm the signing one takes effect at once with the
// key already published, and the dropped algorithm's key leaves the set.
func TestSwitchToStandby(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	es, rs := newKeyAlg(t, keystore.ES256, now.Add(-time.Hour)), newKeyAlg(t, keystore.RS256, now.Add(-time.Hour))
	keys := &fakeKeys{}
	keys.set(es, rs)

	before := newServer(t, keys, func() time.Time { return now }, func(o *Options) {
		o.Algorithm, o.Standby = keystore.ES256, []string{keystore.RS256}
	})
	tok, err := before.iss.UserToken(context.Background(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	if h, _ := payload(t, tok); h["kid"] != es.ID {
		t.Fatalf("before the switch the token is signed by %v", h["kid"])
	}

	after := newServer(t, keys, func() time.Time { return now }, func(o *Options) {
		o.Algorithm, o.Standby = keystore.RS256, nil
	})
	tok, err = after.iss.UserToken(context.Background(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	if h, _ := payload(t, tok); h["kid"] != rs.ID {
		t.Fatalf("after the switch the token is signed by %v", h["kid"])
	}
	if _, err := after.verify(tok, []string{"ap.example.org"}, now); err != nil {
		t.Fatal(err)
	}
	if set := fetchJWKS(t, after); len(set) != 1 || set[rs.ID] == nil {
		t.Errorf("after dropping ES256 the set is %v", set)
	}
}

// An ML-DSA token is a compact JWS whose signature verifies with the
// published AKP key (pure ML-DSA, empty context).
func TestMLDSATokens(t *testing.T) {
	for _, alg := range []string{keystore.MLDSA44, keystore.MLDSA65, keystore.MLDSA87} {
		t.Run(alg, func(t *testing.T) {
			k := newKeyAlg(t, alg, time.Now())
			tok, err := Sign(k, map[string]any{"sub": "alice", "scope": UserScope})
			if err != nil {
				t.Fatal(err)
			}
			h, c := payload(t, tok)
			if h["alg"] != alg || h["kid"] != k.ID || h["typ"] != "JWT" || c["sub"] != "alice" {
				t.Fatalf("header %v claims %v", h, c)
			}
			raw, err := k.PublicJWK()
			if err != nil {
				t.Fatal(err)
			}
			var jwk struct{ Pub string }
			if err := json.Unmarshal(raw, &jwk); err != nil {
				t.Fatal(err)
			}
			pub, _ := base64.RawURLEncoding.DecodeString(jwk.Pub)
			parts := strings.Split(tok, ".")
			sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
			if !keystore.VerifyMLDSA(alg, pub, []byte(parts[0]+"."+parts[1]), sig) {
				t.Fatal("signature does not verify with the published key")
			}
			if keystore.VerifyMLDSA(alg, pub, []byte(parts[0]+"."+parts[1]+"."), sig) {
				t.Fatal("signature verifies over other input")
			}
		})
	}
}

// New refuses a signing algorithm the HTCondor client library cannot
// present, and names that are not algorithms; RS256 and ES256 are always
// presentable.
func TestNewAlgorithmChecks(t *testing.T) {
	for _, a := range []string{keystore.RS256, keystore.ES256} {
		if !Presentable(a) {
			t.Errorf("%s is not presentable", a)
		}
	}
	base := Options{URL: "https://iri.example.org/issuer", Audience: "ap.example.org", Keys: &fakeKeys{}}
	for _, a := range []string{keystore.MLDSA44, keystore.MLDSA65, keystore.MLDSA87} {
		o := base
		o.Algorithm = a
		_, err := New(o)
		if Presentable(a) != (err == nil) {
			t.Errorf("%s: presentable %v, New error %v", a, Presentable(a), err)
		}
		if err != nil && !strings.Contains(err.Error(), "cannot present") {
			t.Errorf("%s: error %v", a, err)
		}
	}
	for _, o := range []Options{
		{Algorithm: "HS256"}, {Algorithm: "none"}, {Standby: []string{"ES384"}},
	} {
		o.URL, o.Audience, o.Keys = base.URL, base.Audience, base.Keys
		if _, err := New(o); err == nil {
			t.Errorf("New(%+v) succeeded", o)
		}
	}
	iss, err := New(base)
	if err != nil || iss.Algorithm() != keystore.RS256 {
		t.Fatalf("default algorithm: %v, %v", iss, err)
	}
}
