package testtoken

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/go-jose/go-jose/v4"
	"github.com/htcondor/cedar/message"
	cedarserver "github.com/htcondor/cedar/server"
	"github.com/htcondor/cedar/stream"

	"github.com/bbockelm/htcondor-iri/auth"
)

// Wire format: the client sends one ClassAd and reads one back.
//
// Request: Action ("query" or "install"), Provider, and for install
// PublicKey (a JWK, JSON), Lifetime (seconds) and Subject (the subject the
// client will put in its token; recorded in the log and audit only).
//
// Reply: Result ("OK" or "ERROR"), ErrorString, and the provider's
// Provider, ProviderType, Issuer, Audiences and Algorithms (comma
// separated); for install also KeyID and Expires (Unix seconds).
const (
	ActionQuery   = "query"
	ActionInstall = "install"

	attrAction       = "Action"
	attrProvider     = "Provider"
	attrPublicKey    = "PublicKey"
	attrLifetime     = "Lifetime"
	attrSubject      = "Subject"
	attrResult       = "Result"
	attrError        = "ErrorString"
	attrProviderType = "ProviderType"
	attrIssuer       = "Issuer"
	attrAudiences    = "Audiences"
	attrAlgorithms   = "Algorithms"
	attrKeyID        = "KeyID"
	attrExpires      = "Expires"

	resultOK    = "OK"
	resultError = "ERROR"

	maxRequestBytes = 64 << 10
)

// Installer installs temporary verification keys; *auth.Chain is one.
type Installer interface {
	Info(ctx context.Context, provider string) (auth.ProviderInfo, error)
	InstallTemporaryKey(ctx context.Context, provider string, key jose.JSONWebKey, expires time.Time, note string) (auth.ProviderInfo, error)
}

// Event is one handled request, for the audit journal.
type Event struct {
	Time      time.Time
	Action    string
	Peer      string // the peer's address
	User      string // the peer's authenticated identity
	Provider  string
	Subject   string // install: the subject the client says it will use
	KeyID     string
	Algorithm string
	Expires   time.Time
	// Err is why the request was refused; "" when it succeeded.
	Err string
}

// Options configures the command handler.
type Options struct {
	// Installer receives the keys; nil when no provider is configured.
	Installer Installer
	// Enabled reports whether IRI_TEST_TOKENS is true now. Nil means
	// disabled.
	Enabled func() bool
	Logger  *slog.Logger
	// Audit records each request, installed or refused.
	Audit func(Event)
	Now   func() time.Time
}

// ErrNoAuthorizer: the cedar server would dispatch the command without
// checking the peer's authorization.
var ErrNoAuthorizer = errors.New("testtoken: the cedar server has no Authorizer, so ADMINISTRATOR would not be enforced")

// Register registers the command on srv at ADMINISTRATOR. srv must have
// an Authorizer: without one the server dispatches commands without
// checking the peer's level.
func Register(srv *cedarserver.Server, o Options) error {
	if srv.Authorizer == nil {
		return ErrNoAuthorizer
	}
	srv.Handle(Command, Handler(o), Permission)
	return nil
}

// Handler returns the command's handler. On its own it checks that the
// session is authenticated and protected and that the peer's credential
// is not limited below ADMINISTRATOR; the server's Authorizer checks the
// peer's ADMINISTRATOR authorization before dispatch.
func Handler(o Options) cedarserver.HandlerFunc {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return func(ctx context.Context, c *cedarserver.Conn) error {
		ad, err := message.NewMessageFromStream(c.Stream).GetClassAdWithMaxSize(ctx, maxRequestBytes)
		if err != nil {
			return fmt.Errorf("testtoken: reading the request: %w", err)
		}
		reply := handle(ctx, o, c, ad)
		out := message.NewMessageForStream(c.Stream)
		if err := out.PutClassAd(ctx, reply); err != nil {
			return err
		}
		return out.FinishMessage(ctx)
	}
}

func handle(ctx context.Context, o Options, c *cedarserver.Conn, ad *classad.ClassAd) *classad.ClassAd {
	ev := Event{Time: o.Now(), Peer: c.RemoteAddr, User: c.AuthorizationUser()}
	ev.Action, _ = ad.EvaluateAttrString(attrAction)
	ev.Provider, _ = ad.EvaluateAttrString(attrProvider)
	ev.Subject, _ = ad.EvaluateAttrString(attrSubject)
	reply := classad.New()
	refuse := func(format string, args ...any) *classad.ClassAd {
		ev.Err = fmt.Sprintf(format, args...)
		o.Logger.Warn("test-token request refused", "action", ev.Action, "provider", ev.Provider,
			"peer", ev.Peer, "user", ev.User, "reason", ev.Err)
		if o.Audit != nil {
			o.Audit(ev)
		}
		_ = reply.Set(attrResult, resultError)
		_ = reply.Set(attrError, ev.Err)
		return reply
	}
	neg := c.Negotiation
	switch {
	case neg == nil || !neg.Authentication:
		return refuse("the session is not authenticated")
	case !neg.Encryption && !neg.Integrity:
		return refuse("the session has neither encryption nor integrity")
	case !c.InAuthorizationBoundingSet(Permission):
		return refuse("the peer's credential is limited below %s", Permission)
	case o.Enabled == nil || !o.Enabled():
		return refuse("test tokens are disabled on this server (IRI_TEST_TOKENS = false)")
	case o.Installer == nil:
		return refuse("no authentication provider is configured (IRI_AUTH_PROVIDERS)")
	case ev.Provider == "":
		return refuse("no provider named")
	}

	var info auth.ProviderInfo
	var err error
	switch ev.Action {
	case ActionQuery:
		info, err = o.Installer.Info(ctx, ev.Provider)
		if err != nil {
			return refuse("%v", err)
		}
	case ActionInstall:
		raw, _ := ad.EvaluateAttrString(attrPublicKey)
		var key jose.JSONWebKey
		if err := json.Unmarshal([]byte(raw), &key); err != nil {
			return refuse("PublicKey is not a JWK: %v", err)
		}
		ev.KeyID, ev.Algorithm = key.KeyID, key.Algorithm
		if !strings.HasPrefix(key.KeyID, KeyIDPrefix) {
			return refuse("the key's kid must start with %q", KeyIDPrefix)
		}
		secs, ok := ad.EvaluateAttrInt(attrLifetime)
		lifetime := time.Duration(secs) * time.Second
		if !ok || lifetime <= 0 || lifetime > MaxLifetime {
			return refuse("Lifetime must be between 1 second and %s", MaxLifetime)
		}
		ev.Expires = o.Now().Add(lifetime)
		note := fmt.Sprintf("test token for sub %q, installed by %s from %s", ev.Subject, ev.User, ev.Peer)
		info, err = o.Installer.InstallTemporaryKey(ctx, ev.Provider, key, ev.Expires, note)
		if err != nil {
			return refuse("%v", err)
		}
		_ = reply.Set(attrKeyID, key.KeyID)
		_ = reply.Set(attrExpires, ev.Expires.Unix())
		o.Logger.Warn("test-token key installed", "provider", info.Name, "kid", key.KeyID,
			"subject", ev.Subject, "expires", ev.Expires.UTC().Format(time.RFC3339), "peer", ev.Peer, "user", ev.User)
		if o.Audit != nil {
			o.Audit(ev)
		}
	default:
		return refuse("unknown Action %q", ev.Action)
	}
	_ = reply.Set(attrResult, resultOK)
	_ = reply.Set(attrProvider, info.Name)
	_ = reply.Set(attrProviderType, info.Type)
	_ = reply.Set(attrIssuer, info.Issuer)
	_ = reply.Set(attrAudiences, strings.Join(info.Audiences, ","))
	_ = reply.Set(attrAlgorithms, strings.Join(info.Algorithms, ","))
	return reply
}

// Reply is the server's answer.
type Reply struct {
	Provider     string
	ProviderType string
	Issuer       string
	Audiences    []string
	Algorithms   []string
	KeyID        string
	Expires      time.Time
}

// RefusedError is the server's refusal.
type RefusedError struct{ Reason string }

func (e *RefusedError) Error() string { return "the server refused: " + e.Reason }

// Exchange sends one request on st, an authenticated stream to the
// server's command port opened for Command, and reads the reply.
func Exchange(ctx context.Context, st *stream.Stream, req *classad.ClassAd) (Reply, error) {
	out := message.NewMessageForStream(st)
	if err := out.PutClassAd(ctx, req); err != nil {
		return Reply{}, err
	}
	if err := out.FinishMessage(ctx); err != nil {
		return Reply{}, err
	}
	ad, err := message.NewMessageFromStream(st).GetClassAdWithMaxSize(ctx, maxRequestBytes)
	if err != nil {
		return Reply{}, fmt.Errorf("reading the reply: %w", err)
	}
	if r, _ := ad.EvaluateAttrString(attrResult); r != resultOK {
		reason, _ := ad.EvaluateAttrString(attrError)
		if reason == "" {
			reason = "no reason given"
		}
		return Reply{}, &RefusedError{Reason: reason}
	}
	var rep Reply
	rep.Provider, _ = ad.EvaluateAttrString(attrProvider)
	rep.ProviderType, _ = ad.EvaluateAttrString(attrProviderType)
	rep.Issuer, _ = ad.EvaluateAttrString(attrIssuer)
	rep.KeyID, _ = ad.EvaluateAttrString(attrKeyID)
	if s, ok := ad.EvaluateAttrString(attrAudiences); ok && s != "" {
		rep.Audiences = strings.Split(s, ",")
	}
	if s, ok := ad.EvaluateAttrString(attrAlgorithms); ok && s != "" {
		rep.Algorithms = strings.Split(s, ",")
	}
	if e, ok := ad.EvaluateAttrInt(attrExpires); ok {
		rep.Expires = time.Unix(e, 0)
	}
	return rep, nil
}

// QueryRequest asks for the provider's issuer, audiences and algorithms.
func QueryRequest(provider string) *classad.ClassAd {
	ad := classad.New()
	_ = ad.Set(attrAction, ActionQuery)
	_ = ad.Set(attrProvider, provider)
	return ad
}

// InstallRequest asks the server to trust pub for provider for lifetime.
func InstallRequest(provider, subject string, pub jose.JSONWebKey, lifetime time.Duration) (*classad.ClassAd, error) {
	if !pub.IsPublic() {
		pub = pub.Public()
	}
	b, err := json.Marshal(pub)
	if err != nil {
		return nil, err
	}
	ad := classad.New()
	_ = ad.Set(attrAction, ActionInstall)
	_ = ad.Set(attrProvider, provider)
	_ = ad.Set(attrSubject, subject)
	_ = ad.Set(attrPublicKey, string(b))
	_ = ad.Set(attrLifetime, int64(lifetime/time.Second))
	return ad, nil
}
