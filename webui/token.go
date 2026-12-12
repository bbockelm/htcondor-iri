package webui

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/bbockelm/htcondor-iri/auth/oidc"
	"github.com/bbockelm/htcondor-iri/internal/metrics"
	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
	"github.com/bbockelm/htcondor-iri/principal"
)

// Session tokens: bearer tokens for the API, minted for a logged-in
// browser session so the pages call /api/v2 like any client. Each is an
// ES256 JWT signed with a key made at start and kept in memory (no other
// server accepts it), names its session by sid, and is accepted only while
// that session lives: logging out ends the session's tokens, and a restart
// ends them all.

// Session token limits.
const (
	tokenLifetime = 5 * time.Minute
	tokenLeeway   = 5 * time.Second
	// tokenIssuerPath is appended to the public URL to make the issuer.
	tokenIssuerPath = "/web-session"
)

// tokenMintRate bounds the tokens one session mints.
var tokenMintRate = ratelimit.Rate{PerSecond: 10.0 / 60, Burst: 10}

// sessionTokens mints and verifies session tokens.
type sessionTokens struct {
	key      *ecdsa.PrivateKey
	signer   jose.Signer
	issuer   string
	audience string
	sessions *sessions
	now      func() time.Time
	mints    *ratelimit.Keyed // per session
}

type tokenClaims struct {
	jwt.Claims
	SID string `json:"sid"`
}

func newSessionTokens(publicURL string, s *sessions, now func() time.Time) (*sessionTokens, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key}, (&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(publicURL, "/")
	return &sessionTokens{
		key: key, signer: signer, issuer: base + tokenIssuerPath, audience: base,
		sessions: s, now: now, mints: ratelimit.NewKeyed(tokenMintRate, 10000),
	}, nil
}

// mint returns a token for sess and when it expires.
func (t *sessionTokens) mint(sess *session) (string, time.Time, error) {
	now := t.now()
	exp := now.Add(tokenLifetime)
	if sess.expires.Before(exp) {
		exp = sess.expires
	}
	c := tokenClaims{Claims: jwt.Claims{
		Issuer: t.issuer, Subject: sess.p.LocalUser, Audience: jwt.Audience{t.audience},
		IssuedAt: jwt.NewNumericDate(now), NotBefore: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(exp),
		ID: randomToken(),
	}, SID: sess.sid}
	tok, err := jwt.Signed(t.signer).Claims(c).Serialize()
	return tok, exp, err
}

var errToken = errors.New("not a session token of this server")

// Authenticate implements principal.Authenticator: a token this server
// minted, for a session that still exists, is that session's principal.
func (t *sessionTokens) Authenticate(_ context.Context, raw string) (principal.Principal, error) {
	tok, err := jwt.ParseSigned(raw, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		return principal.Principal{}, errToken
	}
	var c tokenClaims
	if err := tok.Claims(&t.key.PublicKey, &c); err != nil {
		return principal.Principal{}, errToken
	}
	if err := c.ValidateWithLeeway(jwt.Expected{Issuer: t.issuer, AnyAudience: jwt.Audience{t.audience}, Time: t.now()}, tokenLeeway); err != nil {
		return principal.Principal{}, errToken
	}
	if c.Expiry == nil || c.SID == "" {
		return principal.Principal{}, errToken
	}
	sess, ok := t.sessions.bySid(c.SID)
	if !ok || sess.p.LocalUser != c.Subject {
		return principal.Principal{}, errors.New("the session of this session token has ended")
	}
	p := sess.p
	p.Session = sess.sid[:12]
	return p, nil
}

// SessionTokens is the authenticator of the web interface's session
// tokens; put it first in the API's list.
func (s *Server) SessionTokens() principal.Authenticator { return s.tokens }

// handleToken mints a session token for the logged-in session.
func (s *Server) handleToken(w http.ResponseWriter, r *http.Request, sess *session) {
	if !s.csrfOK(r, sess) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "csrf"})
		return
	}
	// The limit comes first: each mint asks the mapping service.
	if ok, wait := s.tokens.mints.Take(sess.sid, s.now()); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(wait.Seconds())))))
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too_many_requests"})
		return
	}
	if !s.remap(w, r, sess, true) {
		return
	}
	tok, exp, err := s.tokens.mint(sess)
	s.o.Metrics.TokenMinted(metrics.TokenWebSession, err)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot make a token"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": tok,
		"token_type":   "Bearer",
		"expires_at":   exp.Unix(),
		"user":         sess.p.LocalUser,
	})
}

// remapInterval is how long a session's mapping is trusted before the
// web routes map its identity again; every token mint maps it again.
const remapInterval = 5 * time.Minute

// remap maps the session's login identity again (the provider's mapfile,
// then its mapping service), every token mint (force) and otherwise at
// most every remapInterval. An identity that no longer maps to the
// session's account ends the session: 401. A mapping that cannot be read
// now answers 503 and keeps the session. It reports whether to go on.
func (s *Server) remap(w http.ResponseWriter, r *http.Request, sess *session, force bool) bool {
	switch s.remapCheck(r.Context(), sess, force) {
	case mappingOK:
		return true
	case mappingEnded:
		setCookie(w, sessionCookie, "", 0)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "session_ended"})
	default:
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Your account mapping cannot be checked right now; retry later."})
	}
	return false
}

type mappingOutcome int

const (
	mappingOK mappingOutcome = iota
	mappingEnded
	mappingUnavailable
)

// remapCheck maps sess's login again when force is set or remapInterval
// has passed, and ends the session when the login no longer maps to its
// account.
func (s *Server) remapCheck(ctx context.Context, sess *session, force bool) mappingOutcome {
	now := s.now()
	if !force && now.Sub(s.sessions.mappedSince(sess)) < remapInterval {
		return mappingOK
	}
	if s.o.Login.Site != nil {
		// A site-account login is checked again without htcondor-api: the
		// account must still be one a login may name.
		if err := s.reserved().CheckAccount(sess.p.LocalUser); err != nil {
			s.log.InfoContext(ctx, "web session ended: the account may no longer log in", "user", sess.p.LocalUser, "reason", err)
			s.sessions.end(sess)
			return mappingEnded
		}
		s.sessions.remapped(sess, now)
		return mappingOK
	}
	user, err := s.o.Login.Provider.Remap(ctx, sess.p.Issuer, sess.p.Subject, sess.mapClaims)
	switch {
	case err == nil && user == sess.p.LocalUser:
		s.sessions.remapped(sess, now)
		return mappingOK
	case errors.Is(err, principal.ErrUnavailable):
		s.log.WarnContext(ctx, "web session: the login's mapping cannot be read", "user", sess.p.LocalUser, "error", err)
		return mappingUnavailable
	case err == nil || errors.Is(err, oidc.ErrUnmapped):
		s.log.InfoContext(ctx, "web session ended: the login no longer maps to its account",
			"user", sess.p.LocalUser, "now", user, "issuer", sess.p.Issuer, "subject", sess.p.Subject)
		s.sessions.end(sess)
		return mappingEnded
	default:
		s.log.WarnContext(ctx, "web session: the login's mapping cannot be read", "user", sess.p.LocalUser, "error", err)
		return mappingUnavailable
	}
}

// CloseStreams ends every live-update stream of user and returns how
// many there were.
func (s *Server) CloseStreams(user string) int {
	if s.events == nil {
		return 0
	}
	n := s.events.closeUser(user)
	if n > 0 {
		s.log.Info("web live updates: streams closed", "user", user, "streams", n)
	}
	return n
}

// RevokeUser ends every web session of user, and so every session token
// minted for them, and returns how many sessions there were.
func (s *Server) RevokeUser(user string) int {
	n := s.sessions.revokeUser(user)
	s.log.Info("web sessions revoked", "user", user, "sessions", n)
	return n
}
