// Command iri-compute-driver drives htcondor-iri's compute API on the AP
// test environment, from inside the AP container: it submits, polls,
// updates and cancels jobs as alice, checks the schedd's side with
// condor_q and condor_history, and checks that bob cannot see alice's
// jobs. Each check prints one RESULT {json} line; the exit status is
// non-zero if any check failed.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

var (
	base     = flag.String("base", "http://127.0.0.1:8443", "server root URL")
	aliceTok = flag.String("alice-token", "", "file holding alice's bearer token")
	bobTok   = flag.String("bob-token", "", "file holding bob's bearer token")
	// Tokens the mapfile does not map: the mapping service maps the first
	// to alice and the second to no one.
	calloutTok  = flag.String("callout-token", "", "file holding a token only the mapping service maps (to alice)")
	unmappedTok = flag.String("unmapped-token", "", "file holding a token neither the mapfile nor the mapping service maps")
	// AmSC Keycards from a provider with no project map: the mapping
	// service maps the first to alice and the second to no one.
	keycardTok         = flag.String("keycard-token", "", "file holding a Keycard the mapping service maps (to alice)")
	keycardUnmappedTok = flag.String("keycard-unmapped-token", "", "file holding a Keycard the mapping service does not map")
	workDir            = flag.String("dir", "/home/alice/iri-compute", "alice's working directory for the jobs")
	deadline           = flag.Duration("deadline", 4*time.Minute, "how long a job may take to reach its final state")
)

type caller struct {
	name  string
	token string
}

type response struct {
	status int
	header http.Header
	body   []byte
}

func (r response) json() map[string]any {
	var m map[string]any
	_ = json.Unmarshal(r.body, &m)
	return m
}

func (c caller) do(method, path string, body any, hdr map[string]string) (response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return response{}, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, *base+path, rd)
	if err != nil {
		return response{}, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return response{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return response{status: resp.StatusCode, header: resp.Header, body: b}, err
}

var failed, passed int

func result(test string, ok bool, format string, args ...any) {
	status := "PASS"
	if ok {
		passed++
	} else {
		status = "FAIL"
		failed++
	}
	b, _ := json.Marshal(map[string]string{"test": test, "status": status, "summary": fmt.Sprintf(format, args...)})
	fmt.Println("RESULT " + string(b))
}

func readToken(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	return strings.TrimSpace(string(b))
}

func str(m map[string]any, keys ...string) string {
	var v any = m
	for _, k := range keys {
		mm, ok := v.(map[string]any)
		if !ok {
			return ""
		}
		v = mm[k]
	}
	s, _ := v.(string)
	return s
}

func num(m map[string]any, keys ...string) (float64, bool) {
	var v any = m
	for _, k := range keys {
		mm, ok := v.(map[string]any)
		if !ok {
			return 0, false
		}
		v = mm[k]
	}
	f, ok := v.(float64)
	return f, ok
}

// condorAttr reads one attribute of a job from the queue, else history.
func condorAttr(id, attr string) string {
	for _, tool := range []string{"condor_q", "condor_history"} {
		args := []string{id, "-af", attr}
		if tool == "condor_history" {
			args = append(args, "-limit", "1")
		}
		out, err := exec.Command(tool, args...).Output()
		if s := strings.TrimSpace(string(out)); err == nil && s != "" {
			return s
		}
	}
	return ""
}

// waitFor polls cond once a second for up to a minute.
func waitFor(cond func() bool) bool {
	end := time.Now().Add(time.Minute)
	for {
		if cond() {
			return true
		}
		if time.Now().After(end) {
			return false
		}
		time.Sleep(time.Second)
	}
}

func clusterProc(id string) (string, string) {
	c, p, _ := strings.Cut(id, ".")
	return c, p
}

func queueEmpty(id string) bool {
	out, err := exec.Command("condor_q", "-allusers", id, "-af", "ClusterId").Output()
	return err == nil && strings.TrimSpace(string(out)) == ""
}

func inHistoryDB(id string) bool {
	c, p := clusterProc(id)
	out, err := exec.Command("htcondordb-cli", "-e",
		fmt.Sprintf("SELECT ClusterId FROM history WHERE ClusterId = %s AND ProcId = %s", c, p)).Output()
	return err == nil && strings.Contains(string(out), "(1 row")
}

func shJob(name, script string) map[string]any {
	return map[string]any{
		"name":        name,
		"executable":  "/bin/sh",
		"arguments":   []string{"-c", script},
		"directory":   *workDir,
		"stdout_path": name + ".out",
		"stderr_path": name + ".err",
		"resources":   map[string]any{"node_count": 1, "process_count": 1, "memory": 64 << 20},
		"attributes":  map[string]any{"duration": 600},
	}
}

func main() {
	flag.Parse()
	alice := caller{"alice", readToken(*aliceTok)}
	bob := caller{"bob", readToken(*bobTok)}
	start := time.Now()
	defer func() {
		fmt.Printf("SUMMARY passed=%d failed=%d elapsed=%s\n", passed, failed, time.Since(start).Round(time.Second))
		if failed > 0 || passed == 0 {
			os.Exit(1)
		}
	}()

	r, err := alice.do("GET", "/api/v2/compute/resources", nil, nil)
	var res []map[string]any
	if err == nil {
		err = json.Unmarshal(r.body, &res)
	}
	if err != nil || len(res) != 1 {
		result("resources", false, "%d %v %s", r.status, err, r.body)
		return
	}
	rid := str(res[0], "id")
	result("resources", rid != "", "compute resource %s", rid)
	jobPath := "/api/v2/compute/job/" + rid
	statusPath := func(id string) string { return "/api/v2/compute/status/" + rid + "/" + id }

	submit := func(c caller, spec map[string]any, key string) response {
		var hdr map[string]string
		if key != "" {
			hdr = map[string]string{"Idempotency-Key": key}
		}
		r, err := c.do("POST", jobPath, spec, hdr)
		if err != nil {
			result("submit", false, "%v", err)
		}
		return r
	}
	// waitState polls a job until it reaches a final state or the deadline.
	waitState := func(id string) (map[string]any, time.Duration) {
		t0 := time.Now()
		end := t0.Add(*deadline)
		for {
			r, err := alice.do("GET", statusPath(id), nil, nil)
			if err == nil && r.status == http.StatusOK {
				j := r.json()
				switch str(j, "status", "state") {
				case "completed", "failed", "canceled":
					return j, time.Since(t0)
				}
			}
			if time.Now().After(end) {
				return r.json(), time.Since(t0)
			}
			time.Sleep(time.Second)
		}
	}

	key := fmt.Sprintf("compute-it-%d", time.Now().UnixNano())

	// Submit as alice with a key: a miss, owned by alice, tagged.
	okSpec := shJob("ok", "echo hello from $(id -un)")
	t0 := time.Now()
	r = submit(alice, okSpec, key)
	okID := str(r.json(), "id")
	result("submit-miss", r.status == 200 && okID != "" && r.header.Get("Idempotency-Key-Reply") == "miss",
		"%d id=%s reply=%q in %s", r.status, okID, r.header.Get("Idempotency-Key-Reply"), time.Since(t0).Round(time.Millisecond))
	owner, iri, ikey := condorAttr(okID, "Owner"), condorAttr(okID, "IriJob"), condorAttr(okID, "IdempotencyKey")
	result("owner", owner == "alice" && iri == "true" && ikey == key,
		"Owner=%s IriJob=%s IdempotencyKey=%s", owner, iri, ikey)

	// The same key and body: a hit naming the same job.
	r = submit(alice, okSpec, key)
	result("idempotency-hit", r.status == 200 && str(r.json(), "id") == okID && r.header.Get("Idempotency-Key-Reply") == "hit",
		"%d id=%s reply=%q", r.status, str(r.json(), "id"), r.header.Get("Idempotency-Key-Reply"))

	// The same key, another body: 422.
	other := shJob("ok", "echo something else")
	r = submit(alice, other, key)
	result("idempotency-422", r.status == 422, "%d %s", r.status, bytes.TrimSpace(r.body))

	// bob's identical key is his own: a miss, a different job.
	bobSpec := shJob("bob", "true")
	bobSpec["directory"] = "/home/bob"
	bobSpec["stdout_path"] = "/home/bob/iri-bob.out"
	bobSpec["stderr_path"] = "/home/bob/iri-bob.err"
	r = submit(bob, bobSpec, key)
	bobID := str(r.json(), "id")
	result("idempotency-other-user", r.status == 200 && bobID != okID && r.header.Get("Idempotency-Key-Reply") == "miss",
		"%d id=%s reply=%q owner=%s", r.status, bobID, r.header.Get("Idempotency-Key-Reply"), condorAttr(bobID, "Owner"))

	// bob cannot see, list or cancel alice's job.
	rg, _ := bob.do("GET", statusPath(okID), nil, nil)
	rc, _ := bob.do("DELETE", "/api/v2/compute/cancel/"+rid+"/"+okID, nil, nil)
	rl, _ := bob.do("POST", "/api/v2/compute/status/"+rid+"?historical=true", map[string]any{}, nil)
	var bobList []map[string]any
	_ = json.Unmarshal(rl.body, &bobList)
	sawAlice := slices.ContainsFunc(bobList, func(j map[string]any) bool { return str(j, "id") == okID })
	sawOwn := slices.ContainsFunc(bobList, func(j map[string]any) bool { return str(j, "id") == bobID })
	result("foreign-404", rg.status == 404 && rc.status == 404 && rl.status == 200 && !sawAlice && sawOwn,
		"get=%d cancel=%d list=%d (%d jobs, alice's listed=%v, bob's own just-submitted job listed=%v)",
		rg.status, rc.status, rl.status, len(bobList), sawAlice, sawOwn)

	// A token only the mapping service maps acts as alice: it sees her job.
	// One neither maps is refused.
	if *calloutTok != "" {
		viaService := caller{"alice via the mapping service", readToken(*calloutTok)}
		rv, err := viaService.do("GET", statusPath(okID), nil, nil)
		result("mapping-service", err == nil && rv.status == 200 && str(rv.json(), "id") == okID,
			"GET alice's job %s with a token the mapping service maps: %d %v", okID, rv.status, err)
	}
	if *unmappedTok != "" {
		nobody := caller{"unmapped", readToken(*unmappedTok)}
		ru, err := nobody.do("GET", statusPath(okID), nil, nil)
		result("mapping-service-unmapped", err == nil && ru.status == 401,
			"GET alice's job with a token neither the mapfile nor the mapping service maps: %d %v", ru.status, err)
	}

	if *keycardTok != "" {
		kc := caller{"alice's Keycard via the mapping service", readToken(*keycardTok)}
		rv, err := kc.do("GET", statusPath(okID), nil, nil)
		result("mapping-service-keycard", err == nil && rv.status == 200 && str(rv.json(), "id") == okID,
			"GET alice's job %s with a Keycard the mapping service maps: %d %v", okID, rv.status, err)
	}
	if *keycardUnmappedTok != "" {
		kc := caller{"unmapped Keycard", readToken(*keycardUnmappedTok)}
		ru, err := kc.do("GET", statusPath(okID), nil, nil)
		result("mapping-service-keycard-unmapped", err == nil && ru.status == 401,
			"GET alice's job with a Keycard the mapping service does not map: %d %v", ru.status, err)
	}

	// A failing job and a long one.
	r = submit(alice, shJob("fail", "echo failing >&2; exit 3"), "")
	failID := str(r.json(), "id")
	result("submit-fail-job", r.status == 200 && failID != "", "%d id=%s", r.status, failID)
	r = submit(alice, shJob("long", "sleep 600"), "")
	longID := str(r.json(), "id")
	result("submit-long-job", r.status == 200 && longID != "", "%d id=%s", r.status, longID)

	// A job that cannot match (a petabyte of memory) stays queued: update it.
	stuck := shJob("stuck", "true")
	stuck["resources"] = map[string]any{"node_count": 1, "process_count": 1, "memory": 1 << 50}
	r = submit(alice, stuck, "")
	stuckID := str(r.json(), "id")
	state := str(r.json(), "status", "state")
	result("submit-queued-job", r.status == 200 && state == "queued", "%d id=%s state=%s", r.status, stuckID, state)
	upd := shJob("stuck", "true")
	upd["resources"] = map[string]any{"node_count": 1, "process_count": 1, "memory": 1 << 40}
	r, _ = alice.do("PUT", jobPath+"/"+stuckID, upd, nil)
	reqMem := condorAttr(stuckID, "RequestMemory")
	result("update-memory", r.status == 200 && reqMem == fmt.Sprint((1<<40)>>20), "%d RequestMemory=%s", r.status, reqMem)
	bad := shJob("stuck", "false")
	bad["resources"] = upd["resources"]
	r, _ = alice.do("PUT", jobPath+"/"+stuckID, bad, nil)
	result("update-unchangeable-501", r.status == 501, "%d %s", r.status, bytes.TrimSpace(r.body))
	r, _ = bob.do("PUT", jobPath+"/"+stuckID, upd, nil)
	result("update-foreign-404", r.status == 404, "%d", r.status)

	// Cancel the long job once it runs (or while queued).
	r, _ = alice.do("DELETE", "/api/v2/compute/cancel/"+rid+"/"+longID, nil, nil)
	result("cancel", r.status == 204, "%d %s", r.status, bytes.TrimSpace(r.body))
	r, _ = alice.do("DELETE", "/api/v2/compute/cancel/"+rid+"/"+stuckID, nil, nil)
	result("cancel-queued", r.status == 204, "%d", r.status)

	j, took := waitState(okID)
	ec, _ := num(j, "status", "exit_code")
	result("completed", str(j, "status", "state") == "completed" && ec == 0, "state=%s exit_code=%v after %s",
		str(j, "status", "state"), ec, took.Round(time.Second))
	out, err := os.ReadFile(*workDir + "/ok.out")
	result("output", err == nil && strings.TrimSpace(string(out)) == "hello from alice", "%q %v", bytes.TrimSpace(out), err)

	j, took = waitState(failID)
	ec, _ = num(j, "status", "exit_code")
	result("failed", str(j, "status", "state") == "failed" && ec == 3, "state=%s exit_code=%v after %s",
		str(j, "status", "state"), ec, took.Round(time.Second))

	j, took = waitState(longID)
	result("canceled", str(j, "status", "state") == "canceled", "state=%s message=%q after %s",
		str(j, "status", "state"), str(j, "status", "message"), took.Round(time.Second))
	r, _ = alice.do("DELETE", "/api/v2/compute/cancel/"+rid+"/"+okID, nil, nil)
	result("cancel-finished", r.status == 204, "%d", r.status)

	// historical=false still returns a just-finished job.
	r, _ = alice.do("GET", statusPath(okID)+"?historical=false", nil, nil)
	result("recent-get", r.status == 200 && str(r.json(), "status", "state") == "completed", "%d %s", r.status, str(r.json(), "status", "state"))
	r, _ = alice.do("POST", "/api/v2/compute/status/"+rid+"?historical=false", map[string]any{}, nil)
	var list []map[string]any
	_ = json.Unmarshal(r.body, &list)
	var ids []string
	for _, j := range list {
		ids = append(ids, str(j, "id"))
	}
	want := []string{okID, failID, longID, stuckID}
	all := true
	for _, id := range want {
		all = all && slices.Contains(ids, id)
	}
	result("recent-list", r.status == 200 && all && !slices.Contains(ids, bobID), "%d listed %v, want %v", r.status, ids, want)

	// A replay after the job left the queue and reached htcondordb's
	// history is still a hit: the guard finds the key there.
	gone, inDB := waitFor(func() bool { return queueEmpty(okID) }), false
	if gone {
		inDB = waitFor(func() bool { return inHistoryDB(okID) })
	}
	r = submit(alice, okSpec, key)
	result("idempotency-hit-history", gone && inDB && r.status == 200 && str(r.json(), "id") == okID && r.header.Get("Idempotency-Key-Reply") == "hit",
		"left queue=%v in htcondordb history=%v; %d id=%s reply=%q", gone, inDB, r.status, str(r.json(), "id"), r.header.Get("Idempotency-Key-Reply"))
	r, _ = alice.do("GET", statusPath(okID), nil, nil)
	result("get-from-history", r.status == 200 && str(r.json(), "status", "state") == "completed", "%d %s", r.status, str(r.json(), "status", "state"))

	// A notebook-style script the submit language cannot carry: a bare
	// executable name, a newline, $(...), and both quote kinds.
	nb := shJob("notebook", "")
	nb["executable"] = "bash"
	nb["arguments"] = []string{"-lc", "x=\"it's \\\"quoted\\\"\"\necho \"$(echo sub) $x\" > notebook.txt"}
	r = submit(alice, nb, "")
	nbID := str(r.json(), "id")
	j, took = waitState(nbID)
	got, err := os.ReadFile(*workDir + "/notebook.txt")
	result("notebook-script", r.status == 200 && str(j, "status", "state") == "completed" && err == nil &&
		strings.TrimSpace(string(got)) == `sub it's "quoted"`,
		"%d id=%s state=%s after %s; notebook.txt=%q %v", r.status, nbID, str(j, "status", "state"), took.Round(time.Second), bytes.TrimSpace(got), err)

	// Strings with backslashes and quotes in arguments, environment and
	// name; pre_launch and post_launch; a directory with non-ASCII.
	trickyArg := `back\slash "q" $HOME 'it' \"`
	envA, envB := `a\b"c\`, "tab\there"
	name := `n\a"me`
	dir := *workDir + "/café"
	tr := shJob("tricky", "")
	tr["directory"] = dir
	tr["arguments"] = []string{"-c", `printf '%s|%s|%s\n' "$1" "$A" "$B" >> tricky.txt`, "sh", trickyArg}
	tr["environment"] = map[string]string{"A": envA, "B": envB}
	tr["name"] = name
	tr["pre_launch"] = "echo pre > tricky.txt"
	tr["post_launch"] = "echo post >> tricky.txt"
	r = submit(alice, tr, "")
	trID := str(r.json(), "id")
	j, took = waitState(trID)
	got, err = os.ReadFile(dir + "/tricky.txt")
	wantOut := "pre\n" + trickyArg + "|" + envA + "|" + envB + "\npost\n"
	batch := condorAttr(trID, "JobBatchName")
	result("tricky-strings", r.status == 200 && str(j, "status", "state") == "completed" && err == nil && string(got) == wantOut && batch == name,
		"%d id=%s state=%s after %s; tricky.txt=%q (want %q) %v; JobBatchName=%s", r.status, trID, str(j, "status", "state"),
		took.Round(time.Second), got, wantOut, err, batch)

	r, _ = alice.do("GET", statusPath("99999.0"), nil, nil)
	result("unknown-404", r.status == 404, "%d", r.status)
}
