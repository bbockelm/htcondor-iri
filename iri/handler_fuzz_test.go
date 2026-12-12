package iri

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bbockelm/htcondor-iri/principal"
)

// FuzzReview_Handler drives the whole handler with arbitrary methods,
// paths, content types and bodies as an authenticated caller. It must
// never panic or answer 5xx for a request the backends would accept.
func FuzzReview_Handler(f *testing.F) {
	for _, s := range [][4]string{
		{"POST", "/api/v2/filesystem/ls/" + fsID, "application/json", `{"path":"/home/alice"}`},
		{"POST", "/api/v2/compute/job/" + computeID, "application/json", `{"executable":"/bin/true"}`},
		{"POST", "/api/v2/filesystem/upload/" + fsID + "?path=/x", "multipart/form-data; boundary=b", "--b\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a\"\r\n\r\nx\r\n--b--\r\n"},
		{"GET", "/api/v2/status/resources?offset=1&limit=2", "", ""},
		{"GET", "/api/v2/compute/status/" + computeID + "?offset=99999999999999999999", "", ""},
		{"POST", "/api/v2/compute/status/" + computeID, "application/json", `{"a":1}`},
		{"PUT", "/api/v2/filesystem/chmod/" + fsID, "application/json", `{"path":"/x","mode":"755"}`},
		{"GET", "/api/v2/account/projects/x/project_allocations/y/user_allocations/z", "", ""},
	} {
		f.Add(s[0], s[1], s[2], s[3])
	}
	d := Deps{Catalog: testCatalog(), Authenticators: []principal.Authenticator{fakeAuth{}}, Status: sampleStatus(),
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	allDeps(&d)
	h := New(d)
	f.Fuzz(func(t *testing.T, method, target, ctype, body string) {
		if !strings.HasPrefix(target, "/") || strings.ContainsAny(target, " \r\n\t") || method == "" || strings.ContainsAny(method, " \r\n\t/") {
			return
		}
		req, err := http.NewRequest(method, "http://example.com"+target, strings.NewReader(body))
		if err != nil {
			return
		}
		req.RequestURI = target
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("%s %s (%s) %q panicked: %v", method, target, ctype, body, r)
			}
		}()
		req.Header.Set("Authorization", "Bearer "+goodToken)
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code >= 500 && rec.Code != 501 {
			t.Fatalf("%s %s (%s) %q: status %d %s", method, target, ctype, body, rec.Code, rec.Body.String())
		}
	})
}
