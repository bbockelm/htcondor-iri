package scimserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bbockelm/htcondor-iri/identity"
	"github.com/bbockelm/htcondor-iri/store"
)

const (
	cilogon = "https://cilogon.example.org"
	secret  = "provisioner-secret"
)

type fixture struct {
	h      http.Handler
	links  *identity.Store
	linker *identity.Linker
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	sum := sha256.Sum256([]byte(secret))
	file := filepath.Join(t.TempDir(), "clients")
	if err := os.WriteFile(file, []byte("# clients\ncomanage "+hex.EncodeToString(sum[:])+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	links := identity.NewStore(store.NewMemory(), -1, nil)
	linker := identity.NewLinker(identity.LinkerOptions{Store: links, Enabled: func(p string) (string, bool) { return cilogon, p == "cilogon" }})
	s, err := New(Options{Linker: linker, ClientsFile: file, PublicURL: "https://iri.example.org",
		Providers: func() map[string]string { return map[string]string{"cilogon": cilogon} },
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{h: s.Mount(http.NotFoundHandler()), links: links, linker: linker}
}

func (f *fixture) do(t *testing.T, method, path, tok, body string) (int, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if tok != "" {
		r.Header.Set("Authorization", "Bearer "+tok)
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func ids(v any) []string {
	var out []string
	list, _ := v.([]any)
	for _, x := range list {
		m := x.(map[string]any)
		out = append(out, m["subject"].(string))
	}
	return out
}

func putBody(subs ...string) string {
	var list []Identity
	for _, s := range subs {
		list = append(list, Identity{Issuer: cilogon, Subject: s})
	}
	b, _ := json.Marshal(map[string]any{"schemas": []string{SchemaUser, SchemaExtension}, "userName": "alice",
		"displayName": "ignored", SchemaExtension: map[string]any{"identities": list}})
	return string(b)
}

// TestProvisioning: a PUT sets the account's provisioned links and leaves
// the links the user made; a later PUT removes only provisioned ones; a
// PATCH adds and removes; an identity linked to another account is 409
// uniqueness; a client without the secret is 401.
func TestProvisioning(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	// alice made a link herself; bob holds "taken".
	if _, err := f.linker.Link(ctx, "alice", identity.Proof{Provider: "cilogon", Issuer: cilogon, Subject: "self", Via: identity.ViaBrowser}, identity.Actor{User: "alice"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.linker.Link(ctx, "bob", identity.Proof{Provider: "cilogon", Issuer: cilogon, Subject: "taken", Via: identity.ViaBrowser}, identity.Actor{User: "bob"}); err != nil {
		t.Fatal(err)
	}
	if code, _ := f.do(t, "GET", "/scim/v2/Users/alice", "", ""); code != http.StatusUnauthorized {
		t.Errorf("no secret: %d", code)
	}
	if code, _ := f.do(t, "GET", "/scim/v2/Users/alice", "wrong", ""); code != http.StatusUnauthorized {
		t.Errorf("wrong secret: %d", code)
	}
	code, u := f.do(t, "PUT", "/scim/v2/Users/alice", secret, putBody("p1", "p2", "self"))
	ext, _ := u[SchemaExtension].(map[string]any)
	if code != http.StatusOK || strings.Join(ids(ext["identities"]), ",") != "p1,p2" || strings.Join(ids(ext["selfLinkedIdentities"]), ",") != "self" {
		t.Fatalf("PUT: %d %v", code, u)
	}
	// The self link stays the user's.
	if l, ok, _ := f.links.Lookup(ctx, cilogon, "self"); !ok || l.Via != identity.ViaBrowser {
		t.Errorf("self link %+v", l)
	}
	// A PUT without p1 and self: p1 goes, self stays.
	code, u = f.do(t, "PUT", "/scim/v2/Users/alice", secret, putBody("p2"))
	ext, _ = u[SchemaExtension].(map[string]any)
	if code != http.StatusOK || strings.Join(ids(ext["identities"]), ",") != "p2" || strings.Join(ids(ext["selfLinkedIdentities"]), ",") != "self" {
		t.Fatalf("second PUT: %d %v", code, u)
	}
	// Taken by bob: 409 uniqueness, nothing changes.
	code, e := f.do(t, "PUT", "/scim/v2/Users/alice", secret, putBody("p2", "taken"))
	if code != http.StatusConflict || e["scimType"] != "uniqueness" || strings.Contains(e["detail"].(string), "bob") {
		t.Errorf("taken: %d %v", code, e)
	}
	// PATCH add and remove.
	patch := `{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[` +
		`{"op":"add","path":"` + SchemaExtension + `:identities","value":[{"issuer":"` + cilogon + `","subject":"p3"}]},` +
		`{"op":"remove","path":"` + SchemaExtension + `:identities","value":[{"issuer":"` + cilogon + `","subject":"p2"}]},` +
		`{"op":"replace","path":"displayName","value":"x"}]}`
	code, u = f.do(t, "PATCH", "/scim/v2/Users/alice", secret, patch)
	ext, _ = u[SchemaExtension].(map[string]any)
	if code != http.StatusOK || strings.Join(ids(ext["identities"]), ",") != "p3" {
		t.Errorf("PATCH: %d %v", code, u)
	}
	// Filter by userName.
	code, list := f.do(t, "GET", `/scim/v2/Users?filter=userName%20eq%20%22alice%22`, secret, "")
	if code != http.StatusOK || list["totalResults"] != float64(1) {
		t.Errorf("filter: %d %v", code, list)
	}
	if code, _ := f.do(t, "GET", `/scim/v2/Users?filter=active%20eq%20true`, secret, ""); code != http.StatusBadRequest {
		t.Errorf("another filter: %d", code)
	}
	// An unknown issuer, and a userName change.
	bad := strings.ReplaceAll(putBody("p9"), cilogon, "https://unknown.example.org")
	if code, _ := f.do(t, "PUT", "/scim/v2/Users/alice", secret, bad); code != http.StatusBadRequest {
		t.Errorf("unknown issuer: %d", code)
	}
	if code, _ := f.do(t, "PUT", "/scim/v2/Users/carol", secret, putBody("p9")); code != http.StatusBadRequest {
		t.Errorf("userName change: %d", code)
	}
	// Provisioned links carry Via provisioned.
	links, _ := f.links.List(ctx, identity.Filter{User: "alice", Via: identity.ViaProvisioned})
	if len(links) != 1 || links[0].Subject != "p3" || links[0].LinkedBy != "scim:comanage" {
		t.Errorf("provisioned %+v", links)
	}
}
