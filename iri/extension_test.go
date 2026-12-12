package iri

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
	"github.com/bbockelm/htcondor-iri/principal"
	"github.com/bbockelm/htcondor-iri/spec"
)

// testExtensions are a public read and an admin write that echoes its
// path value and body.
func testExtensions(refused *[]string, mu *sync.Mutex) []Extension {
	return []Extension{
		{
			ID: "x-htcondor-getThing", Method: "GET", Path: ExtensionPrefix + "/thing", Summary: "a thing",
			Response: map[string]any{"type": "object"},
			Serve:    func(*http.Request) (any, error) { return map[string]string{"thing": "yes"}, nil },
		},
		{
			ID: "x-htcondor-setThing", Method: "PUT", Path: ExtensionPrefix + "/admin/thing/{thing_id}", Summary: "set a thing",
			Admin: true, Write: true, RequestBody: map[string]any{"type": "object"},
			Serve: func(r *http.Request) (any, error) {
				b, _ := io.ReadAll(r.Body)
				p, _ := principal.From(r.Context())
				if r.PathValue("thing_id") == "missing" {
					return nil, NotFound("No thing %q.", "missing")
				}
				return map[string]string{"id": r.PathValue("thing_id"), "body": string(b), "by": p.LocalUser}, nil
			},
			Refused: func(_ context.Context, p principal.Principal) {
				mu.Lock()
				defer mu.Unlock()
				*refused = append(*refused, p.LocalUser)
			},
		},
	}
}

func TestExtensions(t *testing.T) {
	var refused []string
	var mu sync.Mutex
	e := newThrottled(t, ratelimit.IncomingConfig{Client: ratelimit.Rate{PerSecond: 100, Burst: 100}}, ThrottleOptions{}, func(d *Deps) {
		d.Extensions = testExtensions(&refused, &mu)
		d.Admins = func(p principal.Principal) bool { return p.LocalUser == "ops" }
	})
	const peer = "192.0.2.10:40000"
	path := ExtensionPrefix + "/admin/thing/t1"
	cases := []struct {
		name, method, path, token string
		code                      int
		body                      string
	}{
		{"public read", "GET", ExtensionPrefix + "/thing", "", 200, `"thing":"yes"`},
		{"no token", "PUT", path, "", 401, "Bearer token"},
		{"bad token", "PUT", path, "bad-token", 401, "Bearer token"},
		{"not an admin", "PUT", path, "alice-token", 403, "administrators"},
		{"admin", "PUT", path, "ops-token", 200, `"id":"t1"`},
		{"admin, error", "PUT", ExtensionPrefix + "/admin/thing/missing", "ops-token", 404, "No thing"},
		{"wrong method", "POST", path, "ops-token", 405, "not allowed"},
		{"unknown path", "GET", ExtensionPrefix + "/nothing", "ops-token", 404, "No such resource"},
	}
	for _, c := range cases {
		r := e.do(c.method, c.path, peer, c.token, `{"a":1}`)
		if r.code != c.code || !strings.Contains(string(r.body), c.body) {
			t.Errorf("%s: %d %s, want %d and %q", c.name, r.code, r.body, c.code, c.body)
		}
	}
	if r := e.do("PUT", path, peer, "ops-token", `{"a":1}`); !strings.Contains(string(r.body), `"by":"ops"`) || !strings.Contains(string(r.body), `{\"a\":1}`) {
		t.Errorf("the extension did not see the caller and body: %s", r.body)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(refused, ",") != "alice" {
		t.Errorf("refusals recorded: %q, want alice once", refused)
	}
}

func TestExtensionsNobodyIsAdminByDefault(t *testing.T) {
	var refused []string
	var mu sync.Mutex
	e := newThrottled(t, ratelimit.IncomingConfig{Client: ratelimit.Rate{PerSecond: 100, Burst: 100}}, ThrottleOptions{}, func(d *Deps) {
		d.Extensions = testExtensions(&refused, &mu)
	})
	if r := e.do("PUT", ExtensionPrefix+"/admin/thing/t1", "192.0.2.10:1", "ops-token", "{}"); r.code != http.StatusForbidden {
		t.Errorf("with no Admins: %d %s", r.code, r.body)
	}
}

func TestExtensionWriteLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var refused []string
		var mu sync.Mutex
		e := newThrottled(t, ratelimit.IncomingConfig{
			Client: ratelimit.Rate{PerSecond: 100, Burst: 100},
			Write:  ratelimit.Rate{PerSecond: 0.2, Burst: 2},
		}, ThrottleOptions{}, func(d *Deps) {
			d.Extensions = testExtensions(&refused, &mu)
			d.Admins = func(p principal.Principal) bool { return p.LocalUser == "ops" }
		})
		const peer = "192.0.2.10:40000"
		for i := range 2 {
			if r := e.do("PUT", ExtensionPrefix+"/admin/thing/t", peer, "ops-token", "{}"); r.code != http.StatusOK {
				t.Fatalf("write %d: %d %s", i+1, r.code, r.body)
			}
		}
		checkTooMany(t, e.do("PUT", ExtensionPrefix+"/admin/thing/t", peer, "ops-token", "{}"), 5, "")
		if r := e.do("GET", ExtensionPrefix+"/thing", peer, "", ""); r.code != http.StatusOK {
			t.Errorf("a read refused by the write limit: %d", r.code)
		}
	})
}

func TestExtensionDocument(t *testing.T) {
	var refused []string
	var mu sync.Mutex
	e := newEnv(t, func(d *Deps) {
		allDeps(d)
		d.Extensions = testExtensions(&refused, &mu)
	})
	doc := servedDoc(t, e)
	paths := doc["paths"].(map[string]any)
	put, _ := paths[ExtensionPrefix+"/admin/thing/{thing_id}"].(map[string]any)["put"].(map[string]any)
	if put == nil {
		t.Fatalf("the admin extension is not in the document")
	}
	if put["operationId"] != "x-htcondor-setThing" || put["tags"].([]any)[0] != ExtensionTag || put["security"] == nil || put["requestBody"] == nil {
		t.Errorf("served operation %v", put)
	}
	responses := put["responses"].(map[string]any)
	for _, code := range []string{"200", "401", "403", "404", "422"} {
		if responses[code] == nil {
			t.Errorf("no %s response documented", code)
		}
	}
	get := paths[ExtensionPrefix+"/thing"].(map[string]any)["get"].(map[string]any)
	if get["security"] != nil || get["responses"].(map[string]any)["403"] != nil {
		t.Errorf("the public extension is documented as secured: %v", get)
	}
	found := false
	for _, tag := range doc["tags"].([]any) {
		found = found || tag.(map[string]any)["name"] == ExtensionTag
	}
	if !found {
		t.Errorf("no %s tag: %v", ExtensionTag, doc["tags"])
	}
	// The specification's operations are unchanged: 47 served (all but
	// chown), plus the two extensions.
	if n := len(docOps(doc)); n != 49 {
		t.Errorf("%d operations in the document, want 49", n)
	}
	b, _ := json.Marshal(doc)
	if !strings.Contains(string(b), `"#/components/schemas/Problem"`) {
		t.Errorf("errors do not refer to the Problem schema")
	}
}

func TestExtensionsRefused(t *testing.T) {
	bad := []Extension{
		{ID: "setThing", Method: "PUT", Path: ExtensionPrefix + "/a", Serve: func(*http.Request) (any, error) { return nil, nil }},
		{ID: "x-htcondor-a", Method: "PUT", Path: APIPrefix + "/a", Serve: func(*http.Request) (any, error) { return nil, nil }},
		{ID: "x-htcondor-a", Method: "PUT", Path: ExtensionPrefix + "/a"},
	}
	for _, e := range bad {
		if _, err := newHandler(Deps{Extensions: []Extension{e}}); err == nil {
			t.Errorf("extension %+v accepted", e)
		}
	}
}

// TestWriteGate: the gate refuses exactly the state-changing operations
// of the specification, with its own answer, and lets reads through.
func TestWriteGate(t *testing.T) {
	gate := func(context.Context) *Error {
		e := Unavailable("The service is read-only: upgrade.")
		e.Header = http.Header{"Retry-After": {"120"}}
		return e
	}
	var refused []string
	var mu sync.Mutex
	e := newEnv(t, func(d *Deps) {
		allDeps(d)
		d.WriteGate = gate
		d.Extensions = testExtensions(&refused, &mu)
		d.Admins = func(p principal.Principal) bool { return p.LocalUser == "alice" }
	})
	official, err := spec.Document()
	if err != nil {
		t.Fatal(err)
	}
	param := regexp.MustCompile(`\{[^}]+\}`)
	gated, passed := 0, 0
	for _, o := range docOps(official) {
		path := param.ReplaceAllStringFunc(o.path, func(p string) string {
			switch p {
			case "{resource_id}":
				if strings.Contains(o.path, "/compute/") {
					return computeID
				}
				return fsID
			}
			return "x"
		})
		r := e.do(o.method, path, goodToken, strings.NewReader("{}"))
		refusedHere := r.code == http.StatusServiceUnavailable && strings.Contains(string(r.body), "read-only")
		switch {
		case o.id == string(OpChown):
			// Not implemented by fakeTasks: 501 comes first.
			if r.code != http.StatusNotImplemented {
				t.Errorf("chown: %d", r.code)
			}
		case Mutating(o.id) && !refusedHere:
			t.Errorf("%s (%s %s) was not refused: %d %s", o.id, o.method, path, r.code, r.body)
		case Mutating(o.id) && r.header.Get("Retry-After") != "120":
			t.Errorf("%s: Retry-After %q", o.id, r.header.Get("Retry-After"))
		case !Mutating(o.id) && refusedHere:
			t.Errorf("%s (%s %s), a read, was refused", o.id, o.method, path)
		}
		if refusedHere {
			gated++
		} else {
			passed++
		}
	}
	// launchJob, updateJob, cancelJob, deleteTask and ten filesystem
	// operations; chown answers 501 here, before the gate.
	if gated != 13 || passed != 35 {
		t.Errorf("%d operations refused, %d passed; want 13 and 35", gated, passed)
	}
	// A test job is a launchJob.
	if r := e.do("POST", "/api/v2/compute/job/"+computeID, goodToken, strings.NewReader(`{"executable":"/bin/true"}`), TestJobHeader, "1"); r.code != http.StatusServiceUnavailable {
		t.Errorf("test job: %d", r.code)
	}
	// Extensions are never gated: an administrator can still act.
	if r := e.do("PUT", ExtensionPrefix+"/admin/thing/t", goodToken, strings.NewReader("{}")); r.code != http.StatusOK {
		t.Errorf("admin extension under the gate: %d %s", r.code, r.body)
	}
}

// TestOperationsClassified: every operation of the pinned specification
// is classified as a read or a change, the table names no other, and an
// unclassified operation is gated unless it is a GET or HEAD.
func TestOperationsClassified(t *testing.T) {
	official, err := spec.Document()
	if err != nil {
		t.Fatal(err)
	}
	ops := docOps(official)
	seen := map[string]bool{}
	for _, o := range ops {
		seen[o.id] = true
		if _, ok := operationWrites[o.id]; !ok {
			t.Errorf("%s (%s %s) is not classified in operationWrites", o.id, o.method, o.path)
		}
	}
	for id := range operationWrites {
		if !seen[id] {
			t.Errorf("operationWrites names %s, which the specification does not have", id)
		}
	}
	if len(ops) != 48 || len(operationWrites) != 48 {
		t.Errorf("%d operations, %d classified", len(ops), len(operationWrites))
	}
	for _, c := range []struct {
		o    operation
		want bool
	}{
		{operation{ID: "newThing", Method: "POST"}, true},
		{operation{ID: "newThing", Method: "DELETE"}, true},
		{operation{ID: "newThing", Method: "GET"}, false},
		{operation{ID: "launchJob", Method: "POST"}, true},
		{operation{ID: "ls", Method: "POST"}, false},
		{operation{ID: "x-htcondor-a", Method: "PUT", ext: &Extension{}}, false},
	} {
		if got := gated(c.o); got != c.want {
			t.Errorf("gated(%s %s) = %v", c.o.Method, c.o.ID, got)
		}
	}
	if !Mutating("newThing") {
		t.Error("an unclassified operation is not a change")
	}
}
