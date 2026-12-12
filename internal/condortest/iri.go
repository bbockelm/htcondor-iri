//go:build linux || darwin

package condortest

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// IRI runs the htcondor-iri binary the server runs, with the
// environment's configuration, and returns its standard output and
// standard error.
func (e *Env) IRI(ctx context.Context, args ...string) (stdout, stderr string, err error) {
	cmd := exec.CommandContext(ctx, e.bins.iri, args...)
	cmd.Env = e.CondorEnv()
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	return out.String(), errb.String(), err
}

// AppendConfig adds HTCondor configuration lines at the end of the
// environment's configuration, for the daemons and the server alike.
// The server reads them at RestartServer.
func (e *Env) AppendConfig(lines string) error {
	f, err := os.OpenFile(e.ConfigFile, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if !strings.HasSuffix(lines, "\n") {
		lines += "\n"
	}
	_, err = f.WriteString(lines)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// RestartServer restarts htcondor-iri under condor_master and waits until
// the new process serves the API.
func (e *Env) RestartServer(ctx context.Context) error {
	logFile := filepath.Join(e.Dir, "log", "IriLog")
	starts := func() int {
		b, _ := os.ReadFile(logFile)
		return bytes.Count(b, []byte(`msg=listening`))
	}
	before := starts()
	cmd := exec.CommandContext(ctx, "condor_restart", "-daemon", "IRI")
	cmd.Env = e.CondorEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("condor_restart -daemon IRI: %w: %s", err, out)
	}
	return Poll(ctx, 2*time.Minute, 250*time.Millisecond, func(ctx context.Context) (bool, error) {
		if starts() <= before {
			return false, fmt.Errorf("%s has no new start", logFile)
		}
		r, err := e.Client("").Do(ctx, http.MethodGet, "/facility", nil, nil)
		if err != nil {
			return false, err
		}
		return r.Status == http.StatusOK, fmt.Errorf("GET /facility: %d", r.Status)
	})
}
