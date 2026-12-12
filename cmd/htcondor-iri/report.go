package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/user"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	htcconfig "github.com/htcondor/golang-htcondor/config"

	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/daemoncmd"
)

// reportTimeout bounds reporting one change to the server.
const reportTimeout = 10 * time.Second

// reportEvent sends e to the running server (found through its address
// file, IRI_ADDRESS_FILE), which records it in its audit journal. It is
// replaced in tests.
var reportEvent = func(cfg *config.Config, e daemoncmd.Event) error {
	hc, ok := cfg.Params().(*htcconfig.Config)
	if !ok || hc == nil {
		return errors.New("no HTCondor configuration")
	}
	path := htcondor.AddressFilePath(hc, Subsys)
	if path == "" {
		return errors.New("neither IRI_ADDRESS_FILE nor LOG is set")
	}
	addr, err := htcondor.ReadAddressFile(path)
	if err != nil {
		return fmt.Errorf("the server is not running here (%w)", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), reportTimeout)
	defer cancel()
	sec, err := htcondor.GetSecurityConfigOrDefault(ctx, hc, daemoncmd.RecordEvent, "CLIENT", addr)
	if err != nil {
		return err
	}
	if u, err := user.Current(); err == nil {
		e.ClaimedUser = u.Username
	}
	return daemoncmd.Send(ctx, addr, sec, e)
}

// report sends e to the running server, and says on w when it cannot:
// the change stands either way.
func report(w io.Writer, cfg *config.Config, e daemoncmd.Event) {
	if e.Outcome == "" {
		e.Outcome = audit.OutcomeSuccess
	}
	quietLibraries()
	if err := reportEvent(cfg, e); err != nil {
		fmt.Fprintf(w, "htcondor-iri: not recorded in the server's audit journal: %v\n", err)
	}
}
