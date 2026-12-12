package fsop

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"gopkg.in/yaml.v3"
)

// specPath is the pinned IRI v2 specification.
const specPath = "../spec/all_spec_v2.yaml"

// refPath holds the reference implementation's per-operation result
// schemas; the pinned specification types a task result only as an object.
const refPath = "testdata/reference_results.schema.json"

// requestSchemas names the specification's request body schema for each
// operation. upload takes its path as a query parameter instead.
var requestSchemas = map[Op]string{
	OpLs:       "PostLsRequest",
	OpStat:     "PostStatRequest",
	OpHead:     "PostHeadRequest",
	OpTail:     "PostTailRequest",
	OpView:     "PostViewRequest",
	OpChecksum: "PostChecksumRequest",
	OpFile:     "PostFileRequest",
	OpMkdir:    "PostMakeDirRequest",
	OpRm:       "PostRmRequest",
	OpMv:       "PostMoveRequest",
	OpCp:       "PostCopyRequest",
	OpSymlink:  "PostFileSymlinkRequest",
	OpChmod:    "PutFileChmodRequest",
	OpChown:    "PutFileChownRequest",
	OpCompress: "PostCompressRequest",
	OpExtract:  "PostExtractRequest",
	OpDownload: "PostDownloadRequest",
}

// loadJSON reads a YAML or JSON document as a JSON value.
func loadJSON(t *testing.T, p string) any {
	t.Helper()
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("reading %s: %v", p, err)
	}
	var y any
	if err := yaml.Unmarshal(raw, &y); err != nil {
		t.Fatalf("parsing %s: %v", p, err)
	}
	b, err := json.Marshal(y)
	if err != nil {
		t.Fatal(err)
	}
	v, err := jsonschema.UnmarshalJSON(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func toJSONValue(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	out, err := jsonschema.UnmarshalJSON(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// closeObjects sets additionalProperties false on every object schema that
// lists properties and does not say otherwise, so an extra field fails.
func closeObjects(v any) {
	switch x := v.(type) {
	case map[string]any:
		if _, ok := x["properties"]; ok {
			if _, set := x["additionalProperties"]; !set {
				x["additionalProperties"] = false
			}
		}
		for _, c := range x {
			closeObjects(c)
		}
	case []any:
		for _, c := range x {
			closeObjects(c)
		}
	}
}

type schemas struct {
	spec    any
	task    *jsonschema.Schema
	results map[Op]*jsonschema.Schema
}

func loadSchemas(t *testing.T) *schemas {
	t.Helper()
	s := &schemas{spec: loadJSON(t, specPath), results: map[Op]*jsonschema.Schema{}}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	if err := c.AddResource("spec.json", s.spec); err != nil {
		t.Fatal(err)
	}
	var err error
	if s.task, err = c.Compile("spec.json#/components/schemas/Task"); err != nil {
		t.Fatal(err)
	}

	ref := loadJSON(t, refPath).(map[string]any)["ops"].(map[string]any)
	for _, op := range Ops {
		sch, ok := ref[string(op)]
		if !ok {
			t.Fatalf("no reference result schema for %s", op)
		}
		closeObjects(sch)
		url := "ref-" + string(op) + ".json"
		if err := c.AddResource(url, sch); err != nil {
			t.Fatal(err)
		}
		if s.results[op], err = c.Compile(url); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// requestSchema compiles the specification's request schema name, closed to
// extra top-level fields.
func (s *schemas) requestSchema(t *testing.T, name string) *jsonschema.Schema {
	t.Helper()
	comp := s.spec.(map[string]any)["components"].(map[string]any)["schemas"].(map[string]any)
	raw, ok := comp[name].(map[string]any)
	if !ok {
		t.Fatalf("specification has no schema %s", name)
	}
	cp := toJSONValue(t, raw).(map[string]any)
	cp["additionalProperties"] = false
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	if err := c.AddResource(name+".json", cp); err != nil {
		t.Fatal(err)
	}
	sch, err := c.Compile(name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return sch
}

// successResults performs every operation that can succeed and returns
// its result.
func successResults(t *testing.T) map[Op]Result {
	f := newFixture(t)
	f.write("a.txt", "line one\nline two\n")
	f.write("dir/b.txt", "b")
	f.symlink("a.txt", "link")
	out := map[Op]Result{}
	run := func(args OpArgs, content []byte) {
		t.Helper()
		res, err := f.runLimits(args, Limits{}, content)
		if err != nil {
			t.Fatalf("%s: %v", args.Op(), err)
		}
		out[args.Op()] = res
	}
	run(&LsRequest{Path: f.p("."), Recursive: true, ShowHidden: true}, nil)
	run(&StatRequest{Path: f.p("a.txt")}, nil)
	run(&HeadRequest{Path: f.p("a.txt"), Lines: ptr[int64](1)}, nil)
	run(&TailRequest{Path: f.p("a.txt"), Bytes: ptr[int64](4)}, nil)
	run(&ViewRequest{Path: f.p("a.txt"), Size: 4}, nil)
	run(&ChecksumRequest{Path: f.p("a.txt")}, nil)
	run(&FileRequest{Path: f.p("a.txt")}, nil)
	run(&MkdirRequest{Path: f.p("new/deep"), Parent: true}, nil)
	run(&CopyRequest{Path: f.p("a.txt"), TargetPath: f.p("c.txt")}, nil)
	run(&MoveRequest{Path: f.p("c.txt"), TargetPath: f.p("m.txt")}, nil)
	run(&SymlinkRequest{Path: f.p("m.txt"), LinkPath: f.p("ml")}, nil)
	run(&ChmodRequest{Path: f.p("m.txt"), Mode: "600"}, nil)
	run(&CompressRequest{Path: f.p("dir"), TargetPath: f.p("d.tar.gz")}, nil)
	run(&ExtractRequest{Path: f.p("d.tar.gz"), TargetPath: f.p("x")}, nil)
	run(&UploadRequest{Path: f.p("up")}, []byte("uploaded"))
	run(&DownloadRequest{Path: f.p("up")}, nil)
	run(&RmRequest{Path: f.p("m.txt")}, nil)
	return out
}

// TestResultsMatchSchemas checks each operation's result.json against the
// reference implementation's response model for that operation, closed to
// extra fields, and, wrapped in a Task, against the pinned specification.
func TestResultsMatchSchemas(t *testing.T) {
	s := loadSchemas(t)
	results := successResults(t)

	var checked []string
	for _, op := range Ops {
		res, ok := results[op]
		if !ok {
			continue
		}
		v := toJSONValue(t, res)
		if err := s.results[op].Validate(v); err != nil {
			t.Errorf("%s result does not match the reference model: %v\n%s", op, err, mustJSON(t, res))
		}
		task := toJSONValue(t, map[string]any{"id": "1.0", "status": "completed", "result": res})
		if err := s.task.Validate(task); err != nil {
			t.Errorf("%s result in a Task does not match the specification: %v", op, err)
		}
		checked = append(checked, string(op))
	}

	// Failures, chown's included, are {"output": "Error: ..."} in a
	// failed Task.
	f := newFixture(t)
	_, err := f.run(&ChownRequest{Path: f.p("a"), Owner: "x"})
	if err == nil {
		t.Fatal("chown succeeded")
	}
	er := ErrorResult(err)
	if !strings.HasPrefix(er.Output.(string), "Error: ") {
		t.Errorf("error result = %v", er)
	}
	if err := s.task.Validate(toJSONValue(t, map[string]any{"id": "1.0", "status": "failed", "result": er})); err != nil {
		t.Errorf("error result in a Task: %v", err)
	}
	for _, op := range []Op{OpRm, OpUpload, OpDownload, OpFile} {
		if err := s.results[op].Validate(toJSONValue(t, er)); err != nil {
			t.Errorf("error result against %s's string output: %v", op, err)
		}
	}

	sort.Strings(checked)
	want := []string{}
	for _, op := range Ops {
		if op != OpChown {
			want = append(want, string(op))
		}
	}
	sort.Strings(want)
	if !slices.Equal(checked, want) {
		t.Errorf("validated %v, want every operation but chown: %v", checked, want)
	}
	t.Logf("validated %d operation results against reference and specification schemas", len(checked))
}

// TestResultSchemasRejectDrift makes sure the closed schemas do reject a
// result with a renamed or extra field, so the test above can fail.
func TestResultSchemasRejectDrift(t *testing.T) {
	s := loadSchemas(t)
	bad := map[string]any{"output": []any{map[string]any{
		"name": "a", "type": "file", "user": "u", "group": "g", "permissions": "rw-r--r--",
		"last_modified": "2026-01-01T00:00:00Z", "size": 3, // size must be a string
	}}}
	if s.results[OpLs].Validate(toJSONValue(t, bad)) == nil {
		t.Error("ls schema accepted a numeric size")
	}
	extra := map[string]any{"output": map[string]any{"algorithm": "SHA-256", "checksum": "00", "extra": 1}}
	if s.results[OpChecksum].Validate(toJSONValue(t, extra)) == nil {
		t.Error("checksum schema accepted an extra field")
	}
}

// jsonFields lists the JSON names of a request type's fields.
func jsonFields(typ reflect.Type) []string {
	var out []string
	for i := range typ.NumField() {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		if name != "" && name != "-" {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// TestRequestsMatchSpec checks that each request type has exactly the
// specification's properties, that its JSON validates against the
// specification's schema, and that the specification's examples decode.
func TestRequestsMatchSpec(t *testing.T) {
	s := loadSchemas(t)
	comp := s.spec.(map[string]any)["components"].(map[string]any)["schemas"].(map[string]any)
	populated := map[Op]OpArgs{
		OpLs:       &LsRequest{Path: "/p", ShowHidden: true, NumericUID: true, Recursive: true, Dereference: true},
		OpStat:     &StatRequest{Path: "/p", Dereference: true},
		OpHead:     &HeadRequest{Path: "/p", Lines: ptr[int64](3), SkipTrailing: true},
		OpTail:     &TailRequest{Path: "/p", Bytes: ptr[int64](3), SkipHeading: true},
		OpView:     &ViewRequest{Path: "/p", Size: 10, Offset: 2},
		OpChecksum: &ChecksumRequest{Path: "/p"},
		OpFile:     &FileRequest{Path: "/p"},
		OpMkdir:    &MkdirRequest{Path: "/p", Parent: true},
		OpRm:       &RmRequest{Path: "/p"},
		OpMv:       &MoveRequest{Path: "/p", TargetPath: "/q"},
		OpCp:       &CopyRequest{Path: "/p", TargetPath: "/q", Dereference: true},
		OpSymlink:  &SymlinkRequest{Path: "/p", LinkPath: "/q"},
		OpChmod:    &ChmodRequest{Path: "/p", Mode: "755"},
		OpChown:    &ChownRequest{Path: "/p", Owner: "u", Group: "g"},
		OpCompress: &CompressRequest{Path: "/p", TargetPath: "/q.tar.gz", MatchPattern: ptr(".*"), Dereference: true, Compression: GzipCompression},
		OpExtract:  &ExtractRequest{Path: "/p.tar.gz", TargetPath: "/q", Compression: GzipCompression},
		OpDownload: &DownloadRequest{Path: "/p"},
	}
	checked := 0
	for op, name := range requestSchemas {
		t.Run(string(op), func(t *testing.T) {
			raw := comp[name].(map[string]any)
			var props []string
			for k := range raw["properties"].(map[string]any) {
				props = append(props, k)
			}
			sort.Strings(props)
			args := populated[op]
			if got := jsonFields(reflect.TypeOf(args).Elem()); !slices.Equal(got, props) {
				t.Errorf("%T fields %v, specification %s has %v", args, got, name, props)
			}
			sch := s.requestSchema(t, name)
			if err := sch.Validate(toJSONValue(t, args)); err != nil {
				t.Errorf("%T JSON does not validate against %s: %v\n%s", args, name, err, mustJSON(t, args))
			}
			// Each specification example that is valid against its own
			// schema decodes with its path intact.
			examples, _ := raw["examples"].([]any)
			for _, ex := range examples {
				exm := ex.(map[string]any)
				exv := toJSONValue(t, ex)
				// The examples write source_path, which the schema
				// does not list; check them against the schema with it
				// renamed to path.
				if sp, ok := exm["source_path"]; ok {
					renamed := map[string]any{}
					for k, v := range exm {
						renamed[k] = v
					}
					delete(renamed, "source_path")
					renamed["path"] = sp
					exv = toJSONValue(t, renamed)
				}
				if err := sch.Validate(exv); err != nil {
					t.Logf("specification example for %s is not valid against its own schema, skipped: %v", name, err)
					continue
				}
				req := Request{Args: []byte(mustJSON(t, ex))}
				got, err := req.DecodeArgs(op)
				if err != nil {
					t.Errorf("example %v: %v", ex, err)
					continue
				}
				want := exm["path"]
				if want == nil {
					want = exm["source_path"]
				}
				if p := reflect.ValueOf(got).Elem().FieldByName("Path").String(); p != want {
					t.Errorf("example %v decoded path %q", ex, p)
				}
			}
			checked++
		})
	}
	if checked != len(requestSchemas) {
		t.Errorf("checked %d request schemas, want %d", checked, len(requestSchemas))
	}

	// upload's path is a query parameter of the upload operation.
	up := s.spec.(map[string]any)["paths"].(map[string]any)["/api/v2/filesystem/upload/{resource_id}"].(map[string]any)["post"].(map[string]any)
	found := false
	for _, p := range up["parameters"].([]any) {
		pm := p.(map[string]any)
		if pm["name"] == "path" && pm["in"] == "query" {
			found = true
		}
	}
	if !found || !slices.Equal(jsonFields(reflect.TypeOf(UploadRequest{})), []string{"path"}) {
		t.Error("upload: specification has no path query parameter, or UploadRequest differs")
	}

	// The specification's filesystem operations are exactly Ops (plus the
	// resource listing).
	var specOps []string
	for p := range s.spec.(map[string]any)["paths"].(map[string]any) {
		if rest, ok := strings.CutPrefix(p, "/api/v2/filesystem/"); ok {
			op, _, _ := strings.Cut(rest, "/")
			if op != "resources" {
				specOps = append(specOps, op)
			}
		}
	}
	sort.Strings(specOps)
	var ours []string
	for _, op := range Ops {
		ours = append(ours, string(op))
	}
	sort.Strings(ours)
	if !slices.Equal(specOps, ours) {
		t.Errorf("specification operations %v, Ops %v", specOps, ours)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
