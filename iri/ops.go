package iri

import (
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/bbockelm/htcondor-iri/spec"
)

// Operation groups: the tags of the pinned specification.
const (
	GroupFacility   = "facility"
	GroupStatus     = "status"
	GroupAccount    = "account"
	GroupCompute    = "compute"
	GroupFilesystem = "filesystem"
	GroupStorage    = "storage"
	GroupTask       = "task"
)

// relBase is the prefix of every registered IRI link relation.
const relBase = "https://iri.science/rels/"

// operationRelations binds operationIds to their registered operation
// relation (Resource Operation Affordances RFC, Phase 1). The served
// document carries these as x-iri-relation.
var operationRelations = map[string]string{
	"launchJob":                 "submit-job",
	"updateJob":                 "update-job",
	"getJob":                    "get-job",
	"getJobs":                   "query-jobs",
	"cancelJob":                 "cancel-job",
	"chmod":                     "change-file-mode",
	"chown":                     "change-file-owner",
	"file":                      "identify-file",
	"stat":                      "stat-file",
	"mkdir":                     "create-directory",
	"symlink":                   "create-symlink",
	"ls":                        "list-directory",
	"head":                      "read-file-head",
	"view":                      "view-file",
	"tail":                      "read-file-tail",
	"checksum":                  "checksum-file",
	"rm":                        "remove-path",
	"compress":                  "compress-paths",
	"extract":                   "extract-archive",
	"mv":                        "move-path",
	"cp":                        "copy-path",
	"download":                  "download-file",
	"upload":                    "upload-file",
	"getStorageLocations":       "resolve-storage-locations",
	"getStorageAccessEndpoints": "get-storage-access-endpoints",
}

// operation is one operation of the pinned specification.
type operation struct {
	ID      string // operationId
	Method  string // upper case
	Path    string // OpenAPI path template
	Group   string // first tag
	Secured bool   // declares a security requirement
	// ext is the extension, nil for an operation of the specification.
	ext *Extension
}

// pattern is the operation's net/http ServeMux pattern.
func (o operation) pattern() string { return o.Method + " " + o.Path }

// specOperations lists the operations of the pinned specification,
// sorted by path then method.
func specOperations() ([]operation, error) {
	doc, err := spec.Document()
	if err != nil {
		return nil, err
	}
	paths, _ := doc["paths"].(map[string]any)
	var ops []operation
	for path, item := range paths {
		methods, _ := item.(map[string]any)
		for method, raw := range methods {
			op, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			switch method {
			case "get", "put", "post", "delete", "patch", "head", "options", "trace":
			default:
				continue
			}
			id, _ := op["operationId"].(string)
			if id == "" {
				return nil, fmt.Errorf("%s %s has no operationId", strings.ToUpper(method), path)
			}
			o := operation{ID: id, Method: strings.ToUpper(method), Path: path}
			if tags, _ := op["tags"].([]any); len(tags) > 0 {
				o.Group, _ = tags[0].(string)
			}
			if sec, _ := op["security"].([]any); len(sec) > 0 {
				o.Secured = true
			}
			ops = append(ops, o)
		}
	}
	sort.Slice(ops, func(i, j int) bool {
		if ops[i].Path != ops[j].Path {
			return ops[i].Path < ops[j].Path
		}
		return ops[i].Method < ops[j].Method
	})
	return ops, nil
}

// classifier finds the operation a request addresses, before any of its
// parameters are parsed.
type classifier struct {
	mux *http.ServeMux
	ops map[string]operation // by pattern
}

func newClassifier(ops []operation) *classifier {
	c := &classifier{mux: http.NewServeMux(), ops: map[string]operation{}}
	nop := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	for _, o := range ops {
		c.mux.Handle(o.pattern(), nop)
		c.ops[o.pattern()] = o
	}
	return c
}

// classify returns the operation r addresses. When there is none, it
// returns the status the request deserves (404, or 405 with the Allow
// header to send).
func (c *classifier) classify(r *http.Request) (operation, int, string) {
	h, pattern := c.mux.Handler(r)
	if o, ok := c.ops[pattern]; ok {
		return o, 0, ""
	}
	rec := &headerRecorder{header: http.Header{}}
	h.ServeHTTP(rec, r)
	if rec.status == http.StatusMethodNotAllowed {
		return operation{}, http.StatusMethodNotAllowed, rec.header.Get("Allow")
	}
	return operation{}, http.StatusNotFound, ""
}

// headerRecorder captures the status and headers of ServeMux's own
// 404 and 405 answers.
type headerRecorder struct {
	header http.Header
	status int
}

func (h *headerRecorder) Header() http.Header         { return h.header }
func (h *headerRecorder) Write(b []byte) (int, error) { return len(b), nil }
func (h *headerRecorder) WriteHeader(status int)      { h.status = status }
