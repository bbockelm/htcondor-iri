package iri

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/bbockelm/htcondor-iri/principal"
)

// ExtensionPrefix is the path prefix of the operations htcondor-iri
// serves beside the IRI Facility API.
const ExtensionPrefix = APIPrefix + "/x-htcondor"

// ExtensionTag is the OpenAPI tag the served document files extensions
// under.
const ExtensionTag = "x-htcondor"

// groupExtension is an extension's operation group.
const groupExtension = "x-htcondor"

// Extension is an operation outside the IRI specification. The handler
// routes it, authenticates it like a secured operation (401), refuses a
// caller Deps.Admins does not accept when Admin is set (403), applies
// the per-account limits and, with Write, the write limit (429), and
// bounds its body; Serve does the rest.
type Extension struct {
	// ID is the operationId; it starts "x-htcondor-".
	ID string
	// Method and Path are the HTTP method and the path template, under
	// ExtensionPrefix, with {name} path parameters.
	Method, Path string
	// Summary and Description are for the OpenAPI document.
	Summary, Description string
	// Secured operations need a bearer token.
	Secured bool
	// Admin operations need a caller Deps.Admins accepts. Implies
	// Secured.
	Admin bool
	// Write operations take the per-account write limit.
	Write bool
	// RequestBody and Response are JSON schemas for the document; nil
	// for none.
	RequestBody, Response map[string]any
	// Status is the status of a successful answer; 0 means 200.
	Status int
	// Serve answers the request: the value to send as JSON, or an error
	// (an *Error reaches the client as its status and detail). The
	// request's context carries the principal of a secured operation.
	Serve func(r *http.Request) (any, error)
	// Refused, when set, is called for an Admin operation refused with
	// 403.
	Refused func(ctx context.Context, p principal.Principal)
}

// secured reports whether e needs a token.
func (e *Extension) secured() bool { return e.Secured || e.Admin }

// validateExtensions checks the extensions' ids and paths.
func validateExtensions(exts []Extension) error {
	seen := map[string]bool{}
	for _, e := range exts {
		switch {
		case !strings.HasPrefix(e.ID, "x-htcondor-"):
			return fmt.Errorf("extension %q: the id must start x-htcondor-", e.ID)
		case seen[e.ID]:
			return fmt.Errorf("extension %q is defined twice", e.ID)
		case !strings.HasPrefix(e.Path, ExtensionPrefix+"/"):
			return fmt.Errorf("extension %q: path %q is not under %s", e.ID, e.Path, ExtensionPrefix)
		case e.Serve == nil:
			return fmt.Errorf("extension %q has no Serve", e.ID)
		}
		seen[e.ID] = true
	}
	return nil
}

// extensionOperations are the extensions as operations, for the
// classifier.
func extensionOperations(exts []Extension) []operation {
	ops := make([]operation, 0, len(exts))
	for i := range exts {
		e := &exts[i]
		ops = append(ops, operation{ID: e.ID, Method: strings.ToUpper(e.Method), Path: e.Path, Group: groupExtension, Secured: e.secured(), ext: e})
	}
	return ops
}

// extensionHandler answers one extension's requests.
func (h *handler) extensionHandler(e *Extension) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v, err := e.Serve(r)
		if err != nil {
			h.writeProblem(w, r, asError(err))
			return
		}
		status := e.Status
		if status == 0 {
			status = http.StatusOK
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
}

// isAdmin reports whether Deps.Admins accepts p.
func (h *handler) isAdmin(p *principal.Principal) bool {
	return p != nil && h.deps.Admins != nil && h.deps.Admins(*p)
}

// extensionDocument adds the extensions to the served document's paths,
// under ExtensionTag.
func extensionDocument(doc map[string]any, exts []Extension) {
	if len(exts) == 0 {
		return
	}
	paths, _ := doc["paths"].(map[string]any)
	if paths == nil {
		paths = map[string]any{}
		doc["paths"] = paths
	}
	problem := map[string]any{"application/problem+json": map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/Problem"}}}
	for _, e := range exts {
		item, _ := paths[e.Path].(map[string]any)
		if item == nil {
			item = map[string]any{}
			paths[e.Path] = item
		}
		status := e.Status
		if status == 0 {
			status = http.StatusOK
		}
		ok := map[string]any{"description": http.StatusText(status)}
		if e.Response != nil {
			ok["content"] = map[string]any{"application/json": map[string]any{"schema": e.Response}}
		}
		responses := map[string]any{fmt.Sprint(status): ok}
		add := func(code int, desc string) {
			responses[fmt.Sprint(code)] = map[string]any{"description": desc, "content": problem}
		}
		if e.secured() {
			add(http.StatusUnauthorized, "The bearer token is missing or invalid.")
		}
		if e.Admin {
			add(http.StatusForbidden, "The caller is not an administrator (IRI_ADMINS).")
		}
		if e.RequestBody != nil {
			add(http.StatusBadRequest, "The body is not valid JSON.")
			add(http.StatusUnprocessableEntity, "A field's value is refused.")
		}
		if strings.Contains(e.Path, "{") {
			add(http.StatusNotFound, "No such resource or incident.")
		}
		add(http.StatusTooManyRequests, "Too many requests.")
		add(http.StatusServiceUnavailable, "htcondordb is unavailable.")
		op := map[string]any{
			"operationId": e.ID,
			"summary":     e.Summary,
			"description": e.Description,
			"tags":        []any{ExtensionTag},
			"responses":   responses,
		}
		if e.secured() {
			op["security"] = []any{map[string]any{"HTTPBearer": []any{}}}
		}
		var params []any
		for _, seg := range strings.Split(e.Path, "/") {
			if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
				params = append(params, map[string]any{
					"name": strings.Trim(seg, "{}"), "in": "path", "required": true, "schema": map[string]any{"type": "string"},
				})
			}
		}
		if len(params) > 0 {
			op["parameters"] = params
		}
		if e.RequestBody != nil {
			op["requestBody"] = map[string]any{
				"required": true,
				"content":  map[string]any{"application/json": map[string]any{"schema": e.RequestBody}},
			}
		}
		item[strings.ToLower(e.Method)] = op
	}
	tags, _ := doc["tags"].([]any)
	doc["tags"] = append(tags, map[string]any{
		"name":        ExtensionTag,
		"description": "htcondor-iri's own operations, outside the IRI Facility API: the service mode and administrator actions.",
	})
}
