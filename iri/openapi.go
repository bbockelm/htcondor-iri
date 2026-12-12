package iri

import (
	"encoding/json"
	"maps"
	"net/http"
	"sync"

	"github.com/bbockelm/htcondor-iri/spec"
)

// openAPIDoc holds the deployment's OpenAPI document minus its servers,
// which depend on the URL each client used.
type openAPIDoc struct {
	once sync.Once
	doc  map[string]any
	err  error
}

// document returns the pinned specification with the deployment overlay
// applied, for clients that reached the server at origin:
//
//   - servers: origin;
//   - info: names the facility instead of the reference implementation;
//   - securitySchemes: the bearer scheme, described;
//   - every operation this deployment does not implement is removed;
//   - every remaining operation with a registered operation relation
//     carries exactly that relation in x-iri-relation;
//   - the extensions are added under ExtensionTag.
func (h *handler) document(origin string) (map[string]any, error) {
	h.openapi.once.Do(func() {
		h.openapi.doc, h.openapi.err = h.overlay()
	})
	if h.openapi.err != nil {
		return nil, h.openapi.err
	}
	doc := maps.Clone(h.openapi.doc)
	doc["servers"] = []any{map[string]any{
		"url":         origin,
		"description": "This deployment",
	}}
	return doc, nil
}

func (h *handler) overlay() (map[string]any, error) {
	doc, err := spec.Document()
	if err != nil {
		return nil, err
	}
	f := h.deps.Catalog.Facility

	info, _ := doc["info"].(map[string]any)
	if info == nil {
		info = map[string]any{}
		doc["info"] = info
	}
	name := f.Name
	if name == "" {
		name = "HTCondor"
	}
	info["title"] = name + " IRI Facility API"
	info["description"] = "The IRI Facility API v2 for " + name + ", served by htcondor-iri in front of one HTCondor schedd. " +
		"Operations this deployment does not implement are left out of this document and answer 501."
	delete(info, "termsOfService")
	if f.SupportURI != "" {
		info["contact"] = map[string]any{"name": name, "url": f.SupportURI}
	} else {
		delete(info, "contact")
	}
	info["x-iri-specification"] = map[string]any{
		"repository": spec.SourceRepository,
		"commit":     spec.SourceCommit,
		"path":       spec.SourcePath,
	}

	components, _ := doc["components"].(map[string]any)
	if components == nil {
		components = map[string]any{}
		doc["components"] = components
	}
	components["securitySchemes"] = map[string]any{
		"HTTPBearer": map[string]any{
			"type":         "http",
			"scheme":       "bearer",
			"bearerFormat": "JWT",
			"description":  "A JWT from an issuer this deployment accepts (an AmSC Keycard or a configured OIDC provider), mapped to a local account.",
		},
	}

	paths, _ := doc["paths"].(map[string]any)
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
			if !h.enabled[id] {
				delete(methods, method)
				continue
			}
			if rel, ok := operationRelations[id]; ok {
				op["x-iri-relation"] = []any{relBase + rel}
			} else {
				delete(op, "x-iri-relation")
			}
		}
		if !hasOperation(methods) {
			delete(paths, path)
		}
	}
	extensionDocument(doc, h.deps.Extensions)
	return doc, nil
}

func hasOperation(methods map[string]any) bool {
	for _, m := range []string{"get", "put", "post", "delete", "patch", "head", "options", "trace"} {
		if _, ok := methods[m]; ok {
			return true
		}
	}
	return false
}

func (h *handler) serveOpenAPI(w http.ResponseWriter, r *http.Request) {
	doc, err := h.document(h.origin(r))
	if err != nil {
		h.writeProblem(w, r, asError(err))
		return
	}
	b, err := json.Marshal(doc)
	if err != nil {
		h.writeProblem(w, r, asError(err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_, _ = w.Write(b)
}
