// Package websessions is the command that ends a user's web interface
// sessions in the running server (`htcondor-iri web sessions revoke`):
// every session of the account, and with them every session token minted
// for it. ADMINISTRATOR level, over an authenticated session with
// integrity or encryption.
package websessions

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/message"
	"github.com/htcondor/cedar/security"
	cedarserver "github.com/htcondor/cedar/server"
	htcondor "github.com/htcondor/golang-htcondor"
)

// Permission is the authorization level the command requires.
const Permission = "ADMINISTRATOR"

const (
	attrUser   = "User"
	attrResult = "Result"
	attrError  = "ErrorString"
	attrCount  = "Sessions"

	resultOK    = "OK"
	resultError = "ERROR"

	maxMessage = 16 << 10
)

// accountRE is a local account name.
var accountRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`)

// Revoker ends a user's sessions and returns how many there were.
type Revoker interface {
	RevokeUser(user string) int
}

// Event is one request, done or refused, for the audit journal.
type Event struct {
	Time     time.Time
	Peer     string // the peer's address
	Actor    string // the peer's authenticated identity
	User     string // whose sessions
	Sessions int
	Err      string
}

// Options configures the handler.
type Options struct {
	// Revoker returns the running web interface, nil when it is off.
	Revoker func() Revoker
	Logger  *slog.Logger
	Audit   func(Event)
	Now     func() time.Time
}

// Handler is the command's handler.
func Handler(o Options) cedarserver.HandlerFunc {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return func(ctx context.Context, c *cedarserver.Conn) error {
		ad, err := message.NewMessageFromStream(c.Stream).GetClassAdWithMaxSize(ctx, maxMessage)
		if err != nil {
			return fmt.Errorf("websessions: reading the request: %w", err)
		}
		reply := handle(o, c, ad)
		out := message.NewMessageForStream(c.Stream)
		if err := out.PutClassAd(ctx, reply); err != nil {
			return err
		}
		return out.FinishMessage(ctx)
	}
}

func handle(o Options, c *cedarserver.Conn, ad *classad.ClassAd) *classad.ClassAd {
	ev := Event{Time: o.Now(), Peer: c.RemoteAddr, Actor: c.AuthorizationUser()}
	ev.User, _ = ad.EvaluateAttrString(attrUser)
	reply := classad.New()
	done := func() *classad.ClassAd {
		if o.Audit != nil {
			o.Audit(ev)
		}
		if ev.Err != "" {
			o.Logger.Warn("web sessions revoke refused", "user", ev.User, "peer", ev.Peer, "actor", ev.Actor, "reason", ev.Err)
			_ = reply.Set(attrResult, resultError)
			_ = reply.Set(attrError, ev.Err)
			return reply
		}
		o.Logger.Info("web sessions revoked", "user", ev.User, "sessions", ev.Sessions, "peer", ev.Peer, "actor", ev.Actor)
		_ = reply.Set(attrResult, resultOK)
		_ = reply.Set(attrCount, int64(ev.Sessions))
		return reply
	}
	neg := c.Negotiation
	var r Revoker
	if o.Revoker != nil {
		r = o.Revoker()
	}
	switch {
	case neg == nil || !neg.Authentication:
		ev.Err = "the session is not authenticated"
	case !neg.Encryption && !neg.Integrity:
		ev.Err = "the session has neither encryption nor integrity"
	case !c.InAuthorizationBoundingSet(Permission):
		ev.Err = "the peer's credential is limited below " + Permission
	case !accountRE.MatchString(ev.User):
		ev.Err = fmt.Sprintf("%q is not a local account name", ev.User)
	case r == nil:
		ev.Err = "the web interface is not enabled (IRI_WEB_ENABLE)"
	default:
		ev.Sessions = r.RevokeUser(ev.User)
	}
	return done()
}

// Revoke asks the server at address (a sinful string) to end user's
// sessions, and returns how many there were. sec is the client's security
// configuration for command, as htcondor.GetSecurityConfig builds it.
func Revoke(ctx context.Context, address string, command int, sec *security.SecurityConfig, user string) (int, error) {
	cs := *sec
	cs.Command = command
	cl, err := htcondor.DialSinful(ctx, address, &cs, nil)
	if err != nil {
		return 0, fmt.Errorf("connecting to %s: %w", address, err)
	}
	defer func() { _ = cl.Close() }()
	st := cl.GetStream()
	req := classad.New()
	_ = req.Set(attrUser, user)
	out := message.NewMessageForStream(st)
	if err := out.PutClassAd(ctx, req); err != nil {
		return 0, err
	}
	if err := out.FinishMessage(ctx); err != nil {
		return 0, err
	}
	rep, err := message.NewMessageFromStream(st).GetClassAdWithMaxSize(ctx, maxMessage)
	if err != nil {
		return 0, fmt.Errorf("reading the reply: %w", err)
	}
	if res, _ := rep.EvaluateAttrString(attrResult); res != resultOK {
		why, _ := rep.EvaluateAttrString(attrError)
		if why == "" {
			why = "no reason given"
		}
		return 0, fmt.Errorf("refused: %s", why)
	}
	n, _ := rep.EvaluateAttrInt(attrCount)
	return int(n), nil
}
