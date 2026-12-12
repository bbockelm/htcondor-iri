package webui

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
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
	if code := alice.getJSON("/web/api/openapi.json", nil); code != http.StatusForbidden {
		t.Errorf("without the CSRF token: %d", code)
	}
	var doc map[string]any
	resp := alice.do("GET", "/web/api/openapi.json", alice.csrf())
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("document: %s", resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		t.Fatal(err)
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
	resp = alice.do("GET", "/api/v2/openapi.json", nil)
	api, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(api), "/home/alice") || strings.Contains(string(api), "Examples are filled in") {
		t.Error("the API's document carries the web interface's examples")
	}
}

// TestTryDocumentCached: one document per session a minute; the reads
// that fill it are not repeated.
func TestTryDocumentCached(t *testing.T) {
	now := time.Unix(1700001000, 0)
	e := newAPIEnv(t, func(o *Options) { o.Now = func() time.Time { return now } })
	alice := e.browser()
	alice.login("alice-sub", "")
	get := func() string {
		t.Helper()
		resp := alice.do("GET", "/web/api/openapi.json", alice.csrf())
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("document: %s", resp.Status)
		}
		return string(raw)
	}
	first := get()
	sleep := map[string]any{"name": "s", "executable": "/bin/sleep", "arguments": []string{"300"}}
	if code, _ := e.api("POST", "/api/v2/compute/job/"+e.res, alice.token(), sleep, nil); code != http.StatusOK {
		t.Fatal("submit")
	}
	if get() != first {
		t.Error("the document was filled again within the minute")
	}
	now = now.Add(tryCacheLife)
	if !strings.Contains(get(), `"500.0"`) {
		t.Error("the document was not filled again after a minute")
	}
}

// TestAsMeGone: no route forwards a path to the API any more, however
// the path is encoded.
func TestAsMeGone(t *testing.T) {
	e := newAPIEnv(t)
	alice := e.browser()
	alice.login("alice-sub", "")
	for _, p := range []string{
		"/web/api/as-me/api/v2/account/whoami",
		"/web/api/as-me/api/v2/%252e%252e/%252e%252e/web/api/session",
		"/web/api/as-me/api/v2/compute/status/x%3Fy",
		"/web/api/as-me/api/v2/compute/status/x%23y",
		"/web/api/as-me/api/v2/%2e%2e/%2e%2e/web/api/session",
	} {
		resp := alice.do("GET", p, alice.csrf())
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode == http.StatusOK || strings.Contains(string(body), "csrf_token") || strings.Contains(string(body), `"alice"`) {
			t.Errorf("%s: %s %s", p, resp.Status, body)
		}
	}
}

// TestMountWhileServing: a reconfig mounts a kept web interface on a new
// API handler while requests use the old one (run with -race).
func TestMountWhileServing(t *testing.T) {
	e := newAPIEnv(t)
	alice := e.browser()
	alice.login("alice-sub", "")
	h := alice.csrf()
	api := *e.srv.api.Load()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 50 {
			e.srv.Mount(api)
		}
	}()
	for range 20 {
		if resp := alice.do("GET", "/web/api/openapi.json", h); resp.StatusCode != http.StatusOK {
			t.Fatalf("document: %s", resp.Status)
		}
		e.srv.tryCache.mu.Lock()
		clear(e.srv.tryCache.m)
		e.srv.tryCache.mu.Unlock()
	}
	<-done
}
