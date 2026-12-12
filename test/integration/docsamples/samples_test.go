//go:build linux || darwin

// Package docsamples_test keeps the sample responses in docs/using
// honest. A sample is a json code block right after an sh code block
// whose last command is a curl request. TestSamples sends each documented
// request to a personal HTCondor (internal/condortest) and checks that the
// sample has the response's shape: the same keys, with values of the same
// JSON types. Values are not compared, and a sample's list may be shorter
// than the response's and its _links may name fewer links.
//
// With -update the test writes each response into the page in place of
// its sample, with this environment's values (URLs, directories, job and
// task ids, host names) replaced by the documentation's, _links cut to
// self and long lists cut to their first entries.
//
//	PATH=<htcondor>/sbin:<htcondor>/bin:$PATH go test -v ./test/integration/docsamples
//	PATH=... go test ./test/integration/docsamples -run TestSamples -args -update
package docsamples_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"

	"github.com/bbockelm/htcondor-iri/docs"
	"github.com/bbockelm/htcondor-iri/internal/condortest"
)

var update = flag.Bool("update", false, "write the responses into the pages as their samples")

// docsDir is the documentation's directory in the checkout.
const docsDir = "../../../docs"

func TestMain(m *testing.M) {
	os.Exit(condortest.Run(m, condortest.Options{
		Config: `IRI_FACILITY_NAME = Example Facility
IRI_FACILITY_SHORT_NAME = example
IRI_COMPUTE_pool_DESCRIPTION = The HTCondor pool behind ap.example.org
`,
		Setup: func(s *condortest.Setup) error {
			// The projects the pages' examples charge.
			p := filepath.Join(s.Dir, "projects.map")
			if err := os.WriteFile(p, []byte("* alice physics-lab,climate-model\n* bob physics-lab\n"), 0o644); err != nil {
				return err
			}
			s.AddConfig("IRI_ACCOUNT_PROJECT_MAP = %s", p)
			return nil
		},
	}))
}

// block is one sample: a json code block and the request before it.
type block struct {
	page    string // under docs/, such as using/jobs.md
	heading string // the nearest heading above it
	method  string
	path    string // under /api/v2, as written, with the query
	sample  []byte
	// start and stop delimit the json block's content in the page.
	start, stop int
}

func (b block) key() string {
	return fmt.Sprintf("%s#%s: %s %s", b.page, b.heading, b.method, b.path)
}

var md = goldmark.New()

// docBlocks finds the samples of docs/using and returns them with each
// page's source.
func docBlocks(t *testing.T) ([]block, map[string][]byte) {
	t.Helper()
	// The pages come from the docs package's embedded copy, so the test
	// binary checks them wherever it runs; -update reads and writes the
	// checkout instead.
	var fsys fs.FS = docs.FS
	if *update {
		fsys = os.DirFS(docsDir)
	}
	names, err := fs.Glob(fsys, "using/*.md")
	if err != nil || len(names) == 0 {
		t.Fatalf("no pages in using/: %v", err)
	}
	var out []block
	srcs := map[string][]byte{}
	for _, name := range names {
		src, err := fs.ReadFile(fsys, name)
		if err != nil {
			t.Fatal(err)
		}
		page := name
		srcs[page] = src
		doc := md.Parser().Parse(text.NewReader(src))
		heading := ""
		for n := doc.FirstChild(); n != nil; n = n.NextSibling() {
			if h, ok := n.(*ast.Heading); ok {
				heading = string(h.Lines().Value(src))
				continue
			}
			cb, ok := n.(*ast.FencedCodeBlock)
			if !ok || string(cb.Language(src)) != "json" {
				continue
			}
			prev, ok := n.PreviousSibling().(*ast.FencedCodeBlock)
			if !ok || string(prev.Language(src)) != "sh" {
				continue
			}
			sh := string(prev.Lines().Value(src))
			if !strings.Contains(sh, "curl ") {
				continue
			}
			method, path, err := curlRequest(sh)
			if err != nil {
				t.Errorf("%s#%s: %v", page, heading, err)
				continue
			}
			lines := cb.Lines()
			if lines.Len() == 0 {
				t.Errorf("%s#%s: empty sample", page, heading)
				continue
			}
			b := block{page: page, heading: heading, method: method, path: path,
				start: lines.At(0).Start, stop: lines.At(lines.Len() - 1).Stop}
			b.sample = src[b.start:b.stop]
			out = append(out, b)
		}
	}
	return out, srcs
}

// curlRequest is the method and API path of the last curl command in sh.
func curlRequest(sh string) (method, path string, err error) {
	sh = strings.ReplaceAll(sh, "\\\n", " ")
	i := strings.LastIndex(sh, "curl ")
	data := false
	words := shellWords(sh[i:])
	for j, w := range words {
		switch {
		case w == "-X" && j+1 < len(words):
			method = words[j+1]
		case w == "-d" || w == "--data" || w == "-F":
			data = true
		case strings.HasPrefix(w, "$API/"):
			path = strings.TrimPrefix(w, "$API")
		case strings.Contains(w, "/api/v2/"):
			path = w[strings.Index(w, "/api/v2/")+len("/api/v2"):]
		}
	}
	if path == "" {
		return "", "", fmt.Errorf("no API URL in %q", sh[i:])
	}
	if method == "" {
		method = http.MethodGet
		if data {
			method = http.MethodPost
		}
	}
	return method, path, nil
}

// shellWords splits one shell command into words, with quotes removed and
// nothing expanded. It stops at the end of the command: an unquoted
// newline, |, ), ; or >.
func shellWords(s string) []string {
	var words []string
	var w strings.Builder
	in := false // a word has begun
	var quote rune
	for _, r := range s {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				w.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote, in = r, true
		case strings.ContainsRune("\n|);>", r):
			if in {
				words = append(words, w.String())
			}
			return words
		case r == ' ' || r == '\t':
			if in {
				words = append(words, w.String())
				w.Reset()
				in = false
			}
		default:
			w.WriteRune(r)
			in = true
		}
	}
	if in {
		words = append(words, w.String())
	}
	return words
}

// run is the state the samples share, in order.
type run struct {
	env   *condortest.Env
	alice *condortest.Client
	dir   string            // alice's directory for the examples' files
	vars  map[string]string // the pages' variables and example ids
	norm  *normalizer
}

func (r *run) do(ctx context.Context, t *testing.T, method, path string, body any) *condortest.Response {
	t.Helper()
	resp, err := r.alice.Do(ctx, method, path, body, nil)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	if resp.Status != http.StatusOK {
		t.Fatalf("%s %s: %d %s", method, path, resp.Status, resp.Body)
	}
	return resp
}

// task starts a filesystem operation, waits for it to finish and sets
// $TASK.
func (r *run) task(ctx context.Context, t *testing.T, op string, body any) {
	t.Helper()
	id := condortest.Str(r.do(ctx, t, http.MethodPost, "/filesystem/"+op+"/"+r.vars["$FS"], body).JSON(), "task_id")
	r.waitTask(ctx, t, id)
}

func (r *run) waitTask(ctx context.Context, t *testing.T, id string) {
	t.Helper()
	got, err := r.alice.WaitTask(ctx, id, 2*time.Minute)
	if err != nil || condortest.Str(got, "status") != "completed" {
		t.Fatalf("task %s: %v %v", id, err, got)
	}
	r.vars["$TASK"] = id
	r.norm.task(id)
}

// sample says how to run one documented request.
type sample struct {
	page, heading, method, path string
	anon                        bool // sent without a token
	// keep is how many entries of a list -update keeps (default 2).
	keep int
	// before runs first: what the page's earlier commands did.
	before func(ctx context.Context, t *testing.T, r *run)
	// body is the request's JSON body, the page's with this environment's
	// values.
	body func(r *run) any
	// after sees the answer.
	after func(t *testing.T, r *run, got any)
	// fix changes the normalized answer for -update.
	fix func(r *run, v any)
}

func (s sample) key() string {
	return fmt.Sprintf("%s#%s: %s %s", s.page, s.heading, s.method, s.path)
}

// samples are the documented requests, in the order they run.
var samples = []sample{
	{page: "using/overview.md", heading: "Resources", method: "GET", path: "/status/resources", anon: true, keep: 1},
	{page: "using/overview.md", heading: "Accounts and projects", method: "GET", path: "/account/projects"},
	{page: "using/tokens.md", heading: "Check the token", method: "GET", path: "/account/whoami"},
	{
		page: "using/jobs.md", heading: "Submit", method: "POST", path: "/compute/job/$COMPUTE",
		body: func(r *run) any {
			return map[string]any{
				"name":        "hello",
				"executable":  "/bin/bash",
				"arguments":   []string{"-lc", "hostname; date"},
				"directory":   r.dir,
				"stdout_path": "hello.out",
				"stderr_path": "hello.err",
				"resources":   map[string]any{"cpu_cores_per_process": 1, "memory": 1 << 30, "exclusive_node_use": false},
				"attributes":  map[string]any{"duration": 600, "account": "physics-lab"},
			}
		},
		after: func(t *testing.T, r *run, got any) {
			id := condortest.Str(asMap(got), "id")
			if id == "" {
				t.Fatalf("submit: no id in %v", got)
			}
			r.vars["1234.0"] = id
			r.norm.job(id)
		},
	},
	{
		page: "using/jobs.md", heading: "Status", method: "GET", path: "/compute/status/$COMPUTE/1234.0",
		before: func(ctx context.Context, t *testing.T, r *run) {
			got, err := r.alice.WaitJob(ctx, r.env.ComputeID, r.vars["1234.0"], 4*time.Minute)
			if err != nil || condortest.Str(got, "status", "state") != "completed" {
				t.Fatalf("job %s: %v %v", r.vars["1234.0"], err, got)
			}
		},
	},
	{
		page: "using/jobs.md", heading: "List", method: "POST", path: "/compute/status/$COMPUTE?limit=20",
		body: func(*run) any { return map[string]any{"state": []string{"completed", "failed"}} },
		before: func(ctx context.Context, t *testing.T, r *run) {
			// A job that has just finished can take a moment to be listed
			// among the finished ones.
			body := map[string]any{"state": []string{"completed", "failed"}}
			err := condortest.Poll(ctx, time.Minute, 250*time.Millisecond, func(ctx context.Context) (bool, error) {
				var jobs []any
				resp, err := r.alice.Do(ctx, http.MethodPost, "/compute/status/"+r.env.ComputeID, body, nil)
				if err == nil {
					err = resp.Decode(&jobs)
				}
				return err == nil && len(jobs) > 0, err
			})
			if err != nil {
				t.Fatalf("listing finished jobs: %v", err)
			}
		},
	},
	{
		page: "using/filesystem.md", heading: "Run an operation", method: "POST", path: "/filesystem/ls/$FS",
		body: func(r *run) any { return map[string]any{"path": r.dir} },
		after: func(t *testing.T, r *run, got any) {
			id := condortest.Str(asMap(got), "task_id")
			if id == "" {
				t.Fatalf("ls: no task_id in %v", got)
			}
			r.vars["$TASK"] = id
			r.norm.task(id)
		},
	},
	{
		page: "using/filesystem.md", heading: "Read the result", method: "GET", path: "/task/$TASK",
		before: func(ctx context.Context, t *testing.T, r *run) { r.waitTask(ctx, t, r.vars["$TASK"]) },
	},
	{
		page: "using/filesystem.md", heading: "View", method: "GET", path: "/task/$TASK",
		before: func(ctx context.Context, t *testing.T, r *run) {
			r.task(ctx, t, "view", map[string]any{"path": filepath.Join(r.dir, "hello.out")})
		},
		fix: func(r *run, v any) {
			// The content changed with the host name: its end moves.
			out := asMap(asMap(asMap(v)["result"])["output"])
			c, ok := out["content"].(string)
			start, isNum := out["start_position"].(json.Number)
			if ok && isNum {
				if s, err := start.Int64(); err == nil {
					out["end_position"] = json.Number(fmt.Sprint(s + int64(len(c))))
				}
			}
		},
	},
	{
		page: "using/filesystem.md", heading: "Download", method: "GET", path: "/task/$TASK",
		before: func(ctx context.Context, t *testing.T, r *run) {
			r.task(ctx, t, "download", map[string]any{"path": filepath.Join(r.dir, "hello.out")})
		},
		fix: func(r *run, v any) {
			res := asMap(asMap(v)["result"])
			if s, ok := res["output"].(string); ok {
				if b, err := base64.StdEncoding.DecodeString(s); err == nil {
					res["output"] = base64.StdEncoding.EncodeToString([]byte(r.norm.text(string(b))))
				}
			}
		},
	},
	{
		page: "using/filesystem.md", heading: "Upload", method: "GET", path: "/task/$TASK",
		before: func(ctx context.Context, t *testing.T, r *run) {
			id := r.upload(ctx, t, filepath.Join(r.dir, "input.dat"), []byte("x,y\n1,2\n3,5\n"))
			r.waitTask(ctx, t, id)
		},
	},
	{page: "using/filesystem.md", heading: "List tasks", method: "GET", path: "/task", keep: 1},
	{
		page: "using/errors.md", heading: "Read-only and maintenance", method: "GET", path: "/x-htcondor/service", anon: true,
		before: func(ctx context.Context, t *testing.T, r *run) {
			// alice is the environment's administrator.
			until := time.Now().Add(time.Hour).UTC().Truncate(time.Second).Format(time.RFC3339)
			resp, err := r.alice.Do(ctx, http.MethodPut, "/x-htcondor/admin/mode",
				map[string]any{"mode": "read-only", "message": "Moving the spool", "until": until}, nil)
			if err != nil || resp.Status != http.StatusOK {
				t.Fatalf("read-only: %v %v", err, resp)
			}
		},
		after: func(t *testing.T, r *run, _ any) {
			resp, err := r.alice.Do(context.Background(), http.MethodPut, "/x-htcondor/admin/mode", map[string]any{"mode": "normal"}, nil)
			if err != nil || resp.Status != http.StatusOK {
				t.Errorf("normal again: %v %v", err, resp)
			}
		},
	},
}

// upload posts content as alice's file at path and returns the task's id.
func (r *run) upload(ctx context.Context, t *testing.T, path string, content []byte) string {
	t.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	part, err := w.CreateFormFile("file", filepath.Base(path))
	if err == nil {
		_, err = part.Write(content)
	}
	if err == nil {
		err = w.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	u := r.env.URL + "/api/v2/filesystem/upload/" + r.vars["$FS"] + "?path=" + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, &body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+r.env.Token(t, "alice"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if resp.StatusCode != http.StatusOK || json.Unmarshal(b, &out) != nil {
		t.Fatalf("upload: %d %s", resp.StatusCode, b)
	}
	return condortest.Str(out, "task_id")
}

// TestSampleBindings: every sample in docs/using has a request in samples
// and parses, and every request in samples has its sample. It needs no
// HTCondor.
func TestSampleBindings(t *testing.T) {
	blocks, _ := docBlocks(t)
	bound := bind(t, blocks)
	if len(bound) != len(samples) {
		t.Fatalf("%d samples bound, want %d", len(bound), len(samples))
	}
	t.Logf("%d samples, each with its request", len(bound))
}

// bind matches the pages' samples to samples, by page, heading, method
// and path, and checks that each parses as JSON.
func bind(t *testing.T, blocks []block) map[string]block {
	t.Helper()
	want := map[string]bool{}
	for _, s := range samples {
		if want[s.key()] {
			t.Errorf("samples lists %s twice", s.key())
		}
		want[s.key()] = true
	}
	bound := map[string]block{}
	for _, b := range blocks {
		if !want[b.key()] {
			t.Errorf("%s: a sample with no request in samples", b.key())
			continue
		}
		if _, dup := bound[b.key()]; dup {
			t.Errorf("%s: two samples", b.key())
		}
		if _, err := decode(b.sample); err != nil {
			t.Errorf("%s: the sample is not JSON: %v", b.key(), err)
		}
		bound[b.key()] = b
	}
	for _, s := range samples {
		if _, ok := bound[s.key()]; !ok {
			t.Errorf("%s: no sample in the pages", s.key())
		}
	}
	return bound
}

func decode(b []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	if d.More() {
		return nil, errors.New("more than one JSON value")
	}
	return v, nil
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

// TestSamples sends each documented request and compares the response
// with the page's sample.
func TestSamples(t *testing.T) {
	env := condortest.Get(t)
	ctx := context.Background()
	blocks, srcs := docBlocks(t)
	bound := bind(t, blocks)
	if t.Failed() {
		t.FailNow()
	}
	r := &run{
		env:   env,
		alice: env.Client("alice"),
		dir:   filepath.Join(env.Home("alice"), "iri"),
		vars:  map[string]string{"$COMPUTE": env.ComputeID, "$FS": env.Filesystems["home"]},
		norm:  newNormalizer(env),
	}
	if err := os.MkdirAll(r.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	checks := condortest.NewChecks(t)
	updated := map[string][]block{}
	responses := map[string]any{}
	for _, s := range samples {
		if s.before != nil {
			s.before(ctx, t, r)
		}
		path := s.path
		for _, k := range []string{"$COMPUTE", "$FS", "$TASK", "1234.0"} {
			path = strings.ReplaceAll(path, k, r.vars[k])
		}
		var body any
		if s.body != nil {
			body = s.body(r)
		}
		c := r.alice
		if s.anon {
			c = env.Client("")
		}
		resp, err := c.Do(ctx, s.method, path, body, nil)
		if err != nil {
			t.Fatalf("%s: %v", s.key(), err)
		}
		got, err := decode(resp.Body)
		if resp.Status != http.StatusOK || err != nil {
			t.Fatalf("%s: %d %v %s", s.key(), resp.Status, err, resp.Body)
		}
		if s.after != nil {
			s.after(t, r, got)
		}
		responses[s.key()] = got
		b := bound[s.key()]
		if *update {
			updated[b.page] = append(updated[b.page], b)
			continue
		}
		doc, _ := decode(b.sample)
		var diffs []string
		compare("", doc, got, &diffs)
		checks.Check(s.key(), len(diffs) == 0, "%s", strings.Join(append([]string{"shape matches"}, diffs...), "; "))
	}
	if *update {
		// The ids are known only once every request has run.
		for page, bs := range updated {
			src := srcs[page]
			slices.SortFunc(bs, func(a, b block) int { return b.start - a.start })
			for _, b := range bs {
				s := samples[slices.IndexFunc(samples, func(s sample) bool { return s.key() == b.key() })]
				v, trimmed := r.norm.value(responses[s.key()], cmpOr(s.keep, 2))
				if s.fix != nil {
					s.fix(r, v)
				}
				for _, p := range trimmed {
					t.Logf("%s: shortened %s", s.key(), p)
				}
				src = slices.Concat(src[:b.start], format(t, v), src[b.stop:])
			}
			if err := os.WriteFile(filepath.Join(docsDir, page), src, 0o644); err != nil {
				t.Fatal(err)
			}
			t.Logf("wrote %d samples into %s", len(bs), page)
		}
		return
	}
	checks.Done(len(samples))
}

func cmpOr(a, b int) int {
	if a != 0 {
		return a
	}
	return b
}

func format(t *testing.T, v any) []byte {
	t.Helper()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// compare appends to diffs where the sample doc and the response live
// differ in shape. A null on either side matches anything; a sample's
// list may be shorter, and its _links may name fewer links.
func compare(at string, doc, live any, diffs *[]string) {
	if doc == nil || live == nil {
		return
	}
	where := at
	if where == "" {
		where = "the body"
	}
	switch d := doc.(type) {
	case map[string]any:
		l, ok := live.(map[string]any)
		if !ok {
			*diffs = append(*diffs, fmt.Sprintf("%s: an object in the sample, %s in the response", where, kind(live)))
			return
		}
		for k, v := range d {
			if lv, ok := l[k]; ok {
				compare(at+"."+k, v, lv, diffs)
			} else {
				*diffs = append(*diffs, fmt.Sprintf("%s.%s: in the sample, not in the response", at, k))
			}
		}
		if strings.HasSuffix(at, "._links") {
			return
		}
		for k := range l {
			if _, ok := d[k]; !ok {
				*diffs = append(*diffs, fmt.Sprintf("%s.%s: in the response, not in the sample", at, k))
			}
		}
	case []any:
		l, ok := live.([]any)
		if !ok {
			*diffs = append(*diffs, fmt.Sprintf("%s: a list in the sample, %s in the response", where, kind(live)))
			return
		}
		if len(d) > len(l) {
			*diffs = append(*diffs, fmt.Sprintf("%s: %d entries in the sample, %d in the response", where, len(d), len(l)))
			return
		}
		for i := range d {
			compare(fmt.Sprintf("%s[%d]", at, i), d[i], l[i], diffs)
		}
	default:
		if kind(doc) != kind(live) {
			*diffs = append(*diffs, fmt.Sprintf("%s: %s in the sample, %s in the response", where, kind(doc), kind(live)))
		}
	}
}

func kind(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case map[string]any:
		return "an object"
	case []any:
		return "a list"
	case string:
		return "a string"
	case json.Number:
		return "a number"
	case bool:
		return "a boolean"
	}
	return fmt.Sprintf("%T", v)
}

// normalizer puts the documentation's values in place of this
// environment's.
type normalizer struct {
	env     *condortest.Env
	strs    [][2]string // replacements in strings, in order
	jobs    map[string]string
	tasks   map[string]string
	nextJob int
	nextTsk int
}

func newNormalizer(env *condortest.Env) *normalizer {
	n := &normalizer{env: env, jobs: map[string]string{}, tasks: map[string]string{}, nextJob: 1234, nextTsk: 1301}
	add := func(from, to string) {
		if from != "" {
			n.strs = append(n.strs, [2]string{from, to})
		}
	}
	add(env.URL+"/idp", "https://cilogon.org")
	add(env.URL, "https://iri.example.org")
	dirs := []string{env.Dir}
	if real, err := filepath.EvalSymlinks(env.Dir); err == nil && real != env.Dir {
		dirs = append([]string{real}, dirs...)
	}
	for _, d := range dirs {
		add(filepath.Join(d, "fs", "home"), "/home")
		add(filepath.Join(d, "fs", "scratch"), "/scratch")
	}
	add("demo-user-alice", "http://cilogon.org/serverA/users/1234")
	if h, err := os.Hostname(); err == nil {
		add(h, "node042")
		if short, _, ok := strings.Cut(h, "."); ok {
			add(short, "node042")
		}
	}
	return n
}

// job and task record ids to replace with the documentation's.
func (n *normalizer) job(id string) {
	if _, ok := n.jobs[id]; !ok {
		n.jobs[id] = fmt.Sprintf("%d.0", n.nextJob)
		n.nextJob++
	}
}

func (n *normalizer) task(id string) {
	if _, ok := n.tasks[id]; !ok {
		_, rest, _ := strings.Cut(id, "-")
		n.tasks[id] = fmt.Sprintf("%d.0-%s", n.nextTsk, rest)
		n.nextTsk++
	}
}

// text replaces the environment's values in s.
func (n *normalizer) text(s string) string {
	for _, p := range n.strs {
		s = strings.ReplaceAll(s, p[0], p[1])
	}
	for from, to := range n.tasks {
		s = strings.ReplaceAll(s, from, to)
	}
	for from, to := range n.jobs {
		if s == from {
			return to
		}
		if strings.HasSuffix(s, "/"+from) {
			s = strings.TrimSuffix(s, from) + to
		}
	}
	return s
}

// value is v with the documentation's values, its _links cut to self and
// its lists to keep entries; trimmed lists where it cut.
func (n *normalizer) value(v any, keep int) (any, []string) {
	var trimmed []string
	var walk func(at string, v any) any
	walk = func(at string, v any) any {
		switch v := v.(type) {
		case map[string]any:
			out := map[string]any{}
			for k, c := range v {
				out[k] = walk(at+"."+k, c)
			}
			if l, ok := out["_links"].(map[string]any); ok && l["self"] != nil && len(l) > 1 {
				out["_links"] = map[string]any{"self": l["self"]}
			}
			for k, to := range map[string]any{"schedd": "ap.example.org", "provider": "cilogon"} {
				if _, ok := out[k].(string); ok {
					out[k] = to
				}
			}
			if id, ok := out["cluster_id"].(json.Number); ok {
				for from, to := range n.jobs {
					if strings.TrimSuffix(from, ".0") == id.String() {
						out["cluster_id"] = json.Number(strings.TrimSuffix(to, ".0"))
					}
				}
			}
			// A file's owner in ls output.
			if _, ok := out["permissions"]; ok {
				for _, k := range []string{"user", "group"} {
					if _, ok := out[k].(string); ok {
						out[k] = "alice"
					}
				}
			}
			return out
		case []any:
			if len(v) > keep {
				trimmed = append(trimmed, fmt.Sprintf("%s from %d entries to %d", at, len(v), keep))
				v = v[:keep]
			}
			out := make([]any, len(v))
			for i, c := range v {
				out[i] = walk(fmt.Sprintf("%s[%d]", at, i), c)
			}
			return out
		case string:
			return n.text(v)
		}
		return v
	}
	return walk("", v), trimmed
}

func TestCompare(t *testing.T) {
	live := `{"_links": {"self": {"href": "x"}, "next": {"href": "y"}}, "id": "1.0", "n": 3, "ok": true, "list": [{"a": 1}, {"a": 2}], "opt": null}`
	for _, c := range []struct {
		doc  string
		diff bool
	}{
		{`{"_links": {"self": {"href": "z"}}, "id": "1234.0", "n": 7, "ok": false, "list": [{"a": 9}], "opt": "x"}`, false},
		{`{"_links": {"self": {"href": "z"}}, "id": "1234.0", "n": 7, "ok": false, "list": [], "opt": null}`, false},
		{`{"_links": {"self": {"href": "z"}}, "id": 1234, "n": 7, "ok": false, "list": [], "opt": null}`, true},                        // a type
		{`{"_links": {"self": {"href": "z"}}, "n": 7, "ok": false, "list": [], "opt": null}`, true},                                    // a key the response has
		{`{"_links": {"self": {"href": "z"}}, "id": "", "n": 7, "ok": false, "list": [], "opt": null, "gone": 1}`, true},               // a key it lacks
		{`{"_links": {"self": {"href": "z"}}, "id": "", "n": 7, "ok": false, "list": [{"a": 1}, {"a": 2}, {"a": 3}], "opt": 1}`, true}, // a longer list
		{`{"_links": {"self": {"href": "z"}}, "id": "", "n": 7, "ok": false, "list": [{"b": 1}], "opt": 1}`, true},                     // a key in a list's entry
		{`[]`, true},
	} {
		d, err := decode([]byte(c.doc))
		if err != nil {
			t.Fatal(err)
		}
		l, _ := decode([]byte(live))
		var diffs []string
		compare("", d, l, &diffs)
		if (len(diffs) > 0) != c.diff {
			t.Errorf("%s: diffs %q, want any: %v", c.doc, diffs, c.diff)
		}
	}
}
