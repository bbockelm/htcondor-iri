package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/htcondor/cedar/security"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	htcconfig "github.com/htcondor/golang-htcondor/config"

	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/daemoncmd"
	"github.com/bbockelm/htcondor-iri/internal/iriaudit"
	"github.com/bbockelm/htcondor-iri/internal/websessions"
)

// webRevoker is the running web interface, nil when it is off.
func (s *server) webRevoker() websessions.Revoker {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.backends.web == nil {
		return nil
	}
	return s.backends.web
}

// webSessionsAudit records each revoke request, done or refused, in the
// daemon's audit journal as app.iri.web.sessions.revoke: Actor is the
// administrator, Subject the user whose sessions ended.
func webSessionsAudit(record func(context.Context, audit.AppEvent)) func(websessions.Event) {
	return func(ev websessions.Event) {
		if record == nil {
			return
		}
		e := audit.AppEvent{
			Time: ev.Time, Type: iriaudit.WebSessions, Actor: ev.Actor, Peer: ev.Peer, Subject: ev.User,
			Outcome: audit.OutcomeSuccess, Details: map[string]any{"Sessions": ev.Sessions},
		}
		if ev.Err != "" {
			e.Outcome, e.Reason, e.Error = audit.OutcomeDenied, "refused", ev.Err
		}
		record(context.Background(), e)
	}
}

const webUsage = `usage: htcondor-iri web sessions revoke -user NAME [-config FILE] [-address SINFUL]

End every web interface session of local account NAME in the running
server, and with them the session tokens minted for it. Needs
ADMINISTRATOR authorization on the server's command port; the request is
recorded in the server's audit journal.

`

func runWeb(args []string, stdout, stderr io.Writer) int {
	if len(args) < 2 || args[0] != "sessions" || args[1] != "revoke" {
		fmt.Fprint(stderr, webUsage)
		return 2
	}
	fs := flag.NewFlagSet("web sessions revoke", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, webUsage); fs.PrintDefaults() }
	file := fs.String("config", "", "root HTCondor configuration file (default: $CONDOR_CONFIG)")
	user := fs.String("user", "", "the local account whose sessions end")
	address := fs.String("address", "", "the server's command address (default: from IRI_ADDRESS_FILE)")
	if err := fs.Parse(args[2:]); err != nil {
		return 2
	}
	if *user == "" || fs.NArg() > 0 {
		fs.Usage()
		return 2
	}
	quietLibraries()
	cfg, err := loadConfig(*file)
	if err != nil {
		fmt.Fprintf(stderr, "htcondor-iri web: %v\n", err)
		return 1
	}
	addr, err := serverAddress(cfg, *address)
	if err != nil {
		fmt.Fprintf(stderr, "htcondor-iri web: %v\n", err)
		return 1
	}
	sec, err := adminSecurity(cfg, daemoncmd.RevokeWebSessions)
	if err != nil {
		fmt.Fprintf(stderr, "htcondor-iri web: %v\n", err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	n, err := websessions.Revoke(ctx, addr, daemoncmd.RevokeWebSessions, sec, *user)
	if err != nil {
		fmt.Fprintf(stderr, "htcondor-iri web: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "%d web session(s) of %s ended\n", n, *user)
	return 0
}

// adminSecurity is the client security configuration for an
// administrator command: authentication, encryption and integrity
// required.
func adminSecurity(cfg *config.Config, command int) (*security.SecurityConfig, error) {
	hc, ok := cfg.Params().(*htcconfig.Config)
	if !ok {
		return nil, errors.New("the configuration was not read from HTCondor configuration files")
	}
	sec, err := htcondor.GetSecurityConfig(hc, command, "CLIENT")
	if err != nil {
		return nil, err
	}
	sec.Authentication = security.SecurityRequired
	sec.Encryption = security.SecurityRequired
	sec.Integrity = security.SecurityRequired
	return sec, nil
}
