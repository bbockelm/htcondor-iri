//go:build linux || darwin

// Package condortest runs a package's tests against a personal HTCondor
// Access Point and htcondor-iri, all as the invoking user and without
// Docker: the environment of `htcondor-iri demo` (condor_master with a
// collector, negotiator, schedd, startd, htcondordb in ScheddSync mode and
// the server, co-located, behind the demo's OIDC provider), started once
// per test binary from TestMain.
//
//	func TestMain(m *testing.M) {
//		os.Exit(condortest.Run(m, condortest.Options{Config: "IRI_FOO = bar\n"}))
//	}
//
//	func TestSomething(t *testing.T) {
//		env := condortest.Get(t)
//		resp, err := env.Client("alice").Do(ctx, "GET", "/account/whoami", nil, nil)
//		...
//	}
//
// The environment needs HTCondor's sbin and bin directories on PATH and an
// htcondordb binary (IRI_TEST_HTCONDORDB, else htcondordb on PATH). The
// htcondor-iri binary is IRI_TEST_BINARY, else built from this module.
// When something is missing every test of the package is skipped, saying
// why, unless IRI_REQUIRE_CONDOR=1, which makes it a failure. With
// IRI_REQUIRE_CONDOR=1 a package in which no test used the environment
// also fails.
//
// Each user is mapped by the demo's mapfile to the HTCondor Owner of the
// same name; every process still runs as the invoking OS user.
package condortest

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/internal/demo"
)

// Environment variables.
const (
	// EnvRequire, set to 1, turns a missing HTCondor, htcondordb or
	// required program into a failure, and fails a package whose tests
	// never used the environment.
	EnvRequire = "IRI_REQUIRE_CONDOR"
	// EnvBinary names the htcondor-iri binary to run.
	EnvBinary = "IRI_TEST_BINARY"
	// EnvHTCondorDB names the htcondordb binary.
	EnvHTCondorDB = "IRI_TEST_HTCONDORDB"
	// EnvKeep, set to 1, keeps the environment's directory after the run.
	EnvKeep = "IRI_TEST_KEEP"
	// EnvLogDir names a directory the environment's HTCondor and server
	// logs are copied into (a subdirectory per package) when the run
	// ends.
	EnvLogDir = "IRI_TEST_LOG_DIR"
)

// baseConfig comes before Options.Config. API jobs request a GiB of disk
// by default; each slot offers half of DISK whatever the host has free.
const baseConfig = `DISK = 16777216
`

// Options configures the environment of one test binary.
type Options struct {
	// Users are the demo users (default alice and bob).
	Users []string
	// Config is HTCondor configuration added after the demo's own, for
	// the daemons and the server alike.
	Config string
	// Require names programs, besides HTCondor's, that must be on PATH.
	Require []string
	// Setup runs once the requirements are met and before the daemons
	// start. It can start helpers (token issuers, services) and add
	// configuration that names them; their cleanups run after the
	// daemons stop.
	Setup func(s *Setup) error
}

// Setup is what Options.Setup can use and change.
type Setup struct {
	// URL is the environment's public URL (the API is under /api/v2), the
	// audience of every token the server accepts.
	URL string
	// Dir is a scratch directory for the helpers, removed at the end.
	Dir string

	config   strings.Builder
	cleanups []func()
}

// AddConfig appends HTCondor configuration lines.
func (s *Setup) AddConfig(format string, args ...any) {
	fmt.Fprintf(&s.config, format, args...)
	if !strings.HasSuffix(s.config.String(), "\n") {
		s.config.WriteString("\n")
	}
}

// Cleanup registers f to run after the daemons have stopped (last
// registered, first run).
func (s *Setup) Cleanup(f func()) { s.cleanups = append(s.cleanups, f) }

var (
	pkgEnv     *Env
	skipReason string
	used       atomic.Int64
)

// Get returns the package's environment. It skips t when the environment
// could not be started for want of HTCondor, htcondordb or a required
// program (Run has failed the package instead under IRI_REQUIRE_CONDOR=1),
// and with -short. If t fails, the end of the server's and the schedd's
// logs is added to its output.
func Get(t testing.TB) *Env {
	t.Helper()
	if pkgEnv == nil {
		if skipReason == "" {
			t.Fatal("condortest.Get: the package's TestMain does not call condortest.Run")
		}
		t.Skip(skipReason)
	}
	used.Add(1)
	t.Cleanup(func() {
		if t.Failed() {
			var b bytes.Buffer
			pkgEnv.writeLogTails(&b, 40)
			t.Logf("environment logs (%s):\n%s", pkgEnv.Dir, b.String())
		}
	})
	return pkgEnv
}

// Run starts the environment, runs the tests, stops the environment and
// returns the exit code for os.Exit. The code is non-zero when a test
// failed, when the environment could not start or left a process
// running, and, under IRI_REQUIRE_CONDOR=1, when something it needs is
// missing or no test used it.
func Run(m *testing.M, o Options) int {
	if !flag.Parsed() {
		flag.Parse()
	}
	require := os.Getenv(EnvRequire) == "1"
	// The HTCondor client libraries log every connection at Info.
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))
	if testing.Short() {
		skipReason = "-short: the HTCondor environment is not started"
		return m.Run()
	}
	bins, missing := findBinaries(o.Require)
	if missing != "" {
		if require {
			fmt.Fprintf(os.Stderr, "condortest: %s=1 and %s\n", EnvRequire, missing)
			return 1
		}
		skipReason = "no HTCondor environment: " + missing + " (" + EnvRequire + "=1 makes this a failure)"
		fmt.Fprintf(os.Stderr, "condortest: SKIPPING every test that needs HTCondor: %s\n", missing)
		return m.Run()
	}

	t0 := time.Now()
	env, err := start(o, bins)
	if err != nil {
		fmt.Fprintf(os.Stderr, "condortest: the environment did not start: %v\n", err)
		if env != nil {
			env.writeLogTails(os.Stderr, 60)
			env.stop()
		}
		return 1
	}
	fmt.Fprintf(os.Stderr, "condortest: environment ready in %s at %s (%s)\n", time.Since(t0).Round(100*time.Millisecond), env.URL, env.Dir)
	pkgEnv = env
	code := m.Run()
	if require && used.Load() == 0 && code == 0 {
		fmt.Fprintf(os.Stderr, "condortest: %s=1 and no test used the environment\n", EnvRequire)
		code = 1
	}
	if stray := env.stop(); len(stray) > 0 {
		fmt.Fprintf(os.Stderr, "condortest: processes still running after the environment stopped: %v\n", stray)
		code = 1
	}
	return code
}

// binaries are what the environment runs.
type binaries struct {
	iri, htcondordb string
	built           string // a directory to remove: iri was built into it
}

// findBinaries locates the programs, building htcondor-iri if
// IRI_TEST_BINARY does not name one. missing says what is not there.
func findBinaries(require []string) (b binaries, missing string) {
	var absent []string
	for _, p := range append([]string{"condor_master", "condor_submit"}, require...) {
		if _, err := exec.LookPath(p); err != nil {
			absent = append(absent, p)
		}
	}
	if len(absent) > 0 {
		return b, strings.Join(absent, ", ") + " not on PATH (HTCondor's sbin and bin directories go on PATH)"
	}
	b.htcondordb = os.Getenv(EnvHTCondorDB)
	if b.htcondordb == "" {
		p, err := exec.LookPath("htcondordb")
		if err != nil {
			return b, "htcondordb is not on PATH and " + EnvHTCondorDB + " is not set"
		}
		b.htcondordb = p
	}
	if st, err := os.Stat(b.htcondordb); err != nil || st.Mode().Perm()&0o111 == 0 {
		return b, fmt.Sprintf("htcondordb %s is not an executable file", b.htcondordb)
	}
	b.iri = os.Getenv(EnvBinary)
	if b.iri != "" {
		return b, ""
	}
	dir, err := os.MkdirTemp("", "condortest-bin-")
	if err != nil {
		return b, err.Error()
	}
	b.built = dir
	b.iri = filepath.Join(dir, "htcondor-iri")
	root, err := moduleRoot()
	if err != nil {
		return b, fmt.Sprintf("%s is not set and the module root is unknown (%v)", EnvBinary, err)
	}
	cmd := exec.Command("go", "build", "-o", b.iri, "./cmd/htcondor-iri")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		// A build failure is the code's, not a missing tool's.
		fmt.Fprintf(os.Stderr, "condortest: building htcondor-iri: %v\n%s", err, out)
		os.Exit(1)
	}
	return b, ""
}

func moduleRoot() (string, error) {
	out, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		return "", err
	}
	mod := strings.TrimSpace(string(out))
	if mod == "" || mod == os.DevNull {
		return "", errors.New("not inside the module")
	}
	return filepath.Dir(mod), nil
}

// Env is a running environment.
type Env struct {
	// URL is the public URL: the API is under URL+"/api/v2", the demo's
	// OIDC provider under URL+"/idp".
	URL string
	// Dir is the environment's directory: condor_config, log/, spool/,
	// fs/home/<user>, fs/scratch.
	Dir string
	// ConfigFile is the HTCondor configuration the daemons read.
	ConfigFile string
	// ComputeID is the compute resource's id.
	ComputeID string
	// Filesystems maps each filesystem resource's name (home, scratch) to
	// its id.
	Filesystems map[string]string
	// Users are the demo users.
	Users []string
	// Binary is the htcondor-iri binary the environment runs, for tests
	// that run its commands or another server.
	Binary string

	in       *demo.Instance
	setup    *Setup
	bins     binaries
	keep     bool
	connOnce sync.Once
	conn     *condor.Conn
	connErr  error
}

func start(o Options, bins binaries) (*Env, error) {
	keep := os.Getenv(EnvKeep) == "1"
	dir, err := os.MkdirTemp("", "condortest-")
	if err != nil {
		return nil, err
	}
	env := &Env{Dir: filepath.Join(dir, "ap"), bins: bins, keep: keep}
	port, err := freePort()
	if err != nil {
		return env, err
	}
	env.URL = "http://localhost:" + strconv.Itoa(port)
	env.setup = &Setup{URL: env.URL, Dir: filepath.Join(dir, "helpers")}
	if err := os.MkdirAll(env.setup.Dir, 0o700); err != nil {
		return env, err
	}
	if o.Setup != nil {
		if err := o.Setup(env.setup); err != nil {
			return env, fmt.Errorf("setup: %w", err)
		}
	}
	users := o.Users
	if len(users) == 0 {
		users = []string{"alice", "bob"}
	}
	out := io.Discard
	if testing.Verbose() {
		out = prefixWriter{w: os.Stderr, prefix: "condortest: "}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	env.in, err = demo.Start(ctx, demo.Options{
		Dir: env.Dir, Port: port, Users: users, HTCondorDB: bins.htcondordb, Executable: bins.iri,
		Config: baseConfig + o.Config + env.setup.config.String(), Out: out,
	})
	if err != nil {
		return env, err
	}
	env.ConfigFile = env.in.ConfigFile
	env.ComputeID = env.in.Info.ComputeID
	env.Filesystems = env.in.Info.Filesystems
	env.Users = env.in.State.Users
	env.Binary = bins.iri
	return env, nil
}

// stop stops everything and returns the pids still alive afterwards.
func (e *Env) stop() []int {
	var stray []int
	e.copyLogs()
	if e.in != nil {
		pids := append(e.in.DaemonPids(), e.in.MasterPid())
		e.in.Stop()
		for _, pid := range pids {
			if demo.Alive(pid) {
				stray = append(stray, pid)
			}
		}
	}
	if e.setup != nil {
		for i := len(e.setup.cleanups) - 1; i >= 0; i-- {
			e.setup.cleanups[i]()
		}
	}
	if e.bins.built != "" {
		_ = os.RemoveAll(e.bins.built)
	}
	root := filepath.Dir(e.Dir)
	if e.keep {
		fmt.Fprintf(os.Stderr, "condortest: %s=1: kept %s\n", EnvKeep, root)
	} else {
		_ = os.RemoveAll(root)
	}
	return stray
}

// copyLogs copies the log directory to IRI_TEST_LOG_DIR/<package>.
func (e *Env) copyLogs() {
	dest := os.Getenv(EnvLogDir)
	if dest == "" {
		return
	}
	wd, _ := os.Getwd()
	dest = filepath.Join(dest, filepath.Base(wd))
	if err := os.MkdirAll(dest, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "condortest: %v\n", err)
		return
	}
	src := filepath.Join(e.Dir, "log")
	entries, err := os.ReadDir(src)
	if err != nil {
		return
	}
	for _, de := range entries {
		if !de.Type().IsRegular() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(src, de.Name()))
		if err == nil {
			_ = os.WriteFile(filepath.Join(dest, de.Name()), b, 0o644)
		}
	}
}

// writeLogTails writes the last n lines of the logs that explain most
// failures.
func (e *Env) writeLogTails(w io.Writer, n int) {
	for _, name := range []string{"IriLog", "SchedLog", "HtcondordbLog", "MasterLog"} {
		path := filepath.Join(e.Dir, "log", name)
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
		if len(lines) > n {
			lines = lines[len(lines)-n:]
		}
		fmt.Fprintf(w, "--- %s (last %d lines) ---\n%s\n", path, len(lines), strings.Join(lines, "\n"))
	}
}

// Home is user's home directory: the home filesystem resource's
// directory for that user.
func (e *Env) Home(user string) string { return filepath.Join(e.Dir, "fs", "home", user) }

// Token returns a bearer token for a demo user from the demo's provider.
func (e *Env) Token(t testing.TB, user string) string {
	t.Helper()
	tok, err := e.in.Token(user)
	if err != nil {
		t.Fatalf("token for %s: %v", user, err)
	}
	return tok
}

// CondorEnv is the environment for HTCondor command-line tools run
// against the environment's pool.
func (e *Env) CondorEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if name == "CONDOR_CONFIG" || strings.HasPrefix(strings.ToUpper(name), "_CONDOR_") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "CONDOR_CONFIG="+e.ConfigFile)
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// prefixWriter prefixes each write.
type prefixWriter struct {
	w      io.Writer
	prefix string
}

func (p prefixWriter) Write(b []byte) (int, error) {
	s := strings.TrimRight(string(b), "\n")
	for line := range strings.SplitSeq(s, "\n") {
		if _, err := fmt.Fprintln(p.w, p.prefix+line); err != nil {
			return 0, err
		}
	}
	return len(b), nil
}
