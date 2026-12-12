//go:build linux || darwin

package demo

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Shutdown timing.
const (
	// gracefulWait is how long the master has, after SIGTERM, to stop its
	// daemons (SHUTDOWN_GRACEFUL_TIMEOUT plus SHUTDOWN_FAST_TIMEOUT, with
	// room to spare).
	gracefulWait = 45 * time.Second
	// fastWait is how long it has after SIGQUIT.
	fastWait = 20 * time.Second
)

// ourPrograms are the names a process the demo started has in its
// command line: a stale pid is signalled only when it still runs one.
var ourPrograms = []string{"condor_", "htcondordb", "htcondor-iri"}

// master is a running condor_master.
type master struct {
	cmd  *exec.Cmd
	dir  string
	done chan struct{} // closed when it has exited
	err  error         // its exit status, after done
}

// startMaster starts condor_master in the foreground, in a process group
// of its own (so a terminal's signals reach the demo only), with the
// demo's configuration and nothing else from the environment's HTCondor
// settings. Its pid goes in run/master.pid.
func startMaster(dir, path, configFile string, env []string) (*master, error) {
	out, err := os.OpenFile(filepath.Join(dir, "log", "master.out"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	defer func() { _ = out.Close() }()
	cmd := exec.Command(path, "-f")
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = masterProcAttr()
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting condor_master: %w", err)
	}
	m := &master{cmd: cmd, dir: dir, done: make(chan struct{})}
	if err := os.WriteFile(pidFile(dir), []byte(strconv.Itoa(cmd.Process.Pid)+"\n"), 0o644); err != nil {
		_ = cmd.Process.Kill()
	}
	go func() {
		m.err = cmd.Wait()
		close(m.done)
	}()
	return m, nil
}

func pidFile(dir string) string { return filepath.Join(dir, "run", "master.pid") }

// conditionEnv is the environment for the demo's HTCondor processes:
// the caller's, without CONDOR_CONFIG and _CONDOR_* settings (it returns
// the names it dropped), with CONDOR_CONFIG naming configFile.
func conditionEnv(environ []string, configFile string) (env, dropped []string) {
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if name == "CONDOR_CONFIG" || strings.HasPrefix(strings.ToUpper(name), "_CONDOR_") {
			dropped = append(dropped, name)
			continue
		}
		env = append(env, kv)
	}
	return append(env, "CONDOR_CONFIG="+configFile), dropped
}

// stop shuts the master and its daemons down: SIGTERM, then SIGQUIT, then
// SIGKILL to the master and to every daemon it started that still runs.
func (m *master) stop(log io.Writer) {
	daemonPids := startedPids(m.dir)
	steps := []struct {
		sig  syscall.Signal
		wait time.Duration
	}{{syscall.SIGTERM, gracefulWait}, {syscall.SIGQUIT, fastWait}}
	for _, s := range steps {
		_ = m.cmd.Process.Signal(s.sig)
		select {
		case <-m.done:
		case <-time.After(s.wait):
			fmt.Fprintf(log, "condor_master did not exit %s after %s\n", s.wait, s.sig)
			continue
		}
		break
	}
	select {
	case <-m.done:
	default:
		_ = m.cmd.Process.Kill()
		<-m.done
	}
	// The master's own group holds what it forked without a group of its
	// own, such as condor_procd.
	_ = syscall.Kill(-m.cmd.Process.Pid, syscall.SIGKILL)
	killAll(append(daemonPids, startedPids(m.dir)...), log)
	_ = os.Remove(pidFile(m.dir))
}

// cleanStale stops what an earlier demo in dir left running when it was
// killed: its condor_master (which stops its daemons), then any daemon
// that master started and that outlived it.
func cleanStale(dir string, log io.Writer) {
	pids := startedPids(dir)
	if b, err := os.ReadFile(pidFile(dir)); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && runsOurs(pid) {
			fmt.Fprintf(log, "Stopping condor_master (pid %d) left by an earlier demo in %s\n", pid, dir)
			for _, s := range []struct {
				sig  syscall.Signal
				wait time.Duration
			}{{syscall.SIGTERM, gracefulWait}, {syscall.SIGQUIT, fastWait}, {syscall.SIGKILL, 5 * time.Second}} {
				_ = syscall.Kill(pid, s.sig)
				if waitGone(pid, s.wait) {
					break
				}
			}
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
	}
	killAll(pids, log)
	_ = os.Remove(pidFile(dir))
}

// killAll sends SIGKILL to each pid that still runs one of the demo's
// programs, and waits for it to go.
func killAll(pids []int, log io.Writer) {
	for _, pid := range pids {
		if !runsOurs(pid) {
			continue
		}
		fmt.Fprintf(log, "Killing leftover process %d\n", pid)
		_ = syscall.Kill(pid, syscall.SIGKILL)
		waitGone(pid, 5*time.Second)
	}
}

// startedPids returns the pids the current (or last) master in dir logged
// starting its daemons with: the lines after its last start-up banner in
// MasterLog that say "pid and pgroup = N".
func startedPids(dir string) []int {
	f, err := os.Open(filepath.Join(dir, "log", "MasterLog"))
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	var pids []int
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if strings.Contains(line, "(CONDOR_MASTER) STARTING UP") {
			pids = pids[:0]
			continue
		}
		_, rest, ok := strings.Cut(line, "pid and pgroup = ")
		if !ok {
			continue
		}
		rest = strings.TrimRight(strings.TrimSpace(rest), ".")
		if pid, err := strconv.Atoi(rest); err == nil && pid > 1 {
			pids = append(pids, pid)
		}
	}
	return pids
}

// alive reports whether pid exists (a zombie counts until reaped).
func alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// runsOurs reports whether pid is alive and runs one of ourPrograms.
func runsOurs(pid int) bool {
	if pid <= 1 || !alive(pid) {
		return false
	}
	out, err := exec.Command("ps", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return false
	}
	cmd := string(out)
	for _, p := range ourPrograms {
		if strings.Contains(cmd, p) {
			return true
		}
	}
	return false
}

// waitGone polls until pid has exited or d has passed.
func waitGone(pid int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if !alive(pid) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
}
