package webui

import (
	"cmp"
	"encoding/json"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/bbockelm/htcondor-iri/iri"
)

// The API reference's try-it-out, as the logged-in user.
//
// GET /web/api/openapi.json is the API's own document with this user's
// values filled in: each path parameter's default is a real resource,
// job, task, project or allocation of theirs, and each request body has
// named examples that work here (in the user's home directory, with no
// field this deployment refuses). The API's /api/v2/openapi.json is not
// changed.
//
// /web/api/as-me/<API path> runs one API request as the session's user,
// in-process (iri.NewInProcessRequest), so it takes the API's whole path
// like a client's. The page's Swagger UI sends try-it-out there unless
// the user authorized with a bearer token of their own. Every method
// needs the CSRF token, as the other state-changing routes do.

// asMePrefix is the route of in-process API calls.
const asMePrefix = "/web/api/as-me"

// tryDir is the directory, under the user's home, the filesystem examples
// work in.
const tryDir = "iri-try"

// handleAsMe runs the request as the session's user through the API.
func (s *Server) handleAsMe(w http.ResponseWriter, r *http.Request, sess *session) {
	if !s.csrfOK(r, sess) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "csrf"})
		return
	}
	if s.apiUnavailable(w) {
		return
	}
	target := strings.TrimPrefix(r.URL.Path, asMePrefix)
	if !strings.HasPrefix(target, iri.APIPrefix+"/") || path.Clean(target) != target {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Only API operations can be called here."})
		return
	}
	u := s.origin + target
	if r.URL.RawQuery != "" {
		u += "?" + r.URL.RawQuery
	}
	req, err := iri.NewInProcessRequest(r.Context(), r.Method, u, r.Body, sess.p)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	req.ContentLength = r.ContentLength
	for _, k := range []string{"Content-Type", "Accept", "Idempotency-Key", "If-None-Match", "If-Modified-Since"} {
		if v := r.Header.Get(k); v != "" {
			req.Header.Set(k, v)
		} else {
			req.Header.Del(k)
		}
	}
	req.RemoteAddr = r.RemoteAddr
	w.Header().Set("Cache-Control", "no-store")
	s.api.ServeHTTP(w, req)
}

// handleTryDocument answers the API document with the session's user's
// values filled in.
func (s *Server) handleTryDocument(w http.ResponseWriter, r *http.Request, sess *session) {
	if s.apiUnavailable(w) {
		return
	}
	a, err := s.callAPI(r, sess, http.MethodGet, iri.APIPrefix+"/openapi.json", nil)
	if err != nil || a.status != http.StatusOK {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "The API's OpenAPI document cannot be read."})
		return
	}
	var doc map[string]any
	if err := json.Unmarshal(a.body, &doc); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "The API's OpenAPI document cannot be read."})
		return
	}
	v := s.tryValues(r, sess)
	fillDocument(doc, v)
	writeJSON(w, http.StatusOK, doc)
}

// tryValues are the user's own values the examples use.
type tryValues struct {
	User       string
	Compute    []string // compute resource ids
	Filesystem []string // filesystem resource ids
	All        []string // every resource id
	Home       string   // the user's directory on the first filesystem
	Job        string   // the user's newest job
	QueuedJob  string   // the user's newest job still in the queue
	Task       string
	Project    string
	ProjectAlloc,
	UserAlloc,
	Capability,
	Site,
	Incident,
	Event string
}

// tryValues reads the user's values from the API, as the user.
func (s *Server) tryValues(r *http.Request, sess *session) tryValues {
	v := tryValues{User: sess.p.LocalUser}
	for _, res := range s.o.Resources {
		v.All = append(v.All, res.ID)
		switch res.Kind {
		case "compute":
			v.Compute = append(v.Compute, res.ID)
		case "filesystem":
			v.Filesystem = append(v.Filesystem, res.ID)
		}
	}
	list := func(method, p string, body any) []map[string]any {
		a, err := s.callAPI(r, sess, method, p, body)
		if err != nil || a.status != http.StatusOK {
			return nil
		}
		var out []map[string]any
		_ = json.Unmarshal(a.body, &out)
		return out
	}
	first := func(items []map[string]any, key string) string {
		for _, it := range items {
			if s, ok := it[key].(string); ok && s != "" {
				return s
			}
		}
		return ""
	}
	if len(v.Filesystem) > 0 {
		v.Home = first(list(http.MethodGet, iri.APIPrefix+"/storage/locations/"+url.PathEscape(v.Filesystem[0]), nil), "path")
	}
	if len(v.Compute) > 0 {
		base := iri.APIPrefix + "/compute/status/" + url.PathEscape(v.Compute[0])
		v.Job = newestID(list(http.MethodPost, base+"?historical=true&limit=500", map[string]any{}))
		v.QueuedJob = newestID(list(http.MethodPost, base+"?historical=false&limit=500", map[string]any{}))
	}
	v.Task = newestID(list(http.MethodGet, iri.APIPrefix+"/task", nil))
	v.Project = first(list(http.MethodGet, iri.APIPrefix+"/account/projects", nil), "id")
	if v.Project != "" {
		pa := iri.APIPrefix + "/account/projects/" + url.PathEscape(v.Project) + "/project_allocations"
		v.ProjectAlloc = first(list(http.MethodGet, pa, nil), "id")
		if v.ProjectAlloc != "" {
			v.UserAlloc = first(list(http.MethodGet, pa+"/"+url.PathEscape(v.ProjectAlloc)+"/user_allocations", nil), "id")
		}
	}
	v.Capability = first(list(http.MethodGet, iri.APIPrefix+"/account/capabilities", nil), "id")
	v.Site = first(list(http.MethodGet, iri.APIPrefix+"/facility/sites", nil), "id")
	v.Incident = first(list(http.MethodGet, iri.APIPrefix+"/status/incidents", nil), "id")
	v.Event = first(list(http.MethodGet, iri.APIPrefix+"/status/events", nil), "id")
	return v
}

// newestID is the id with the largest cluster number ("c.p" or
// "c.p-nonce").
func newestID(items []map[string]any) string {
	best, bestN := "", -1
	for _, it := range items {
		id, _ := it["id"].(string)
		n, err := strconv.Atoi(strings.SplitN(id, ".", 2)[0])
		if err == nil && n > bestN {
			best, bestN = id, n
		}
	}
	return best
}

// fillDocument puts v into doc: parameter defaults and request body
// examples. It changes only examples and defaults, and the enum of
// resource_id path parameters (this deployment's resources of the right
// kind).
func fillDocument(doc map[string]any, v tryValues) {
	home := cmp.Or(v.Home, "/home/"+v.User)
	dir := home + "/" + tryDir
	if info, ok := doc["info"].(map[string]any); ok {
		d, _ := info["description"].(string)
		info["description"] = "Examples are filled in for " + v.User + ": your resources, jobs, tasks and projects, and files under " + dir + ".\n\n" + d
	}
	paths, _ := doc["paths"].(map[string]any)
	for p, item := range paths {
		methods, _ := item.(map[string]any)
		for m, o := range methods {
			op, ok := o.(map[string]any)
			if !ok || !slices.Contains([]string{"get", "post", "put", "delete", "patch"}, m) {
				continue
			}
			id, _ := op["operationId"].(string)
			params, _ := op["parameters"].([]any)
			for _, pa := range params {
				param, _ := pa.(map[string]any)
				fillParam(param, p, id, v, dir)
			}
			if ex := bodyExamples(id, v, home, dir); ex != nil {
				if rb, ok := op["requestBody"].(map[string]any); ok {
					content, _ := rb["content"].(map[string]any)
					for ct, c := range content {
						if media, ok := c.(map[string]any); ok && ct == "application/json" {
							delete(media, "example")
							media["examples"] = ex
						}
					}
				}
			}
		}
	}
}

// fillParam sets a parameter's default (and the resource enum).
func fillParam(param map[string]any, p, op string, v tryValues, dir string) {
	name, _ := param["name"].(string)
	in, _ := param["in"].(string)
	var val string
	var enum []string
	switch {
	case in == "path" && name == "resource_id":
		switch {
		case strings.Contains(p, "/compute/"):
			enum = v.Compute
		case strings.Contains(p, "/filesystem/"), strings.Contains(p, "/storage/"):
			enum = v.Filesystem
		default:
			enum = v.All
		}
		if len(enum) > 0 {
			val = enum[0]
		}
	case in == "path" && name == "job_id":
		val = v.Job
		if op == "cancelJob" || op == "updateJob" {
			val = cmp.Or(v.QueuedJob, v.Job)
		}
	case in == "path" && name == "task_id":
		val = v.Task
	case in == "path" && name == "project_id":
		val = v.Project
	case in == "path" && name == "project_allocation_id":
		val = v.ProjectAlloc
	case in == "path" && name == "user_allocation_id":
		val = v.UserAlloc
	case in == "path" && name == "capability_id":
		val = v.Capability
	case in == "path" && name == "site_id":
		val = v.Site
	case in == "path" && name == "incident_id":
		val = v.Incident
	case in == "path" && name == "event_id":
		val = v.Event
	case in == "query" && name == "path" && op == "upload":
		val = dir + "/hello.txt"
	}
	if val == "" {
		return
	}
	schema, _ := param["schema"].(map[string]any)
	if schema == nil {
		schema = map[string]any{"type": "string"}
		param["schema"] = schema
	}
	if len(enum) > 1 {
		schema["enum"] = enum
	}
	schema["default"] = val
	param["example"] = val
	delete(param, "examples")
}

// jobExample is a JobSpec that runs here.
func jobExample(summary, name, exe string, args []string, duration int, home string) map[string]any {
	return map[string]any{"summary": summary, "value": map[string]any{
		"name":        name,
		"executable":  exe,
		"arguments":   args,
		"directory":   home,
		"stdout_path": name + ".out",
		"stderr_path": name + ".err",
		"resources":   map[string]any{"node_count": 1, "process_count": 1, "cpu_cores_per_process": 1, "memory": 134217728},
		"attributes":  map[string]any{"duration": duration},
	}}
}

// bodyExamples are an operation's request body examples, first the one
// Swagger UI fills in; nil keeps the document's.
func bodyExamples(op string, v tryValues, home, dir string) map[string]any {
	one := func(summary string, value map[string]any) map[string]any {
		return map[string]any{"example": map[string]any{"summary": summary, "value": value}}
	}
	file := dir + "/hello.txt"
	switch op {
	case "launchJob", "updateJob":
		return map[string]any{
			"hello":  jobExample("Print a greeting", "hello-world", "/bin/echo", []string{"Hello from IRI"}, 60, home),
			"sleep":  jobExample("Sleep for 60 seconds", "sleep-60", "/bin/sleep", []string{"60"}, 120, home),
			"exit-3": jobExample("Exit with code 3", "exit-3", "/bin/sh", []string{"-c", "exit 3"}, 60, home),
		}
	case "getJobs":
		return one("All of your jobs", map[string]any{})
	case "mkdir":
		return one("Make "+dir, map[string]any{"path": dir, "parent": true})
	case "ls":
		return one("List your home directory", map[string]any{"path": home})
	case "stat", "file", "checksum", "download":
		return one(file, map[string]any{"path": file})
	case "view":
		return one("Read "+file, map[string]any{"path": file, "offset": 0, "size": 1024})
	case "head":
		return one("First 10 lines of "+file, map[string]any{"path": file, "lines": 10})
	case "tail":
		return one("Last 10 lines of "+file, map[string]any{"path": file, "lines": 10})
	case "chmod":
		return one("Make "+file+" readable by all", map[string]any{"path": file, "mode": "644"})
	case "cp":
		return one("Copy "+file, map[string]any{"path": file, "target_path": dir + "/hello-copy.txt"})
	case "mv":
		return one("Rename the copy", map[string]any{"path": dir + "/hello-copy.txt", "target_path": dir + "/hello-moved.txt"})
	case "symlink":
		return one("Link to "+file, map[string]any{"path": file, "link_path": dir + "/hello-link.txt"})
	case "compress":
		return one("Archive "+dir, map[string]any{"path": dir, "target_path": home + "/" + tryDir + ".tar.gz"})
	case "extract":
		return one("Unpack the archive", map[string]any{"path": home + "/" + tryDir + ".tar.gz", "target_path": home + "/" + tryDir + "-extracted"})
	case "rm":
		return one("Remove the renamed copy", map[string]any{"path": dir + "/hello-moved.txt"})
	}
	return nil
}
