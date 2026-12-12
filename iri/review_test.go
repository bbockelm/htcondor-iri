package iri

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// countingReader serves prefix, then n filler bytes, then suffix, and
// counts what was read.
type countingReader struct {
	r    io.Reader
	read int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += int64(n)
	return n, err
}

type fill byte

func (f fill) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(f)
	}
	return len(p), nil
}

// TestReview_JSONBodyIsBounded: an authenticated caller's JSON request
// body is read whole into memory, by the schema validator and again by the
// generated decoder, with no size limit. Expected: a body far larger than
// any IRI request is refused (413) after reading at most a bounded prefix.
func TestReview_JSONBodyIsBounded(t *testing.T) {
	e := newEnv(t, allDeps)
	const filler = 64 << 20
	body := &countingReader{r: io.MultiReader(
		strings.NewReader(`{"path":"/home/alice","x":"`),
		io.LimitReader(fill('a'), filler),
		strings.NewReader(`"}`),
	)}
	r := e.do("POST", "/api/v2/filesystem/ls/"+fsID, goodToken, body)
	if body.read > 16<<20 {
		t.Errorf("the handler read %d bytes of the body; want it to stop at a bounded size", body.read)
	}
	if r.code != http.StatusUnprocessableEntity || !strings.Contains(string(r.body), `"name":"body"`) {
		t.Errorf("status %d %s, want 422 naming body", r.code, r.body)
	}
}

// A declared Content-Length over the limit is refused without reading,
// but only once the caller is authenticated.
func TestBodyLimitDeclaredLength(t *testing.T) {
	e := newEnv(t, func(d *Deps) { allDeps(d); d.MaxRequestBytes = 100 })
	body := `{"path":"/home/alice","x":"` + strings.Repeat("a", 200) + `"}`
	if r := e.do("POST", "/api/v2/filesystem/ls/"+fsID, "", strings.NewReader(body)); r.code != http.StatusUnauthorized {
		t.Errorf("unauthenticated: status %d, want 401", r.code)
	}
	r := e.do("POST", "/api/v2/filesystem/ls/"+fsID, goodToken, strings.NewReader(body))
	if r.code != http.StatusUnprocessableEntity || !strings.Contains(string(r.body), "100-byte limit") {
		t.Errorf("status %d %s, want 422 naming the 100-byte limit", r.code, r.body)
	}
	if r := e.do("POST", "/api/v2/filesystem/ls/"+fsID, goodToken, strings.NewReader(`{"path":"/home/alice"}`)); r.code != http.StatusOK {
		t.Errorf("a body under the limit: status %d %s", r.code, r.body)
	}
}

// An upload's multipart body is bounded by the upload limit plus
// UploadOverhead before any of it is buffered.
func TestBodyLimitUpload(t *testing.T) {
	const limit = 1000
	for _, tc := range []struct {
		name      string
		fileBytes int64
		want      int
	}{
		{"within the overhead", limit + 10, http.StatusOK}, // the backend applies the file limit itself
		{"beyond the overhead", 64 << 20, http.StatusUnprocessableEntity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ft := &fakeTasks{}
			e := newEnv(t, func(d *Deps) { allDeps(d); d.Tasks = ft; d.MaxUploadBytes = limit })
			body := &countingReader{r: io.MultiReader(
				strings.NewReader("--b\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a\"\r\n\r\n"),
				io.LimitReader(fill('a'), tc.fileBytes),
				strings.NewReader("\r\n--b--\r\n"),
			)}
			r := e.do("POST", "/api/v2/filesystem/upload/"+fsID+"?path=/home/alice/a", goodToken, body, "Content-Type", "multipart/form-data; boundary=b")
			if r.code != tc.want {
				t.Fatalf("status %d %s, want %d", r.code, r.body, tc.want)
			}
			if body.read > limit+UploadOverhead+64<<10 {
				t.Errorf("read %d bytes of the body", body.read)
			}
			if tc.want != http.StatusOK && !strings.Contains(string(r.body), `"name":"file"`) {
				t.Errorf("problem %s does not name file", r.body)
			}
		})
	}
}
