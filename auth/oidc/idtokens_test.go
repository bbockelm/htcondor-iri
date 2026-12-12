package oidc_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/auth/jwtauth"
	"github.com/bbockelm/htcondor-iri/auth/oidc"
	"github.com/bbockelm/htcondor-iri/auth/testtoken"
	"github.com/bbockelm/htcondor-iri/test/tokenissuer"
)

const webClient = "web-client"

func TestIDTokens(t *testing.T) {
	e := setup(t, nil)
	ids, err := e.auth.IDTokens(webClient)
	if err != nil {
		t.Fatal(err)
	}
	idToken := func(mod func(*tokenissuer.Token)) string {
		return e.mint(t, "literal-sub", func(tok *tokenissuer.Token) {
			tok.Audience = []string{webClient}
			tok.Extra = map[string]any{"nonce": "n-1", "azp": webClient}
			if mod != nil {
				mod(tok)
			}
		})
	}
	ctx := context.Background()

	p, err := ids.Verify(ctx, idToken(nil), "n-1")
	if err != nil {
		t.Fatalf("good ID token refused: %v", err)
	}
	if p.LocalUser != "alice" || p.Provider != "cilogon" {
		t.Errorf("principal = %+v, want alice from cilogon", p)
	}
	// No azp is fine: it is checked only when present.
	if _, err := ids.Verify(ctx, idToken(func(tok *tokenissuer.Token) { delete(tok.Extra, "azp") }), "n-1"); err != nil {
		t.Errorf("ID token without azp refused: %v", err)
	}

	refused := []struct {
		name  string
		token string
		nonce string
		want  error
	}{
		{"wrong nonce", idToken(nil), "n-2", oidc.ErrNonce},
		{"no nonce", idToken(func(tok *tokenissuer.Token) { delete(tok.Extra, "nonce") }), "n-1", oidc.ErrNonce},
		{"empty expected nonce", idToken(nil), "", oidc.ErrNonce},
		{"API audience, not the client", idToken(func(tok *tokenissuer.Token) { tok.Audience = []string{aud} }), "n-1", nil},
		{"another client's azp", idToken(func(tok *tokenissuer.Token) { tok.Extra["azp"] = "other" }), "n-1", nil},
		{"expired", idToken(func(tok *tokenissuer.Token) { tok.Bad = tokenissuer.Expired }), "n-1", nil},
		{"unmapped subject", e.mint(t, "nobody", func(tok *tokenissuer.Token) {
			tok.Audience = []string{webClient}
			tok.Extra = map[string]any{"nonce": "n-1"}
		}), "n-1", oidc.ErrUnmapped},
	}
	for _, c := range refused {
		_, err := ids.Verify(ctx, c.token, c.nonce)
		if err == nil {
			t.Errorf("%s: accepted", c.name)
			continue
		}
		if c.want != nil && !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
	if n := len(refused); n != 7 {
		t.Fatalf("%d refusal cases", n)
	}

	// The API authenticator still refuses an ID token: its audience is
	// the web client, not the API.
	if _, err := e.auth.Authenticate(ctx, idToken(nil)); err == nil {
		t.Error("API authenticator accepted an ID token for the web client")
	}
	if _, err := e.auth.IDTokens(""); err == nil {
		t.Error("IDTokens accepted an empty client id")
	}
}

// TestIDTokenFromTestKeyRefused: a temporary (test) key verifies API
// bearer tokens but never an ID token for login.
func TestIDTokenFromTestKeyRefused(t *testing.T) {
	e := setup(t, nil)
	ids, err := e.auth.IDTokens(webClient)
	if err != nil {
		t.Fatal(err)
	}
	priv, err := testtoken.GenerateKey("ES256")
	if err != nil {
		t.Fatal(err)
	}
	exp := time.Now().Add(5 * time.Minute)
	if err := e.auth.Verifier().Keys().AddTemporaryKey(jwtauth.TemporaryKey{Key: priv.Public(), Expires: exp, Subject: "literal-sub"}); err != nil {
		t.Fatal(err)
	}
	mint := func(audience string, extra map[string]any) string {
		tok, err := testtoken.Mint(priv, testtoken.Claims{Issuer: e.iss.URL(), Subject: "literal-sub", Audience: []string{audience}, Expires: exp, Extra: extra}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	ctx := context.Background()
	if p, err := e.auth.Authenticate(ctx, mint(aud, nil)); err != nil || p.TestKey == "" {
		t.Fatalf("bearer token from the test key: %+v %v", p, err)
	}
	if _, err := ids.Verify(ctx, mint(webClient, map[string]any{"nonce": "n-1", "azp": webClient}), "n-1"); !errors.Is(err, oidc.ErrTestKeyLogin) {
		t.Errorf("ID token from the test key: %v, want ErrTestKeyLogin", err)
	}
}
