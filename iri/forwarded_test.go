package iri

import (
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

// spoofed are forwarding headers, sent by a client, that name another
// host, scheme and path.
var spoofed = []string{
	"X-Forwarded-Host", "elsewhere.example.net",
	"X-Forwarded-Proto", "https",
	"X-Forwarded-Prefix", "/elsewhere",
}

// forwardedCases are requests whose answers carry URLs: catalog links, a
// job and a task, the OpenAPI document's server, and problem bodies (404
// and 401).
var forwardedCases = []struct{ method, path, token, body string }{
	{"GET", "/api/v2/facility", "", ""},
	{"GET", "/api/v2/facility/sites/" + siteID, "", ""},
	{"GET", "/api/v2/status/resources", "", ""},
	{"POST", "/api/v2/compute/job/" + computeID, goodToken, `{"executable":"/bin/true"}`},
	{"POST", "/api/v2/filesystem/ls/" + fsID, goodToken, `{"path":"/home/alice"}`},
	{"GET", "/api/v2/task/task-ls", goodToken, ""},
	{"GET", "/openapi.json", "", ""},
	{"GET", "/api/v2/nowhere", "", ""},
	{"GET", "/api/v2/account/whoami", "", ""},
}

// forwardedDo sends one request from the TCP peer remote, over TLS when
// tlsConn, with the Host and extra headers given.
func forwardedDo(t *testing.T, h http.Handler, method, path, token, body, remote, host string, tlsConn bool, hdr ...string) *httptest.ResponseRecorder {
	t.Helper()
	var rb io.Reader
	if body != "" {
		rb = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rb)
	req.RemoteAddr = remote
	req.Host = host
	if tlsConn {
		req.TLS = &tls.ConnectionState{}
	} else {
		req.TLS = nil
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Add(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// urlsIn returns every string in a JSON body that names this server: those
// with "://", less the specification's profiles and the support URI.
func urlsIn(t *testing.T, body []byte) []string {
	t.Helper()
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	var out []string
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			for _, c := range v {
				walk(c)
			}
		case []any:
			for _, c := range v {
				walk(c)
			}
		case string:
			if strings.Contains(v, "://") && !strings.HasPrefix(v, "https://support.example.org") &&
				!strings.HasPrefix(v, "https://iri.science/") && !strings.HasPrefix(v, "https://github.com/") {
				out = append(out, v)
			}
		}
	}
	walk(v)
	return out
}

// checkOrigin sends every forwardedCases request and checks that every URL
// in every answer starts with want+"/", that none mentions "elsewhere", and
// whether the answer says it varies on the forwarding headers.
func checkOrigin(t *testing.T, h http.Handler, remote, host string, tlsConn bool, want string, vary bool, hdr ...string) {
	t.Helper()
	urls := 0
	for _, c := range forwardedCases {
		rec := forwardedDo(t, h, c.method, c.path, c.token, c.body, remote, host, tlsConn, hdr...)
		if strings.Contains(rec.Body.String(), "elsewhere") {
			t.Errorf("%s %s from %s: the answer names the spoofed origin: %s", c.method, c.path, remote, rec.Body)
		}
		for k, vs := range rec.Header() {
			if slices.ContainsFunc(vs, func(v string) bool { return strings.Contains(v, "elsewhere") }) {
				t.Errorf("%s %s from %s: header %s names the spoofed origin: %v", c.method, c.path, remote, k, vs)
			}
		}
		found := urlsIn(t, rec.Body.Bytes())
		if c.path == "/openapi.json" {
			// The specification's own examples are not this server's
			// URLs; its servers entry is.
			var doc struct{ Servers []struct{ URL string } }
			if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil || len(doc.Servers) != 1 {
				t.Fatalf("openapi servers: %v %s", err, rec.Body.String()[:200])
			}
			found = []string{doc.Servers[0].URL}
		}
		for _, u := range found {
			urls++
			if !strings.HasPrefix(u, want+"/") && u != want {
				t.Errorf("%s %s from %s: URL %q is not under %s", c.method, c.path, remote, u, want)
			}
		}
		got := rec.Header().Values("Vary")
		if has := slices.Contains(got, "X-Forwarded-Host"); has != vary {
			t.Errorf("%s %s from %s: Vary %v, want the forwarding headers: %v", c.method, c.path, remote, got, vary)
		}
	}
	if urls < 20 {
		t.Errorf("from %s: only %d URLs checked", remote, urls)
	}
}

// TestForwardedHeadersFromUntrustedPeer: with no trusted proxy, or from a
// peer outside the list, X-Forwarded-* change nothing; the URLs come from
// the request's Host and whether the connection is TLS.
func TestForwardedHeadersFromUntrustedPeer(t *testing.T) {
	none := newEnv(t, allDeps).h
	checkOrigin(t, none, "192.0.2.1:1234", "iri.example.org", true, "https://iri.example.org", false, spoofed...)
	checkOrigin(t, none, "127.0.0.1:1234", "iri.example.org:8443", false, "http://iri.example.org:8443", false, spoofed...)

	listed := newEnv(t, func(d *Deps) {
		allDeps(d)
		d.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("fd00::/8")}
	}).h
	checkOrigin(t, listed, "192.0.2.1:1234", "iri.example.org", true, "https://iri.example.org", false, spoofed...)
	checkOrigin(t, listed, "[2001:db8::1]:1234", "iri.example.org", true, "https://iri.example.org", false, spoofed...)
}

// TestForwardedHeadersFromTrustedProxy: from a listed peer the forwarding
// headers name the origin, and the answer varies on them.
func TestForwardedHeadersFromTrustedProxy(t *testing.T) {
	h := newEnv(t, func(d *Deps) {
		allDeps(d)
		d.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("fd00::1/128")}
	}).h
	proxy := []string{"X-Forwarded-Host", "gw.example.org", "X-Forwarded-Proto", "https", "X-Forwarded-Prefix", "/rig/external/site/"}
	const want = "https://gw.example.org/rig/external/site"
	checkOrigin(t, h, "10.1.2.3:5555", "backend.internal:8443", false, want, true, proxy...)
	checkOrigin(t, h, "[fd00::1]:5555", "backend.internal:8443", false, want, true, proxy...)
	checkOrigin(t, h, "[::ffff:10.1.2.3]:5555", "backend.internal:8443", false, want, true, proxy...)

	// A proxy that appends to what the client sent: its own value, the
	// last, wins.
	appended := []string{
		"X-Forwarded-Host", "elsewhere.example.net, gw.example.org",
		"X-Forwarded-Proto", "http",
		"X-Forwarded-Proto", "https",
		"X-Forwarded-Prefix", "/elsewhere,/rig/external/site",
	}
	checkOrigin(t, h, "10.1.2.3:5555", "backend.internal:8443", false, want, true, appended...)

	// Values that are not a host, a scheme or a path are ignored.
	for _, bad := range [][]string{
		{"X-Forwarded-Host", "gw.example.org/x"},
		{"X-Forwarded-Host", "user@gw.example.org"},
		{"X-Forwarded-Host", "gw example"},
		{"X-Forwarded-Proto", "javascript"},
		{"X-Forwarded-Prefix", "relative"},
		{"X-Forwarded-Prefix", "/a/../b"},
		{"X-Forwarded-Prefix", "/a?b"},
		{"X-Forwarded-Prefix", "//gw.example.net"},
	} {
		rec := forwardedDo(t, h, "GET", "/api/v2/facility", "", "", "10.1.2.3:5555", "backend.internal:8443", false, bad...)
		for _, u := range urlsIn(t, rec.Body.Bytes()) {
			if !strings.HasPrefix(u, "http://backend.internal:8443/api/v2/") {
				t.Errorf("%v: URL %q", bad, u)
			}
		}
	}

	// A configured public URL wins over a trusted proxy's headers, and the
	// answer does not vary on them.
	pub := newEnv(t, func(d *Deps) {
		allDeps(d)
		d.PublicURL = "https://iri.example.org"
		d.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	}).h
	checkOrigin(t, pub, "10.1.2.3:5555", "backend.internal:8443", false, "https://iri.example.org", false, spoofed...)
}
