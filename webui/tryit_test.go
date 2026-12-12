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
	sleep := map[string]any{"name": "s", "executable": "/bin/sleep", "arguments": []string{"300"}}
	for _, b := range []*browser{alice, alice, bob} { // alice 500.0, 501.0; bob 502.0
		if code, out := e.api("POST", "/api/v2/compute/job/"+e.res, b.token(), sleep, nil); code != http.StatusOK {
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
