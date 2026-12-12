package webui

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestTryDocument(t *testing.T) {
	e := newAPIEnv(t)
	alice, bob := e.browser(), e.browser()
	alice.login("alice-sub", "")
	bob.login("bob-sub", "")
	for _, b := range []*browser{alice, alice, bob} { // alice 500.0, 501.0; bob 502.0
		if code, out := b.post("/web/api/test-jobs", map[string]any{"resource": e.res, "preset": "sleep", "param": 300}, b.csrf()); code != http.StatusOK {
			t.Fatalf("submit: %d %v", code, out)
		}
	}
	if code := e.browser().getJSON("/web/api/openapi.json", nil); code != http.StatusUnauthorized {
		t.Errorf("logged out: %d", code)
	}
	var doc map[string]any
	if code := alice.getJSON("/web/api/openapi.json", &doc); code != http.StatusOK {
		t.Fatalf("document: %d", code)
	}
	paths := doc["paths"].(map[string]any)
	param := func(path, method, name string) map[string]any {
		t.Helper()
		op := paths[path].(map[string]any)[method].(map[string]any)
		for _, p := range op["parameters"].([]any) {
			if pm := p.(map[string]any); pm["name"] == name {
				return pm
			}
		}
		t.Fatalf("%s %s has no parameter %s", method, path, name)
		return nil
	}
	if p := param("/api/v2/compute/job/{resource_id}", "post", "resource_id"); p["example"] != e.res {
		t.Errorf("launchJob resource_id: %v", p)
	}
	if p := param("/api/v2/compute/status/{resource_id}/{job_id}", "get", "job_id"); p["example"] != "501.0" {
		t.Errorf("getJob job_id: %v, want alice's newest job, not bob's", p["example"])
	}
	if p := param("/api/v2/compute/cancel/{resource_id}/{job_id}", "delete", "job_id"); p["example"] != "501.0" {
		t.Errorf("cancelJob job_id: %v", p["example"])
	}
	if p := param("/api/v2/account/projects/{project_id}", "get", "project_id"); p["example"] != "alice-project" {
		t.Errorf("project_id: %v", p["example"])
	}
	body := paths["/api/v2/compute/job/{resource_id}"].(map[string]any)["post"].(map[string]any)["requestBody"].(map[string]any)
	media := body["content"].(map[string]any)["application/json"].(map[string]any)
	ex := media["examples"].(map[string]any)
	hello := ex["hello"].(map[string]any)["value"].(map[string]any)
	if hello["executable"] != "/bin/echo" || hello["directory"] != "/home/alice" {
		t.Errorf("hello example %v", hello)
	}
	raw, _ := json.Marshal(media)
	for _, bad := range []string{"reservation_id", "custom_attributes", "proj123", "additionalProp", "launcher", "container"} {
		if strings.Contains(string(raw), bad) {
			t.Errorf("launchJob examples mention %s", bad)
		}
	}
	// The API's own document is unchanged.
	resp := alice.do("GET", "/api/v2/openapi.json", nil)
	api, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(api), "/home/alice") || strings.Contains(string(api), "Examples are filled in") {
		t.Error("the API's document carries the web interface's examples")
	}
}

func TestAsMe(t *testing.T) {
	e := newAPIEnv(t)
	alice, bob := e.browser(), e.browser()
	alice.login("alice-sub", "")
	bob.login("bob-sub", "")
	job := `{"name":"try","executable":"/bin/echo","arguments":["hi"]}`
	call := func(b *browser, method, path, body string, h http.Header) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, e.http.URL+path, strings.NewReader(body))
		for k, v := range h {
			req.Header[k] = v
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for _, c := range b.cookies {
			req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
		}
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(out)
	}
	launch := "/web/api/as-me/api/v2/compute/job/" + e.res
	if code, _ := call(alice, "POST", launch, job, nil); code != http.StatusForbidden {
		t.Errorf("without the CSRF token: %d", code)
	}
	if code, _ := call(alice, "GET", "/web/api/as-me/api/v2/account/whoami", "", nil); code != http.StatusForbidden {
		t.Errorf("a GET without the CSRF token: %d", code)
	}
	if code, _ := call(e.browser(), "POST", launch, job, nil); code != http.StatusUnauthorized {
		t.Errorf("logged out: %d", code)
	}
	if n := len(e.compute.Jobs()); n != 0 {
		t.Fatalf("%d jobs from refused calls", n)
	}
	code, out := call(alice, "POST", launch, job, alice.csrf())
	if code != http.StatusOK || !strings.Contains(out, `"id":"500.0"`) {
		t.Fatalf("launch as alice: %d %s", code, out)
	}
	if j := e.compute.Jobs()[0]; j.Owner != "alice" || j.Test {
		t.Errorf("job %+v: want alice's, not a test job", j)
	}
	if code, _ := call(bob, "GET", "/web/api/as-me/api/v2/compute/status/"+e.res+"/500.0", "", bob.csrf()); code != http.StatusNotFound {
		t.Errorf("bob reads alice's job: %d", code)
	}
	if code, _ := call(bob, "DELETE", "/web/api/as-me/api/v2/compute/cancel/"+e.res+"/500.0", "", bob.csrf()); code != http.StatusNotFound {
		t.Errorf("bob cancels alice's job: %d", code)
	}
	if code, _ := call(alice, "GET", "/web/api/as-me/api/v2/compute/status/"+e.res+"/500.0", "", alice.csrf()); code != http.StatusOK {
		t.Errorf("alice reads her job: %d", code)
	}
	for _, p := range []string{"/web/api/as-me/web/api/session", "/web/api/as-me/api/v2/../../web/api/session", "/web/api/as-me/openapi.json", "/web/api/as-me/login"} {
		// 404, or the mux's redirect to the cleaned path: never an answer.
		if code, _ := call(alice, "GET", p, "", alice.csrf()); code != http.StatusNotFound && code != http.StatusTemporaryRedirect {
			t.Errorf("%s: %d", p, code)
		}
	}
	// A bad body gets the API's own problem.
	if code, out := call(alice, "POST", launch, `{"executable": 3}`, alice.csrf()); code != http.StatusBadRequest || !strings.Contains(out, `"status":400`) {
		t.Errorf("bad body: %d %s", code, out)
	}
}
