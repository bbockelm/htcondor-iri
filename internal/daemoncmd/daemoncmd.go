// Package daemoncmd holds the commands htcondor-iri serves on its
// DaemonCore command socket beyond the standard DC_* ones, and the hook
// other packages use to add their own.
//
// The commands take numbers from 76000, a block HTCondor's
// condor_commands.h does not use.
package daemoncmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/message"
	cedarserver "github.com/htcondor/cedar/server"
	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htcondor-iri/internal/ratelimit"

	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/internal/config"
)

// Command numbers.
const (
	// Base is the first number of htcondor-iri's block.
	Base = 76000
	// RecordEvent asks the running server to record an application event
	// in its audit journal for a change made outside it (the incident,
	// event and issuer commands). ADMINISTRATOR level.
	RecordEvent = Base
	// RevokeWebSessions ends a user's web interface sessions
	// (`htcondor-iri web sessions revoke`). ADMINISTRATOR level.
	RevokeWebSessions = Base + 1
)

// Names of the commands, for the daemon's denial logs.
var Names = map[int]string{RecordEvent: "IRI_RECORD_EVENT", RevokeWebSessions: "IRI_REVOKE_WEB_SESSIONS"}

// Context is what a hook registering commands is given.
type Context struct {
	// Handle registers fn for command at the authorization levels perms
	// (ADMINISTRATOR, DAEMON, ...), with name for the denial logs.
	Handle func(command int, name string, fn cedarserver.HandlerFunc, perms ...string)
	// Server is the command server, for a package that registers its
	// handlers itself. Its Authorizer is set, so the levels a command is
	// registered at are enforced. A command registered on it directly is
	// named in denial logs by number only.
	Server *cedarserver.Server
	// Config returns the configuration in effect now (it changes on
	// reconfig).
	Config func() *config.Config
	// Chain returns the authenticator chain in effect now, nil when no
	// provider is configured. A reconfig that changes the IRI_AUTH_*
	// knobs replaces it, and what was installed in the old one is gone.
	Chain func() *auth.Chain
	// Record records an application event in the daemon's audit journal.
	Record func(ctx context.Context, e audit.AppEvent)
	// Logger is the daemon's general log.
	Logger *slog.Logger
}

var (
	hooksMu sync.Mutex
	hooks   []func(*Context)
)

// Register adds a hook that registers commands; serve runs every hook
// once, before the command socket accepts connections. Call it from an
// init function.
func Register(hook func(*Context)) {
	hooksMu.Lock()
	defer hooksMu.Unlock()
	hooks = append(hooks, hook)
}

// Install runs every registered hook with c.
func Install(c *Context) {
	hooksMu.Lock()
	hs := slices.Clone(hooks)
	hooksMu.Unlock()
	for _, h := range hs {
		h(c)
	}
}

// Event is what a RecordEvent client reports.
type Event struct {
	Type    string // one of ReportableTypes
	Outcome string // audit.OutcomeSuccess, ...
	Reason  string
	Subject string // the incident, event or key id
	// Error is what went wrong, for a failure.
	Error string
	// ClaimedUser is the local account the client ran as, as it says.
	ClaimedUser string
	// Details are small scalar values (strings, numbers, booleans).
	Details map[string]any
}

// Bounds on a reported event.
const (
	maxRequestSize = 16 << 10
	maxDetails     = 32
	maxValueLen    = 512
)

// reportable is the event types a client may report: each one the
// server records with the client's authenticated identity as its Actor.
var reportable = map[string]bool{}

// AllowReport lets clients report events of type typ.
func AllowReport(types ...string) {
	for _, t := range types {
		reportable[t] = true
	}
}

// Validate reports whether the server would record e, as it checks a
// RecordEvent request.
func Validate(e Event) error {
	ad, err := e.ad()
	if err != nil {
		return err
	}
	_, err = eventFromAd(ad)
	return err
}

func (e Event) ad() (*classad.ClassAd, error) {
	ad := classad.New()
	ad.InsertAttrString("Type", e.Type)
	ad.InsertAttrString("Outcome", e.Outcome)
	ad.InsertAttrString("Reason", e.Reason)
	ad.InsertAttrString("Subject", e.Subject)
	if e.Error != "" {
		ad.InsertAttrString("Error", e.Error)
	}
	ad.InsertAttrString("ClaimedUser", e.ClaimedUser)
	b, err := json.Marshal(e.Details)
	if err != nil {
		return nil, err
	}
	ad.InsertAttrString("Details", string(b))
	return ad, nil
}

func eventFromAd(ad *classad.ClassAd) (Event, error) {
	str := func(k string) string { s, _ := ad.EvaluateAttrString(k); return clip(s) }
	e := Event{
		Type: str("Type"), Outcome: str("Outcome"), Reason: str("Reason"),
		Subject: str("Subject"), Error: str("Error"), ClaimedUser: str("ClaimedUser"),
	}
	if !reportable[e.Type] {
		return Event{}, fmt.Errorf("event type %q may not be reported", e.Type)
	}
	switch e.Outcome {
	case audit.OutcomeSuccess, audit.OutcomeFailure, audit.OutcomeDenied:
	default:
		return Event{}, fmt.Errorf("outcome %q is not success, failure or denied", e.Outcome)
	}
	if raw, _ := ad.EvaluateAttrString("Details"); raw != "" {
		var d map[string]any
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			return Event{}, fmt.Errorf("details: %w", err)
		}
		if len(d) > maxDetails {
			return Event{}, fmt.Errorf("%d details, at most %d", len(d), maxDetails)
		}
		e.Details = map[string]any{}
		seen := map[string]bool{}
		for k, v := range d {
			// ClassAd attribute names ignore case: a detail must not
			// stand for a field the server sets, nor repeat another.
			low := strings.ToLower(k)
			if serverFields[low] {
				return Event{}, fmt.Errorf("detail %q is set by the server", k)
			}
			if seen[low] {
				return Event{}, fmt.Errorf("detail %q is repeated", k)
			}
			seen[low] = true
			switch v := v.(type) {
			case string:
				e.Details[k] = clip(v)
			case float64:
				e.Details[k] = int64(v)
			case bool:
				e.Details[k] = v
			default:
				return Event{}, fmt.Errorf("detail %q is not a string, number or boolean", k)
			}
		}
	}
	return e, nil
}

// serverFields are the event fields and details the server sets itself,
// lower case.
var serverFields = map[string]bool{
	"via": true, "actor": true, "peer": true, "time": true, "type": true,
	"onbehalfof": true, "outcome": true, "reason": true, "subject": true, "target": true, "error": true,
}

// peerRate bounds the events one peer host reports.
var peerRate = ratelimit.Rate{PerSecond: 1, Burst: 20}

func clip(s string) string {
	if len(s) > maxValueLen {
		return s[:maxValueLen]
	}
	return s
}

// RecordEventHandler serves RecordEvent: it records the reported event
// with the peer's authenticated identity as Actor, the account the client
// says it runs as (ClaimedUser, unverified) as OnBehalfOf, and
// Details.Via "cli", and answers a ClassAd whose Error is empty on
// success. It answers only on an authenticated session with integrity or
// encryption, and at most peerRate events per peer host.
func RecordEventHandler(record func(context.Context, audit.AppEvent)) cedarserver.HandlerFunc {
	return recordEventHandler(record, ratelimit.NewKeyed(peerRate, 1024), time.Now)
}

func recordEventHandler(record func(context.Context, audit.AppEvent), peers *ratelimit.Keyed, now func() time.Time) cedarserver.HandlerFunc {
	return func(ctx context.Context, c *cedarserver.Conn) error {
		req, err := message.NewMessageFromStream(c.Stream).GetClassAdWithMaxSize(ctx, maxRequestSize)
		if err != nil {
			return fmt.Errorf("IRI_RECORD_EVENT: request: %w", err)
		}
		var e Event
		perr := sessionError(c)
		if perr == nil {
			if ok, _ := peers.Take(peerHost(c.RemoteAddr), now()); !ok {
				perr = errors.New("too many events from this host; try again shortly")
			}
		}
		if perr == nil {
			e, perr = eventFromAd(req)
		}
		reply := classad.New()
		if perr != nil {
			reply.InsertAttrString("Error", perr.Error())
		} else {
			d := e.Details
			if d == nil {
				d = map[string]any{}
			}
			d["Via"] = "cli"
			record(ctx, audit.AppEvent{
				Type: e.Type, Outcome: e.Outcome, Reason: e.Reason, Subject: e.Subject, Error: e.Error,
				Actor: c.AuthorizationUser(), OnBehalfOf: e.ClaimedUser, Peer: c.RemoteAddr, Details: d,
			})
			reply.InsertAttrString("Error", "")
		}
		out := message.NewMessageForStream(c.Stream)
		if err := out.PutClassAd(ctx, reply); err != nil {
			return err
		}
		if err := out.FinishMessage(ctx); err != nil {
			return err
		}
		return perr
	}
}

// sessionError says why c's session may not report events: it must be
// authenticated and protected by integrity or encryption.
func sessionError(c *cedarserver.Conn) error {
	neg := c.Negotiation
	switch {
	case neg == nil || !neg.Authentication:
		return errors.New("the session is not authenticated")
	case !neg.Encryption && !neg.Integrity:
		return errors.New("the session has neither encryption nor integrity")
	}
	return nil
}

func peerHost(addr string) string {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return addr
}

// ErrRefused is a RecordEvent the server answered with an error.
var ErrRefused = errors.New("the server refused the event")

// replyError reads a RecordEvent reply.
func replyError(ad *classad.ClassAd) error {
	if s, _ := ad.EvaluateAttrString("Error"); strings.TrimSpace(s) != "" {
		return fmt.Errorf("%w: %s", ErrRefused, s)
	}
	return nil
}
