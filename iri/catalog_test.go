package iri

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"regexp"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers/gorillamux"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/spec"
)

func TestFacilityAndSites(t *testing.T) {
	e := newEnv(t, nil)
	var f map[string]any
	e.get("/api/v2/facility", "").json(t, &f)
	if f["id"] != "fac" || f["self_uri"] != "http://example.com/api/v2/facility" || f["support_uri"] != "https://support.example.org" {
		t.Errorf("facility %v", f)
	}
	links := f["_links"].(map[string]any)
	if links["help"] == nil || links["iri:has-site"] == nil || links["curies"] == nil {
		t.Errorf("facility links %v", links)
	}
	siteURIs := f["site_uris"].([]any)
	if len(siteURIs) != 1 || siteURIs[0] != "http://example.com/api/v2/facility/sites/"+siteID {
		t.Errorf("site_uris %v", siteURIs)
	}

	var sites []map[string]any
	e.get("/api/v2/facility/sites?short_name=nomatch", "").json(t, &sites)
	if len(sites) != 0 {
		t.Errorf("filtered sites %v", sites)
	}
	e.get("/api/v2/facility/sites?name=Site", "").json(t, &sites)
	if len(sites) != 1 || sites[0]["operating_organization"] != "Org" {
		t.Errorf("sites %v", sites)
	}
	resURIs := sites[0]["resource_uris"].([]any)
	if len(resURIs) != 2 {
		t.Errorf("resource_uris %v", resURIs)
	}
	checkProblem(t, e.get("/api/v2/facility/sites/nope", ""), http.StatusNotFound)
	if r := e.get("/api/v2/facility/sites/"+siteID+"?modified_since=2027-01-01T00:00:00Z", ""); r.code != http.StatusNotModified {
		t.Errorf("site modified_since: %d", r.code)
	}
	if r := e.get("/api/v2/facility?modified_since=2026-01-01T00:00:00Z", ""); r.code != http.StatusOK {
		t.Errorf("facility modified_since in the past: %d", r.code)
	}
}

func TestResourceLinks(t *testing.T) {
	e := newEnv(t, allDeps)
	var rs []map[string]any
	e.get("/api/v2/status/resources", "").json(t, &rs)
	if len(rs) != 2 {
		t.Fatalf("resources %v", rs)
	}
	pool, home := rs[0], rs[1]
	if pool["current_status"] != "up" || home["current_status"] != "unknown" {
		t.Errorf("statuses %v %v", pool["current_status"], home["current_status"])
	}
	if eps := pool["supported_endpoints"].([]any); len(eps) != 1 || eps[0] != "compute" {
		t.Errorf("pool endpoints %v", eps)
	}
	if eps := home["supported_endpoints"].([]any); len(eps) != 1 || eps[0] != "filesystem" {
		t.Errorf("home endpoints %v", eps)
	}
	pl := pool["_links"].(map[string]any)
	for _, rel := range []string{"self", "curies", "iri:located-at", "service-desc", "iri:submit-job", "iri:update-job", "iri:get-job", "iri:query-jobs", "iri:cancel-job"} {
		if pl[rel] == nil {
			t.Errorf("pool lacks %s", rel)
		}
	}
	if pl["iri:located-at"].(map[string]any)["href"] != pool["site_uri"] {
		t.Errorf("located-at %v != site_uri %v", pl["iri:located-at"], pool["site_uri"])
	}
	// The compute capability (node-hours) is the pool's, not home's.
	wantCap := "http://example.com/api/v2/account/capabilities/cpu"
	if cu, _ := pool["capability_uris"].([]any); len(cu) != 1 || cu[0] != wantCap {
		t.Errorf("pool capability_uris %v, want [%s]", pool["capability_uris"], wantCap)
	}
	if hc, _ := pl["iri:has-capability"].([]any); len(hc) != 1 || hc[0].(map[string]any)["href"] != wantCap {
		t.Errorf("pool iri:has-capability %v, want one link to %s", pl["iri:has-capability"], wantCap)
	}
	if cu, _ := home["capability_uris"].([]any); len(cu) != 0 || home["_links"].(map[string]any)["iri:has-capability"] != nil {
		t.Errorf("home links a capability: %v", home["capability_uris"])
	}
	hl := home["_links"].(map[string]any)
	if hl["iri:change-file-owner"] != nil {
		t.Error("chown is unsupported but advertised")
	}
	for _, rel := range []string{"iri:list-directory", "iri:upload-file", "iri:resolve-storage-locations", "iri:get-storage-access-endpoints", "service-desc"} {
		if hl[rel] == nil {
			t.Errorf("home lacks %s", rel)
		}
	}
	if hl["iri:submit-job"] != nil || pl["iri:list-directory"] != nil {
		t.Error("operations advertised on the wrong kind of resource")
	}

	// With no backends, resources advertise no operations at all.
	bare := newEnv(t, nil)
	var bareRs []map[string]any
	bare.get("/api/v2/status/resources", "").json(t, &bareRs)
	for _, r := range bareRs {
		for rel := range r["_links"].(map[string]any) {
			if rel != "self" && rel != "curies" && rel != "iri:located-at" {
				t.Errorf("bare resource advertises %s", rel)
			}
		}
		if _, ok := r["supported_endpoints"]; ok {
			t.Errorf("bare resource has supported_endpoints %v", r["supported_endpoints"])
		}
	}

	var one map[string]any
	e.get("/api/v2/status/resources/"+fsID, "").json(t, &one)
	if one["id"] != fsID {
		t.Errorf("resource %v", one)
	}
	checkProblem(t, e.get("/api/v2/status/resources/nope", ""), http.StatusNotFound)
}

func TestResourceFilters(t *testing.T) {
	e := newEnv(t, allDeps)
	count := func(q string) int {
		var rs []any
		e.get("/api/v2/status/resources"+q, "").json(t, &rs)
		return len(rs)
	}
	for q, want := range map[string]int{
		"": 2,
		"?resource_type=urn:doe-iri:resource:storage":            1,
		"?resource_type=urn:doe-iri:resource:storage:filesystem": 1,
		"?resource_type=urn:doe-iri:resource:stor":               0,
		"?resource_type=urn:doe-iri:resource:compute:system":     1,
		"?current_status=up":                                     1,
		"?group=storage":                                         1,
		"?name=pool":                                             1,
		"?description=hom":                                       1,
		"?capability=cpu":                                        1,
		"?capability=nope":                                       0,
		"?capability=nope&capability=cpu":                        1,
		"?limit=1":                                               1,
		"?offset=1":                                              1,
		"?offset=5":                                              0,
		"?modified_since=2027-01-01T00:00:00Z":                   0,
		"?modified_since=2026-12-01T12:00:00Z":                   2,
		"?limit=0":                                               0,
		"?resource_type=urn:doe-iri:resource:compute":            1,
		"?capability=":                                           0,
		"?offset=149551536405547076519225723357013175089":        0,
	} {
		if got := count(q); got != want {
			t.Errorf("%s: %d resources, want %d", q, got, want)
		}
	}
	var cr []any
	e.get("/api/v2/compute/resources", goodToken).json(t, &cr)
	if len(cr) != 1 {
		t.Errorf("compute resources %v", cr)
	}
	r := e.do("POST", "/api/v2/filesystem/resources", goodToken, nil)
	r.json(t, &cr)
	if len(cr) != 1 {
		t.Errorf("filesystem resources %s", r.body)
	}
}

func TestStatusFailureKeepsAnswering(t *testing.T) {
	e := newEnv(t, func(d *Deps) { d.Status = &fakeStatus{statusErr: errors.New("htcondordb down")} })
	var rs []map[string]any
	r := e.get("/api/v2/status/resources", "")
	if r.code != http.StatusOK {
		t.Fatalf("%d", r.code)
	}
	r.json(t, &rs)
	for _, res := range rs {
		if res["current_status"] != "unknown" {
			t.Errorf("status %v", res["current_status"])
		}
	}
}

func TestIncidentsAndEvents(t *testing.T) {
	e := newEnv(t, nil)
	var inc map[string]any
	e.get("/api/v2/status/incidents/inc1", "").json(t, &inc)
	if inc["self_uri"] != "http://example.com/api/v2/status/incidents/inc1" {
		t.Errorf("incident %v", inc)
	}
	if ru := inc["resource_uris"].([]any); len(ru) != 1 || ru[0] != "http://example.com/api/v2/status/resources/"+computeID {
		t.Errorf("resource_uris %v", ru)
	}
	links := inc["_links"].(map[string]any)
	if links["iri:has-event"] == nil || links["iri:may-impact"] == nil {
		t.Errorf("incident links %v", links)
	}

	var ev2 map[string]any
	r := e.get("/api/v2/status/events/ev2", "")
	r.json(t, &ev2)
	if v, ok := ev2["incident_uri"]; !ok || v != nil {
		t.Errorf("incident_uri must be present and null: %s", r.body)
	}
	var ev1 map[string]any
	e.get("/api/v2/status/events/ev1", "").json(t, &ev1)
	if ev1["incident_uri"] != "http://example.com/api/v2/status/incidents/inc1" || ev1["_links"].(map[string]any)["iri:generated-by"] == nil {
		t.Errorf("ev1 %v", ev1)
	}

	count := func(path string) int {
		var l []any
		e.get(path, "").json(t, &l)
		return len(l)
	}
	for path, want := range map[string]int{
		"/api/v2/status/incidents":                                  1,
		"/api/v2/status/incidents?type=unplanned":                   0,
		"/api/v2/status/incidents?resource_id=" + computeID:         1,
		"/api/v2/status/incidents?resource_id=" + fsID:              0,
		"/api/v2/status/incidents?time=2026-12-01T13:00:00Z":        1,
		"/api/v2/status/incidents?time=2026-12-01T15:00:00Z":        0,
		"/api/v2/status/incidents?to=2026-12-02T00:00:00Z":          1,
		"/api/v2/status/incidents?from=2026-12-02T00:00:00Z":        0,
		"/api/v2/status/incidents?resolution=pending&status=down":   1,
		"/api/v2/status/events":                                     2,
		"/api/v2/status/events?incident_id=inc1":                    1,
		"/api/v2/status/events?status=up":                           1,
		"/api/v2/status/events?from=2026-12-01T13:00:00Z":           1,
		"/api/v2/status/events?to=2026-12-01T13:00:00Z":             1,
		"/api/v2/status/events?time=2026-12-01T12:00:00Z":           1,
		"/api/v2/status/events?limit=1":                             1,
		"/api/v2/status/events?modified_since=2026-12-01T13:00:00Z": 1,
	} {
		if got := count(path); got != want {
			t.Errorf("%s: %d, want %d", path, got, want)
		}
	}
	checkProblem(t, e.get("/api/v2/status/events/nope", ""), http.StatusNotFound)
}

// servedDoc fetches the served document.
func servedDoc(t *testing.T, e *env, hdr ...string) map[string]any {
	t.Helper()
	r := e.do("GET", "/api/v2/openapi.json", "", nil, hdr...)
	if r.code != http.StatusOK || r.header.Get("Content-Type") != "application/json" {
		t.Fatalf("openapi %d %q", r.code, r.header.Get("Content-Type"))
	}
	var doc map[string]any
	r.json(t, &doc)
	return doc
}

type servedOp struct {
	method, path, id string
	relations        []string
}

func docOps(doc map[string]any) []servedOp {
	var out []servedOp
	for path, item := range doc["paths"].(map[string]any) {
		for method, raw := range item.(map[string]any) {
			op := raw.(map[string]any)
			so := servedOp{method: strings.ToUpper(method), path: path, id: op["operationId"].(string)}
			if rels, ok := op["x-iri-relation"].([]any); ok {
				for _, r := range rels {
					so.relations = append(so.relations, r.(string))
				}
			}
			out = append(out, so)
		}
	}
	return out
}

func TestOverlay(t *testing.T) {
	official, err := spec.Document()
	if err != nil {
		t.Fatal(err)
	}
	if n := len(docOps(official)); n != 48 {
		t.Fatalf("official document has %d operations, want 48", n)
	}

	// No backends: only facility, status and whoami remain.
	bare := servedDoc(t, newEnv(t, func(d *Deps) { d.Status = nil }))
	ids := map[string]bool{}
	for _, o := range docOps(bare) {
		ids[o.id] = true
		if len(o.relations) != 0 {
			t.Errorf("%s keeps a relation binding", o.id)
		}
	}
	want := []string{"getFacility", "getSites", "getSite", "getResources", "getResource", "whoami"}
	if len(ids) != len(want) {
		t.Errorf("bare document has %v", ids)
	}
	for _, id := range want {
		if !ids[id] {
			t.Errorf("bare document lacks %s", id)
		}
	}

	// Everything but chown, behind a trusted proxy (httptest's peer).
	e := newEnv(t, func(d *Deps) {
		allDeps(d)
		d.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("192.0.2.1/32")}
	})
	doc := servedDoc(t, e, "X-Forwarded-Proto", "https", "X-Forwarded-Host", "iri.example.org", "X-Forwarded-Prefix", "/gw/")
	ops := docOps(doc)
	if len(ops) != 47 {
		t.Errorf("%d operations served, want 47", len(ops))
	}
	bound := map[string]int{}
	for _, o := range ops {
		if o.id == "chown" {
			t.Error("chown is served")
		}
		if rel, ok := operationRelations[o.id]; ok {
			if len(o.relations) != 1 || o.relations[0] != relBase+rel {
				t.Errorf("%s relations %v", o.id, o.relations)
			}
		}
		for _, r := range o.relations {
			bound[r]++
		}
	}
	if len(bound) != 24 {
		t.Errorf("%d relations bound, want 24", len(bound))
	}
	for r, n := range bound {
		if n != 1 {
			t.Errorf("%s bound %d times", r, n)
		}
	}
	servers := doc["servers"].([]any)
	if len(servers) != 1 || servers[0].(map[string]any)["url"] != "https://iri.example.org/gw" {
		t.Errorf("servers %v", servers)
	}
	scheme := doc["components"].(map[string]any)["securitySchemes"].(map[string]any)["HTTPBearer"].(map[string]any)
	if scheme["scheme"] != "bearer" || scheme["bearerFormat"] != "JWT" {
		t.Errorf("security scheme %v", scheme)
	}
	if doc["openapi"] != "3.1.0" {
		t.Errorf("openapi %v", doc["openapi"])
	}
	info := doc["info"].(map[string]any)
	if !strings.Contains(info["title"].(string), "Test Facility") || info["version"] != "2.0.0" {
		t.Errorf("info %v", info)
	}

	// The configured public URL wins over request headers, and both paths
	// serve the same document.
	pub := newEnv(t, func(d *Deps) { d.PublicURL = "https://pub.example.org/" })
	r1 := pub.do("GET", "/openapi.json", "", nil, "X-Forwarded-Host", "elsewhere.example.org")
	r2 := pub.get("/api/v2/openapi.json", "")
	if !bytes.Equal(r1.body, r2.body) {
		t.Error("the two OpenAPI paths differ")
	}
	var pd map[string]any
	r1.json(t, &pd)
	if u := pd["servers"].([]any)[0].(map[string]any)["url"]; u != "https://pub.example.org" {
		t.Errorf("public url server %v", u)
	}
}

// TestAdvertisedLinksAreBound follows every operation link the resources
// advertise to exactly one bound operation in the served document, and
// checks the href is an instance of that operation's path.
func TestAdvertisedLinksAreBound(t *testing.T) {
	e := newEnv(t, allDeps)
	doc := servedDoc(t, e)
	server := doc["servers"].([]any)[0].(map[string]any)["url"].(string)
	byRel := map[string][]servedOp{}
	for _, o := range docOps(doc) {
		for _, r := range o.relations {
			byRel[r] = append(byRel[r], o)
		}
	}
	var rs []map[string]any
	e.get("/api/v2/status/resources", "").json(t, &rs)
	checked := 0
	for _, res := range rs {
		id := res["id"].(string)
		links := res["_links"].(map[string]any)
		if links["service-desc"] == nil {
			t.Errorf("%s advertises operations without service-desc", id)
		}
		for rel, raw := range links {
			if !strings.HasPrefix(rel, "iri:") {
				continue
			}
			name := strings.TrimPrefix(rel, "iri:")
			if _, isOp := operationRelationNames()[name]; !isOp {
				continue
			}
			ops := byRel[relBase+name]
			if len(ops) != 1 {
				t.Errorf("%s: %d bound operations", rel, len(ops))
				continue
			}
			link := raw.(map[string]any)
			href := link["href"].(string)
			href = strings.TrimSuffix(href, "{?path}")
			// Bind resource_id; leave other variables as written.
			want := server + strings.ReplaceAll(ops[0].path, "{resource_id}", id)
			if href != want {
				t.Errorf("%s href %s is not %s", rel, href, want)
			}
			if strings.Contains(href, "{") != (link["templated"] == true) && !strings.HasSuffix(link["href"].(string), "{?path}") {
				t.Errorf("%s templated flag wrong: %v", rel, link)
			}
			if link["type"] != nil || link["profile"] != nil {
				t.Errorf("%s carries a type or profile: %v", rel, link)
			}
			checked++
		}
	}
	// 5 compute + 17 filesystem (no chown) + 2 storage.
	if checked != 24 {
		t.Errorf("checked %d links, want 24", checked)
	}
}

func operationRelationNames() map[string]bool {
	out := map[string]bool{}
	for _, r := range operationRelations {
		out[r] = true
	}
	return out
}

// TestResponsesMatchSchema validates the public responses against the
// pinned schema.
func TestResponsesMatchSchema(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(spec.YAML())
	if err != nil {
		t.Fatal(err)
	}
	doc.Servers = nil
	router, err := gorillamux.NewRouter(doc)
	if err != nil {
		t.Fatal(err)
	}
	e := newEnv(t, allDeps)
	paths := []string{
		"/api/v2/facility", "/api/v2/facility/sites", "/api/v2/facility/sites/" + siteID,
		"/api/v2/status/resources", "/api/v2/status/resources/" + computeID, "/api/v2/status/resources/" + fsID,
		"/api/v2/status/incidents", "/api/v2/status/incidents/inc1",
		"/api/v2/status/events", "/api/v2/status/events/ev1", "/api/v2/status/events/ev2",
		"/api/v2/status/resources/nope", "/api/v2/facility/sites?limit=5000",
		"/api/v2/account/whoami", "/api/v2/account/capabilities", "/api/v2/account/projects",
		"/api/v2/compute/resources", "/api/v2/compute/status/" + computeID + "/7.0",
		"/api/v2/task/x",
	}
	for _, path := range paths {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer "+goodToken)
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, req)
		header := rec.Header().Clone()
		if header.Get("Content-Type") == "application/problem+json" {
			// Problems are sent as RFC 9457 application/problem+json, as the
			// reference implementation does; the spec declares
			// application/json. Validate the body against Problem.
			header.Set("Content-Type", "application/json")
		}
		route, params, err := router.FindRoute(req)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		err = openapi3filter.ValidateResponse(context.Background(), &openapi3filter.ResponseValidationInput{
			RequestValidationInput: &openapi3filter.RequestValidationInput{Request: req, PathParams: params, Route: route,
				Options: &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc}},
			Status:  rec.Code,
			Header:  header,
			Body:    io.NopCloser(bytes.NewReader(rec.Body.Bytes())),
			Options: &openapi3filter.Options{IncludeResponseStatus: true},
		})
		if err != nil {
			t.Errorf("%s (%d): %v", path, rec.Code, firstLine(err.Error()))
		}
	}
}

func TestProblemInstanceIsAURI(t *testing.T) {
	e := newEnv(t, nil)
	p := checkProblem(t, e.get("/api/v2/status/resources/a%20b?x=1%202", ""), http.StatusNotFound)
	inst := p["instance"].(string)
	if !regexp.MustCompile(`^http://example\.com/api/v2/status/resources/a%20b\?x=1\+2$`).MatchString(inst) {
		t.Errorf("instance %q", inst)
	}
	if p["type"] != "http://example.com/problems/not-found" {
		t.Errorf("type %v", p["type"])
	}
}

var _ = api.Up
