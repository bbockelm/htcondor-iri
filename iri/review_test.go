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
	if r.code != http.StatusRequestEntityTooLarge {
		t.Errorf("status %d, want 413", r.code)
	}
}
