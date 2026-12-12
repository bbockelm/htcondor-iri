package webui

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
	"github.com/bbockelm/htcondor-iri/test/webui/fakecompute"
)

// apiEnv is an env whose web interface is mounted on the real API handler
// (iri.New) over a fake compute backend.
type apiEnv struct {
	*env
	compute *fakecompute.Compute
	res     string // the compute resource's id
	catalog iri.Catalog
}

// mountAPI mounts the web interface on a new API handler over the fake
// backends, with the session tokens of the current server.
func (e *apiEnv) mountAPI() {
	api := iri.New(iri.Deps{
		Catalog:        e.catalog,
		Authenticators: []principal.Authenticator{e.srv.SessionTokens(), e.srv.o.Login.Provider},
		Compute:        e.compute,
		Account:        fakecompute.Account{},
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	e.http.Config.Handler = e.srv.Mount(api)
}

func newAPIEnv(t *testing.T, mod ...func(*Options)) *apiEnv {
	t.Helper()
	cfg, err := config.FromParams(mapParams{
		"IRI_FACILITY_NAME": "Test Facility", "IRI_FACILITY_SHORT_NAME": "test",
		"IRI_COMPUTE_RESOURCES": "pool",
	})
	if err != nil {
		t.Fatal(err)
	}
	var res string
	for _, r := range cfg.Resources() {
		if r.Kind == config.KindCompute {
			res = r.ID
		}
	}
	mods := append([]func(*Options){func(o *Options) {
		o.Resources = []Resource{{ID: res, Name: "pool", Kind: "compute"}, {ID: "res-home", Name: "home", Kind: "filesystem"}}
	}}, mod...)
	e := newEnv(t, mods...)
	a := &apiEnv{env: e, compute: fakecompute.New(500), res: res, catalog: cfg.Catalog(time.Now())}
	a.mountAPI()
	return a
}

// csrf returns the headers a page sends on a state-changing request.
func (b *browser) csrf() http.Header {
	return http.Header{"X-Csrf-Token": {b.session().CSRFToken}, "Origin": {b.e.http.URL}, "Sec-Fetch-Site": {"same-origin"}}
}

// post sends a JSON body with headers h.
func (b *browser) post(path string, body any, h http.Header) (int, map[string]any) {
	b.t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", b.e.http.URL+path, strings.NewReader(string(raw)))
	for k, v := range h {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", "application/json")
	for _, c := range b.cookies {
		req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	resp, err := noRedirect.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// token mints a session token for the browser's session.
func (b *browser) token() string {
	b.t.Helper()
	code, out := b.post("/web/api/token", nil, b.csrf())
	if code != http.StatusOK {
		b.t.Fatalf("mint: %d %v", code, out)
	}
	return out["access_token"].(string)
}

// api calls the API with a bearer token; body is JSON unless nil.
func (e *apiEnv) api(method, path, token string, body any, h http.Header) (int, map[string]any) {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = strings.NewReader(string(raw))
	}
	req, _ := http.NewRequest(method, e.http.URL+path, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range h {
		req.Header[k] = v
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}
