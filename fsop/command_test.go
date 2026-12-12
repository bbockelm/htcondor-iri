package fsop

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// job is a task job's working directory.
type job struct {
	t   *testing.T
	dir string
}

func newJob(t *testing.T) *job {
	return &job{t: t, dir: t.TempDir()}
}

func (j *job) request(v any) {
	j.t.Helper()
	var b []byte
	switch x := v.(type) {
	case string:
		b = []byte(x)
	default:
		var err error
		if b, err = json.Marshal(v); err != nil {
			j.t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(j.dir, RequestFile), b, 0o644); err != nil {
		j.t.Fatal(err)
	}
}

func (j *job) run(args ...string) (int, map[string]any, string) {
	j.t.Helper()
	var stderr bytes.Buffer
	code := command(args, j.dir, &stderr)
	raw, err := os.ReadFile(filepath.Join(j.dir, ResultFile))
	if err != nil {
		j.t.Fatalf("no %s: %v", ResultFile, err)
	}
	var res map[string]any
	if err := json.Unmarshal(raw, &res); err != nil {
		j.t.Fatalf("%s is not JSON: %v\n%s", ResultFile, err, raw)
	}
	if _, err := os.Stat(filepath.Join(j.dir, ResultFile+".tmp")); err == nil {
		j.t.Error("temporary result file left behind")
	}
	return code, res, stderr.String()
}

func TestCommand(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "hello\n")

	// The facility path differs from the local directory: root_dir.
	j := newJob(t)
	req, err := NewRequest(facRoot, Limits{}, &ViewRequest{Path: f.p("a.txt")})
	if err != nil {
		t.Fatal(err)
	}
	req.RootDir = f.dir
	j.request(req)
	code, res, stderr := j.run("view")
	if code != ExitOK || stderr != "" {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	out := res["output"].(map[string]any)
	if out["content"] != "hello\n" || out["content_type"] != "bytes" {
		t.Errorf("result = %v", res)
	}

	// Without root_dir the root path is opened as is.
	j = newJob(t)
	j.request(map[string]any{"root": f.dir, "args": map[string]any{"path": f.dir + "/a.txt"}})
	if code, res, _ := j.run("checksum"); code != ExitOK || res["output"].(map[string]any)["algorithm"] != "SHA-256" {
		t.Errorf("checksum: exit %d, %v", code, res)
	}

	// Upload reads upload.bin beside request.json.
	j = newJob(t)
	j.request(map[string]any{"op": "upload", "root": facRoot, "root_dir": f.dir, "args": map[string]any{"path": f.p("up.bin")}, "limits": map[string]any{"upload": 10}})
	if err := os.WriteFile(filepath.Join(j.dir, UploadFile), []byte("uploaded"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, res, _ := j.run("upload"); code != ExitOK || f.read("up.bin") != "uploaded" {
		t.Errorf("upload: exit %d, %v", code, res)
	}
	if err := os.WriteFile(filepath.Join(j.dir, UploadFile), []byte("far too large"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, res, _ := j.run("upload"); code != ExitTooLarge || !strings.Contains(res["output"].(string), "storage resource") {
		t.Errorf("oversized upload: exit %d, %v", code, res)
	}

	// Download is base64.
	j = newJob(t)
	j.request(map[string]any{"root": facRoot, "root_dir": f.dir, "args": map[string]any{"path": f.p("a.txt")}})
	code, res, _ = j.run("download")
	if dec, err := base64.StdEncoding.DecodeString(res["output"].(string)); code != ExitOK || err != nil || string(dec) != "hello\n" {
		t.Errorf("download: exit %d, %v", code, res)
	}
}

func TestCommandFailures(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "hello\n")
	good := map[string]any{"root": facRoot, "root_dir": f.dir, "args": map[string]any{"path": f.p("a.txt")}}
	with := func(k string, v any) map[string]any {
		m := map[string]any{}
		for kk, vv := range good {
			m[kk] = vv
		}
		m[k] = v
		return m
	}
	for _, tc := range []struct {
		name    string
		args    []string
		request any // nil: no request.json
		code    int
		msg     string
	}{
		{"no op", nil, good, ExitInvalid, "usage"},
		{"two ops", []string{"view", "ls"}, good, ExitInvalid, "usage"},
		{"unknown op", []string{"frob"}, good, ExitInvalid, "unknown operation"},
		{"no request", []string{"view"}, nil, ExitInvalid, RequestFile},
		{"bad json", []string{"view"}, "{", ExitInvalid, "parsing"},
		{"unknown field", []string{"view"}, with("bogus", 1), ExitInvalid, "bogus"},
		{"op mismatch", []string{"view"}, with("op", "rm"), ExitInvalid, `operation "rm"`},
		{"relative root", []string{"view"}, with("root", "fac"), ExitInvalid, "root"},
		{"missing root dir", []string{"view"}, with("root_dir", f.dir+"/nope"), ExitNotFound, "opening filesystem root"},
		{"chown", []string{"chown"}, good, ExitNotSupported, "not supported"},
		{"not found", []string{"view"}, with("args", map[string]any{"path": f.p("nope")}), ExitNotFound, "no such file"},
		{"outside", []string{"view"}, with("args", map[string]any{"path": "/etc/passwd"}), ExitOutsideRoot, "outside"},
		{"exists", []string{"mkdir"}, with("args", map[string]any{"path": f.p(".")}), ExitExists, "exists"},
		{"too large", []string{"view"}, with("limits", map[string]any{"view": 2}), ExitTooLarge, "limit"},
		{"upload without content", []string{"upload"}, good, ExitInvalid, UploadFile},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := newJob(t)
			if tc.request != nil {
				j.request(tc.request)
			}
			code, res, stderr := j.run(tc.args...)
			if code != tc.code {
				t.Errorf("exit %d, want %d (%v)", code, tc.code, res)
			}
			msg, _ := res["output"].(string)
			if !strings.HasPrefix(msg, "Error: ") || !strings.Contains(msg, tc.msg) {
				t.Errorf("result %q, want an error mentioning %q", msg, tc.msg)
			}
			if len(res) != 1 {
				t.Errorf("result has fields %v, want only output", res)
			}
			if !strings.Contains(stderr, strings.TrimPrefix(msg, "Error: ")) {
				t.Errorf("stderr %q does not carry the message", stderr)
			}
		})
	}
}
