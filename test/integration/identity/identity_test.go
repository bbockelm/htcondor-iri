//go:build linux || darwin

// Package identity_test checks the account directory and identity links
// end to end against a personal HTCondor (internal/condortest): a user
// disabled with condor_qusers is refused within the cache window on the
// API, the session-token mint and the event stream, and accepted again
// once enabled; an identity link written to htcondordb maps a token.
package identity_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/internal/condortest"
	"github.com/bbockelm/htcondor-iri/test/tokenissuer"
)

// ext is an external issuer whose identities map only through links.
var ext *tokenissuer.Issuer

// The cache is two seconds, so a change shows within a few.
func TestMain(m *testing.M) {
	os.Exit(condortest.Run(m, condortest.Options{
		Users: []string{"alice", "bob", "carol"},
		Config: "IRI_ACCOUNT_DIRECTORY_CACHE_TTL = 2\n" +
			"IRI_ACCOUNT_DIRECTORY_MAX_STALENESS = 10\n" +
			"IRI_LINK_CACHE_TTL = 1\n",
		Setup: func(s *condortest.Setup) error {
			srv := httptest.NewUnstartedServer(nil)
			srv.Start()
			iss, err := tokenissuer.New(tokenissuer.Options{URL: srv.URL})
			if err != nil {
				return err
			}
			srv.Config.Handler = iss.Handler()
			s.Cleanup(srv.Close)
			ext = iss
			s.AddConfig("IRI_AUTH_PROVIDERS = $(IRI_AUTH_PROVIDERS) ext")
			s.AddConfig("IRI_AUTH_ext_TYPE = oidc")
			s.AddConfig("IRI_AUTH_ext_ISSUER = %s", srv.URL)
			s.AddConfig("IRI_AUTH_ext_AUDIENCE = %s", s.URL)
			s.AddConfig("IRI_AUTH_ext_LINKS = true")
			return nil
		},
	}))
}

func qusers(ctx context.Context, t *testing.T, env *condortest.Env, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(ctx, "condor_qusers", args...)
	cmd.Env = env.CondorEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("condor_qusers %s: %v: %s", strings.Join(args, " "), err, out)
	}
}

// whoami is the status and body of GET /account/whoami as user.
func whoami(ctx context.Context, t *testing.T, c *condortest.Client) (int, map[string]any) {
	t.Helper()
	r, err := c.Do(ctx, "GET", "/account/whoami", nil, nil)
	if err != nil {
		t.Fatalf("whoami: %v", err)
	}
	var body map[string]any
	_ = json.Unmarshal(r.Body, &body)
	return r.Status, body
}

// TestSuspension: bob is disabled with condor_qusers: within the cache
// window the API answers 403 account-suspended with the reason, his web
// session's stream closes and the session ends (the mint answers 401),
// and alice is unaffected; enabled again, his token is accepted.
func TestSuspension(t *testing.T) {
	env := condortest.Get(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	checks := condortest.NewChecks(t)
	bob, alice := env.Client("bob"), env.Client("alice")
	code, _ := whoami(ctx, t, bob)
	checks.Check("active", code == http.StatusOK, "bob before: %d", code)
	// The schedd keeps a record of a user who has submitted; condor_qusers
	// -add makes one ahead of time.
	qusers(ctx, t, env, "-add", "bob")

	web := env.WebLogin(t, "bob")
	csrf, err := web.CSRF(ctx)
	if err != nil || csrf == "" {
		t.Fatalf("csrf %q %v", csrf, err)
	}
	r, err := web.Send(ctx, "POST", "/web/api/token", csrf, nil)
	checks.Check("mint", err == nil && r.Status == http.StatusOK, "mint before the suspension: %v", err)
	stream, err := web.Stream(ctx, "/web/api/events")
	if err != nil || stream.StatusCode != http.StatusOK {
		t.Fatalf("stream: %v %v", stream, err)
	}
	defer func() { _ = stream.Body.Close() }()
	closed := make(chan error, 1)
	go func() {
		rd := bufio.NewReader(stream.Body)
		for {
			if _, err := rd.ReadString('\n'); err != nil {
				closed <- err
				return
			}
		}
	}()

	disabledAt := time.Now()
	qusers(ctx, t, env, "-disable", "bob", "-reason", "tier1 review")
	var body map[string]any
	err = condortest.Poll(ctx, 30*time.Second, 200*time.Millisecond, func(ctx context.Context) (bool, error) {
		code, b := whoami(ctx, t, bob)
		body = b
		return code == http.StatusForbidden, nil
	})
	if err != nil {
		t.Fatalf("bob was not refused: %v (last %v)", err, body)
	}
	took := time.Since(disabledAt)
	t.Logf("bob refused %s after condor_qusers -disable", took.Round(time.Millisecond))
	typ, _ := body["type"].(string)
	checks.Check("problem", strings.HasSuffix(typ, "/problems/account-suspended"), "type %v", body["type"])
	d, _ := body["detail"].(string)
	checks.Check("reason", strings.Contains(d, "bob is suspended") && strings.Contains(d, "tier1 review"), "detail %q", d)
	checks.Check("window", took < 15*time.Second, "refused %s after the change", took)
	// The stream closes, and the session is gone.
	select {
	case err := <-closed:
		checks.Check("stream", err != nil, "bob's event stream ended (%v)", err)
	case <-ctx.Done():
		t.Fatal("bob's event stream stayed open")
	}
	r, err = web.Send(ctx, "POST", "/web/api/token", csrf, nil)
	checks.Check("mint refused", err == nil && (r.Status == http.StatusUnauthorized || r.Status == http.StatusForbidden), "mint after: %v %v", r, err)
	code, _ = whoami(ctx, t, alice)
	checks.Check("others", code == http.StatusOK, "alice while bob is suspended: %d", code)

	qusers(ctx, t, env, "-enable", "bob")
	err = condortest.Poll(ctx, 30*time.Second, 200*time.Millisecond, func(ctx context.Context) (bool, error) {
		code, _ := whoami(ctx, t, bob)
		return code == http.StatusOK, nil
	})
	checks.Check("enabled", err == nil, "bob accepted again: %v", err)
	checks.Done(9)
}

// TestLinkMapsAToken: an identity of an issuer no mapfile lists is
// refused; linked to carol by the CLI (as the server's identity, in
// htcondordb's iri_identity_links), its token acts as carol and the
// administrators' list shows the link; unlinked, it is refused again.
func TestLinkMapsAToken(t *testing.T) {
	env := condortest.Get(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	checks := condortest.NewChecks(t)
	tok, err := ext.Mint(tokenissuer.Token{Subject: "ext-carol", Audience: []string{env.URL}, Lifetime: 10 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	c := env.ClientWithToken(tok)
	code, _ := whoami(ctx, t, c)
	checks.Check("unlinked", code == http.StatusUnauthorized, "before the link: %d", code)

	out, errOut, err := env.IRI(ctx, "identity", "link", "-user", "carol", "-provider", "ext", "-subject", "ext-carol")
	if err != nil {
		t.Fatalf("identity link: %v\n%s%s", err, out, errOut)
	}
	id := strings.TrimSpace(out)
	var body map[string]any
	err = condortest.Poll(ctx, 20*time.Second, 200*time.Millisecond, func(ctx context.Context) (bool, error) {
		code, b := whoami(ctx, t, c)
		body = b
		return code == http.StatusOK, nil
	})
	checks.Check("linked", err == nil && body["username"] == "carol", "whoami %v %v", body, err)

	r, err := env.Client("alice").Do(ctx, "GET", "/x-htcondor/admin/identities?user=carol", nil, nil)
	checks.Check("admin list", err == nil && r.Status == http.StatusOK && strings.Contains(string(r.Body), id), "list: %v %s", err, r.Body)
	// bob cannot take it.
	out2, errOut2, err := env.IRI(ctx, "identity", "link", "-user", "bob", "-provider", "ext", "-subject", "ext-carol")
	checks.Check("first link wins", err != nil && strings.Contains(out2+errOut2, "another account"), "relink to bob: %v %s%s", err, out2, errOut2)

	if out, errOut, err := env.IRI(ctx, "identity", "unlink", id); err != nil {
		t.Fatalf("identity unlink: %v\n%s%s", err, out, errOut)
	}
	err = condortest.Poll(ctx, 20*time.Second, 200*time.Millisecond, func(ctx context.Context) (bool, error) {
		code, _ := whoami(ctx, t, c)
		return code == http.StatusUnauthorized, nil
	})
	checks.Check("unlinked again", err == nil, "after the unlink: %v", err)
	checks.Done(5)
}
