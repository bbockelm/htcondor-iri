package contract

import (
	"bufio"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/bbockelm/htcondor-iri/backend/tasks"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/spec"
)

// Backends that are configured but never called: every request the test
// sends stops at the 501 gate or at authentication.
type (
	compute struct{ iri.Compute }
	account struct{ iri.Account }
	status  struct{ iri.Status }
	storage struct{ iri.Storage }
)

// declared reads unimplemented.txt: one operationId per line, # comments.
func declared(t *testing.T) []string {
	t.Helper()
	f, err := os.Open("unimplemented.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var ids []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line, _, _ := strings.Cut(sc.Text(), "#")
		if id := strings.TrimSpace(line); id != "" {
			ids = append(ids, id)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	sort.Strings(ids)
	return ids
}

type specOp struct {
	id, method, path string
	secured          bool
}

func specOps(t *testing.T, doc map[string]any) []specOp {
	t.Helper()
	paths, _ := doc["paths"].(map[string]any)
	var ops []specOp
	for path, item := range paths {
		methods, _ := item.(map[string]any)
		for method, raw := range methods {
			op, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			id, _ := op["operationId"].(string)
			if id == "" {
				continue
			}
			sec, _ := op["security"].([]any)
			ops = append(ops, specOp{id: id, method: strings.ToUpper(method), path: path, secured: len(sec) > 0})
		}
	}
	return ops
}

// TestUnimplementedList checks unimplemented.txt against a server with every
// backend configured and the real task backend: the listed operations, and
// only those, are left out of the served OpenAPI document; each answers 501;
// every other secured operation gets past the 501 gate (401 without a token).
func TestUnimplementedList(t *testing.T) {
	want := declared(t)
	if len(want) == 0 {
		t.Fatal("unimplemented.txt lists no operations")
	}
	h := iri.New(iri.Deps{
		Compute: compute{},
		Tasks:   &tasks.Tasks{},
		Account: account{},
		Status:  status{},
		Storage: storage{},
		Logger:  slog.New(slog.DiscardHandler),
	})
	official, err := spec.Document()
	if err != nil {
		t.Fatal(err)
	}
	ops := specOps(t, official)
	known := map[string]bool{}
	for _, o := range ops {
		known[o.id] = true
	}
	for _, id := range want {
		if !known[id] {
			t.Errorf("unimplemented.txt: %s is not an operation of the pinned specification", id)
		}
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/openapi.json", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("openapi.json: %d", rec.Code)
	}
	var served map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &served); err != nil {
		t.Fatal(err)
	}
	inServed := map[string]bool{}
	for _, o := range specOps(t, served) {
		inServed[o.id] = true
	}
	var missing []string
	for id := range known {
		if !inServed[id] {
			missing = append(missing, id)
		}
	}
	sort.Strings(missing)
	if !slices.Equal(missing, want) {
		t.Errorf("operations left out of the served document: %v; unimplemented.txt lists %v", missing, want)
	}

	param := regexp.MustCompile(`\{[^}]+\}`)
	probed := 0
	for _, o := range ops {
		listed := slices.Contains(want, o.id)
		if !listed && !o.secured {
			continue // would reach the backend
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(o.method, param.ReplaceAllString(o.path, "x"), nil))
		probed++
		switch {
		case listed && rec.Code != http.StatusNotImplemented:
			t.Errorf("%s (%s %s): %d, want 501", o.id, o.method, o.path, rec.Code)
		case !listed && rec.Code != http.StatusUnauthorized:
			t.Errorf("%s (%s %s): %d, want 401", o.id, o.method, o.path, rec.Code)
		}
	}
	if probed < len(want)+1 {
		t.Fatalf("probed %d operations", probed)
	}
	t.Logf("%d operations in the specification, %d probed, unimplemented: %v", len(ops), probed, want)
}
