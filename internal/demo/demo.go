//go:build linux || darwin

// Package demo runs `htcondor-iri demo`: a throwaway personal HTCondor
// Access Point (condor_master with a collector, negotiator, schedd,
// startd and htcondordb), htcondor-iri co-located on it, and an embedded
// OpenID Connect provider with fixed demo users, all on loopback and all
// as the invoking user. One port serves everything: the provider under
// /idp, the API and web interface behind it.
package demo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/demo/idp"
)

// Defaults.
const (
	DefaultPort = 8743
	// WebClientID is the web interface's client at the demo provider.
	WebClientID = "htcondor-iri-web"
	// CLIClientID is the client command-line tools use for the password
	// grant.
	CLIClientID = "htcondor-iri-cli"
	// IssuerPath is where the provider is served.
	IssuerPath = "/idp"
	// readyTimeout bounds the wait for the pool and the server.
	readyTimeout = 3 * time.Minute
)

// DefaultUsers are the demo users when neither -users nor an earlier run
// names them.
var DefaultUsers = []string{"alice", "bob"}

// Options configures Run.
type Options struct {
	// Dir holds the demo's state. Empty: a new temporary directory,
	// removed when the demo stops.
	Dir string
	// Port is the port of the URL. Zero: the port of the last run in
	// Dir, else DefaultPort.
	Port int
	// Listen is an IP address the front end listens on besides
	// loopback, such as 0.0.0.0 in a container. Empty: loopback only.
	Listen string
	// Users are the demo users. Empty: the last run's, else DefaultUsers.
	Users []string
	// Admin is the user who sees every user's activity in the web
	// interface. Empty: the last run's, else the first user.
	Admin string
	// HTCondorDB is the htcondordb binary. Empty: found on PATH or beside
	// Executable.
	HTCondorDB string
	// Executable is the htcondor-iri binary condor_master runs. Empty:
	// this program.
	Executable string
	// Seed submits example jobs and tasks for each user once ready.
	Seed bool
	// Config is HTCondor configuration appended to the demo's own, after
	// every setting the demo makes; files in <dir>/config.d still come
	// after it.
	Config string
	// Out receives progress and the banner.
	Out io.Writer
}

// State is what a run records in <dir>/demo.json; `demo token` and the
// next run read it.
type State struct {
	URL         string   `json:"url"`
	Port        int      `json:"port"`
	Issuer      string   `json:"issuer"`
	Users       []string `json:"users"`
	Admin       string   `json:"admin"`
	CLIClientID string   `json:"cli_client_id"`
}

const stateFile = "demo.json"

// userRE matches a demo user name: also an HTCondor Owner and a directory.
var userRE = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

// reserved names cannot be demo users.
var reserved = []string{"root", "condor", "htcondor-iri", "nobody"}

// Run starts the demo and keeps it running until ctx ends, then stops
// every process it started.
func Run(ctx context.Context, o Options) error {
	if o.Out == nil {
		o.Out = io.Discard
	}
	in, err := Start(ctx, o)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	defer in.Stop()
	if o.Seed {
		if err := seed(ctx, in.client(), in.Info, in.Dir, in.State.Users, o.Out); err != nil {
			fmt.Fprintf(o.Out, "Seeding example activity failed: %v\n", err)
		}
	}
	printBanner(o.Out, bannerInfo{State: in.State, Dir: in.Dir, Temp: in.temp, Password: in.Password, Config: in.ConfigFile, Info: in.Info, Self: in.self})

	select {
	case <-ctx.Done():
		return nil
	case <-in.m.done:
		logTails(o.Out, in.Dir)
		return fmt.Errorf("condor_master exited: %v", in.m.err)
	}
}

// Instance is a running demo, from Start.
type Instance struct {
	// State is what the run recorded in demo.json.
	State State
	// Dir is the demo's state directory.
	Dir string
	// ConfigFile is the HTCondor configuration every daemon reads.
	ConfigFile string
	// Password is the demo users' password at the provider.
	Password string
	// Info is what the running server answered when it became ready.
	Info Info

	provider *idp.IdP
	m        *master
	out      io.Writer
	self     string
	temp     bool
	cleanups []func()
}

// Start starts the demo and returns once the pool and the server answer
// (or ctx ends, or readiness takes longer than three minutes). Stop the
// returned Instance to stop every process it started.
func Start(ctx context.Context, o Options) (in *Instance, err error) {
	if o.Out == nil {
		o.Out = io.Discard
	}
	if os.Geteuid() == 0 {
		return nil, errors.New("the demo runs as an ordinary user, and everything in it runs as that user; do not run it as root")
	}
	in = &Instance{out: o.Out}
	// On failure, undo what was done so far.
	defer func() {
		if err != nil {
			in.Stop()
			in = nil
		}
	}()
	in.temp = o.Dir == ""
	if in.temp {
		if o.Dir, err = os.MkdirTemp("", "htcondor-iri-demo-"); err != nil {
			return in, err
		}
		tmp := o.Dir
		in.cleanups = append(in.cleanups, func() { removeAll(tmp, o.Out) })
	}
	if in.Dir, err = filepath.Abs(o.Dir); err != nil {
		return in, err
	}
	dir := in.Dir
	if err := makeLayout(dir); err != nil {
		return in, err
	}
	unlock, err := lockDir(dir)
	if err != nil {
		return in, err
	}
	in.cleanups = append(in.cleanups, unlock)

	prev, _ := ReadState(dir)
	st, err := settle(o, prev)
	if err != nil {
		return in, err
	}
	in.State = st
	self := o.Executable
	if self == "" {
		if self, err = os.Executable(); err != nil {
			return in, err
		}
	}
	if in.self, err = filepath.Abs(self); err != nil {
		return in, err
	}
	bins, err := findBinaries(in.self, o.HTCondorDB)
	if err != nil {
		return in, err
	}
	cleanStale(dir, o.Out)

	listeners, err := listenFront(o.Listen, st.Port)
	if err != nil {
		return in, err
	}
	if ip := net.ParseIP(o.Listen); ip != nil && !ip.IsLoopback() {
		fmt.Fprintf(o.Out, "Listening on %s port %d besides loopback: whoever reaches it there can log in with the demo password.\n", o.Listen, st.Port)
	}
	in.cleanups = append(in.cleanups, func() {
		for _, l := range listeners {
			_ = l.Close()
		}
	})
	collectorPort, err := freePort()
	if err != nil {
		return in, err
	}
	iriPort, err := freePort()
	if err != nil {
		return in, err
	}

	if in.Password, err = loadOrCreatePassword(filepath.Join(dir, "idp", "password")); err != nil {
		return in, err
	}
	key, err := idp.LoadOrCreateKey(filepath.Join(dir, "idp", "key.json"))
	if err != nil {
		return in, err
	}
	osUser, err := user.Current()
	if err != nil {
		return in, err
	}
	if err := writeUserFiles(dir, st); err != nil {
		return in, err
	}
	if err := ensureSigningKey(filepath.Join(dir, "passwords.d")); err != nil {
		return in, err
	}
	in.ConfigFile = filepath.Join(dir, "condor_config")
	if err := writeConfig(in.ConfigFile, configParams{
		Dir: dir, Bin: bins, OSUser: osUser.Username, CollectorPort: collectorPort, IRIPort: iriPort,
		PublicURL: st.URL, Issuer: st.Issuer, Users: st.Users, Admin: st.Admin, WebClientID: WebClientID,
		Extra: o.Config,
	}); err != nil {
		return in, err
	}
	if _, err := config.LoadFile(in.ConfigFile); err != nil {
		return in, fmt.Errorf("the demo's configuration (%s) is refused: %w", in.ConfigFile, err)
	}
	if err := WriteState(dir, st); err != nil {
		return in, err
	}

	in.provider, err = idp.New(idp.Options{
		Issuer: st.Issuer, Users: st.Users, Password: in.Password, Key: key, Audience: st.URL,
		Clients: []idp.Client{
			{ID: WebClientID, RedirectURIs: []string{st.URL + "/login/callback"}},
			{ID: CLIClientID, Password: true},
		},
	})
	if err != nil {
		return in, err
	}
	backend := &url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(iriPort))}
	front := &http.Server{Handler: frontHandler(in.provider.Handler(), backend, dir), ReadHeaderTimeout: 10 * time.Second}
	for _, l := range listeners {
		go func() { _ = front.Serve(l) }()
	}
	in.cleanups = append(in.cleanups, func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = front.Shutdown(sctx)
	})

	env, dropped := conditionEnv(os.Environ(), in.ConfigFile)
	if len(dropped) > 0 {
		fmt.Fprintf(o.Out, "Ignoring %s from the environment: the demo uses its own configuration.\n", strings.Join(dropped, ", "))
	}
	fmt.Fprintf(o.Out, "Starting a personal HTCondor AP and htcondor-iri in %s\n", dir)
	if in.m, err = startMaster(dir, bins.Master, in.ConfigFile, env); err != nil {
		return in, err
	}

	rctx, cancel := context.WithTimeout(ctx, readyTimeout)
	in.Info, err = waitReady(rctx, in.client(), st.Users[0], in.m)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			logTails(o.Out, dir)
		}
		return in, fmt.Errorf("the demo did not become ready: %w", err)
	}
	return in, nil
}

// Token returns a bearer token for the demo user from the demo's
// provider, as the password grant would.
func (in *Instance) Token(user string) (string, error) { return in.provider.Token(user) }

// Done is closed when condor_master exits.
func (in *Instance) Done() <-chan struct{} { return in.m.done }

// MasterPid is condor_master's process id.
func (in *Instance) MasterPid() int { return in.m.cmd.Process.Pid }

// DaemonPids are the processes condor_master logged starting.
func (in *Instance) DaemonPids() []int { return startedPids(in.Dir) }

// Stop stops condor_master and every daemon it started, then the front
// end; a temporary directory is removed. Stop it once.
func (in *Instance) Stop() {
	if in.m != nil {
		fmt.Fprintln(in.out, "Stopping the demo's HTCondor daemons and htcondor-iri...")
		in.m.stop(in.out)
		fmt.Fprintln(in.out, "Stopped.")
	}
	for i := len(in.cleanups) - 1; i >= 0; i-- {
		in.cleanups[i]()
	}
	in.cleanups = nil
}

func (in *Instance) client() *client {
	return &client{base: in.State.URL, http: &http.Client{Timeout: 30 * time.Second}, token: in.provider.Token}
}

// Alive reports whether pid still exists.
func Alive(pid int) bool { return alive(pid) }

// LogTails writes the end of the logs that explain most failures to
// start.
func (in *Instance) LogTails(w io.Writer) { logTails(w, in.Dir) }

// settle fills the options' blanks from the previous run, else defaults.
func settle(o Options, prev *State) (State, error) {
	st := State{Port: o.Port, Users: o.Users, Admin: o.Admin, CLIClientID: CLIClientID}
	if prev != nil {
		if st.Port == 0 {
			st.Port = prev.Port
		}
		if len(st.Users) == 0 {
			st.Users = prev.Users
		}
		if st.Admin == "" && slices.Contains(st.Users, prev.Admin) {
			st.Admin = prev.Admin
		}
	}
	if st.Port == 0 {
		st.Port = DefaultPort
	}
	if len(st.Users) == 0 {
		st.Users = DefaultUsers
	}
	if st.Admin == "" {
		st.Admin = st.Users[0]
	}
	if st.Port < 1 || st.Port > 65535 {
		return st, fmt.Errorf("-port %d is not a port", st.Port)
	}
	seen := map[string]bool{}
	for _, u := range st.Users {
		if !userRE.MatchString(u) || slices.Contains(reserved, u) {
			return st, fmt.Errorf("-users: %q is not a usable demo user name (lower case letters, digits, _ and -; not %s)", u, strings.Join(reserved, ", "))
		}
		if seen[u] {
			return st, fmt.Errorf("-users: %q is listed twice", u)
		}
		seen[u] = true
	}
	if !seen[st.Admin] {
		return st, fmt.Errorf("-admin: %q is not one of the demo users %s", st.Admin, strings.Join(st.Users, ","))
	}
	st.URL = "http://localhost:" + strconv.Itoa(st.Port)
	st.Issuer = st.URL + IssuerPath
	return st, nil
}

// makeLayout creates the directories under dir. dir itself is private:
// it holds the demo password and the signing keys.
func makeLayout(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	for _, d := range []string{"config.d", "idp", "log", "spool", "execute", "lock", "run", "passwords.d", "tokens.d", "state", "fs/home", "fs/scratch"} {
		mode := os.FileMode(0o755)
		if d == "idp" || d == "passwords.d" || d == "tokens.d" || d == "state" {
			mode = 0o700
		}
		if err := os.MkdirAll(filepath.Join(dir, d), mode); err != nil {
			return err
		}
	}
	return nil
}

// lockDir takes an exclusive lock on dir, so that one demo at a time
// runs there. The kernel drops it when the process dies.
func lockDir(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, "run", "demo.lock"), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another demo is running in %s", dir)
		}
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}

// writeUserFiles writes the provider's mapfile, the project map and each
// user's home directory.
func writeUserFiles(dir string, st State) error {
	var mapfile, projects strings.Builder
	for _, u := range st.Users {
		mapfile.WriteString(idp.MapfileLine(st.Issuer, u))
		fmt.Fprintf(&projects, "* %s %s-project,demo\n", u, u)
		if err := os.MkdirAll(filepath.Join(dir, "fs", "home", u), 0o755); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "idp", "users.map"), []byte(mapfile.String()), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "projects.map"), []byte(projects.String()), 0o644)
}

func loadOrCreatePassword(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err == nil && len(strings.TrimSpace(string(b))) > 0 {
		return strings.TrimSpace(string(b)), nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	pw := idp.NewPassword()
	return pw, os.WriteFile(path, []byte(pw+"\n"), 0o600)
}

// ReadState reads dir's demo.json.
func ReadState(dir string) (*State, error) {
	b, err := os.ReadFile(filepath.Join(dir, stateFile))
	if err != nil {
		return nil, err
	}
	var st State
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("%s: %w", stateFile, err)
	}
	return &st, nil
}

// WriteState writes dir's demo.json.
func WriteState(dir string, st State) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, stateFile), append(b, '\n'), 0o644)
}

// listenFront opens the front end's listeners on port: 127.0.0.1, ::1
// where the host has it (browsers may try localhost's IPv6 address
// first), and extra, an IP address, when it is not empty. An
// unspecified extra (0.0.0.0 or ::) includes loopback.
func listenFront(extra string, port int) ([]net.Listener, error) {
	var ip net.IP
	if extra != "" {
		if ip = net.ParseIP(extra); ip == nil {
			return nil, fmt.Errorf("-listen %q is not an IP address", extra)
		}
	}
	var addrs []string
	switch {
	case ip == nil, ip.IsLoopback():
		addrs = []string{"127.0.0.1"}
	case ip.IsUnspecified():
		addrs = []string{ip.String()}
	default:
		addrs = []string{"127.0.0.1", ip.String()}
	}
	var listeners []net.Listener
	closeAll := func() {
		for _, l := range listeners {
			_ = l.Close()
		}
	}
	for _, a := range addrs {
		ln, err := net.Listen("tcp", net.JoinHostPort(a, strconv.Itoa(port)))
		if err != nil {
			closeAll()
			return nil, fmt.Errorf("port %d on %s: %w (choose another with -port)", port, a, err)
		}
		listeners = append(listeners, ln)
	}
	// :: covers ::1 already.
	if ipv6Any := ip != nil && ip.IsUnspecified() && ip.To4() == nil; !ipv6Any {
		if ln6, err := net.Listen("tcp", net.JoinHostPort("::1", strconv.Itoa(port))); err == nil {
			listeners = append(listeners, ln6)
		}
	}
	return listeners, nil
}

// freePort returns a loopback port nothing listens on now.
func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// frontHandler serves the provider under IssuerPath and passes every
// other request to htcondor-iri at backend, keeping the Host the client
// used, with the web interface's cookies renamed (demoCookies).
func frontHandler(provider http.Handler, backend *url.URL, dir string) http.Handler {
	mux := http.NewServeMux()
	mux.Handle(IssuerPath+"/", http.StripPrefix(IssuerPath, provider))
	mux.Handle("/", &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(backend)
			r.Out.Host = r.In.Host
			cookiesToServer(r.Out)
		},
		ModifyResponse: cookiesToBrowser,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			http.Error(w, fmt.Sprintf("htcondor-iri is not answering (%v); see %s", err, filepath.Join(dir, "log", "IriLog")), http.StatusBadGateway)
		},
	})
	return mux
}

// The web interface's cookies are __Host- cookies, which must be Secure.
// The demo serves plain http on localhost, where WebKit (Safari) neither
// stores nor sends Secure cookies. Between the browser and the server the
// front end renames each __Host-<name> cookie to demoCookiePrefix+<name>
// without Secure, and back on the way in. The server is unchanged: it
// sets and reads __Host- cookies as in any deployment.
const (
	hostCookiePrefix = "__Host-"
	demoCookiePrefix = "iri-demo-"
)

// cookiesToServer renames the browser's demo cookies to the server's
// names, and drops any __Host- cookie the browser sent itself.
func cookiesToServer(r *http.Request) {
	cookies := r.Cookies()
	if len(cookies) == 0 {
		return
	}
	r.Header.Del("Cookie")
	for _, c := range cookies {
		switch {
		case strings.HasPrefix(c.Name, hostCookiePrefix):
			continue
		case strings.HasPrefix(c.Name, demoCookiePrefix):
			c.Name = hostCookiePrefix + strings.TrimPrefix(c.Name, demoCookiePrefix)
		}
		r.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
}

// cookiesToBrowser renames the server's __Host- cookies to demo cookies
// without Secure; their other attributes are kept.
func cookiesToBrowser(resp *http.Response) error {
	set := resp.Header.Values("Set-Cookie")
	if len(set) == 0 {
		return nil
	}
	resp.Header.Del("Set-Cookie")
	for _, line := range set {
		c, err := http.ParseSetCookie(line)
		if err != nil || !strings.HasPrefix(c.Name, hostCookiePrefix) {
			resp.Header.Add("Set-Cookie", line)
			continue
		}
		c.Name = demoCookiePrefix + strings.TrimPrefix(c.Name, hostCookiePrefix)
		c.Secure = false
		c.Raw = ""
		resp.Header.Add("Set-Cookie", c.String())
	}
	return nil
}

// logTails prints the end of the logs that explain most failures to start.
func logTails(w io.Writer, dir string) {
	for _, name := range []string{"IriLog", "MasterLog", "master.out"} {
		path := filepath.Join(dir, "log", name)
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
		if len(lines) > 15 {
			lines = lines[len(lines)-15:]
		}
		fmt.Fprintf(w, "--- %s (last %d lines) ---\n%s\n", path, len(lines), strings.Join(lines, "\n"))
	}
}

// removeAll removes a temporary demo directory, retrying while the last
// daemons let go of it.
func removeAll(dir string, w io.Writer) {
	var err error
	for range 20 {
		if err = os.RemoveAll(dir); err == nil {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	fmt.Fprintf(w, "Could not remove %s: %v\n", dir, err)
}
