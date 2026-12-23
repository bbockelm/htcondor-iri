package grant

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/htcondor/cedar/security"

	"github.com/bbockelm/htcondor-iri/auth/htcapi"
	"github.com/bbockelm/htcondor-iri/issuer"
	"github.com/bbockelm/htcondor-iri/principal"
)

// Errors. ErrNoGrant and ErrGrantEnded wrap principal.ErrNotConnected and
// principal.ErrConnectionEnded, which the API answers with 403.
var (
	// ErrNoGrant: the user has given the server no grant.
	ErrNoGrant = fmt.Errorf("no grant: %w", principal.ErrNotConnected)
	// ErrGrantEnded: htcondor-api refused to renew the grant, which is
	// deleted.
	ErrGrantEnded = fmt.Errorf("grant ended: %w", principal.ErrConnectionEnded)
	// ErrUnavailable: the grant cannot be renewed now (htcondor-api or
	// htcondordb cannot be reached); it is kept.
	ErrUnavailable = errors.New("the account's grant cannot be renewed now")
	// ErrNotIDToken: htcondor-api issued an opaque access token.
	ErrNotIDToken = errors.New("htcondor-api issued an access token that is not an IDTOKEN: " +
		"its OAuth2 client must be allowed htcondor:idtoken, and htcondor-api must sign IDTOKENs with the pool signing key")
	// ErrNoRefreshToken: htcondor-api issued no refresh token at login.
	ErrNoRefreshToken = errors.New("htcondor-api issued no refresh token: " +
		"its OAuth2 client must be allowed offline_access and the refresh_token grant type")
)

// revokeTimeout bounds the revocation of a replaced refresh token.
const revokeTimeout = 5 * time.Second

// Site is the htcondor-api OAuth2 client the grants belong to.
type Site struct {
	Provider     *htcapi.Provider
	ClientID     string
	ClientSecret string
}

// Options configures New.
type Options struct {
	// Service returns the server's own token (ServiceToken).
	Service func(context.Context) (string, error)
	// ServiceUser is the server's own account, never a user.
	ServiceUser string
	// Now is the clock; nil means time.Now.
	Now    func() time.Time
	Logger *slog.Logger
}

// Credentials is condor.Credentials over the stored grants: UserToken is
// the user's current IDTOKEN access token from htcondor-api, renewed
// with the refresh token when less than a fifth of its life is left;
// ServiceToken is Options.Service's. It is safe for concurrent use.
type Credentials struct {
	o     Options
	store atomic.Pointer[Store]
	site  atomic.Pointer[Site]

	mu    sync.Mutex
	users map[string]*userState
}

// userState is one user's cached access token. Its mutex serializes the
// user's refreshes.
type userState struct {
	mu   sync.Mutex
	tok  string
	exp  time.Time
	life time.Duration
	// pending is a rotation htcondor-api made that could not be stored:
	// its refresh token replaces the stored one before anything else.
	pending *rotation
}

type rotation struct {
	old, next string
	tok       string
	exp       time.Time
	life      time.Duration
}

// New returns Credentials; SetStore and SetSite complete them.
func New(o Options) *Credentials {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return &Credentials{o: o, users: map[string]*userState{}}
}

// SetStore sets where grants are kept.
func (c *Credentials) SetStore(s *Store) { c.store.Store(s) }

// SetSite sets the htcondor-api client; the web interface sets it each
// time it is built.
func (c *Credentials) SetSite(s Site) { c.site.Store(&s) }

// AuthMethods implements condor.MethodRestricter: an IDTOKEN.
func (c *Credentials) AuthMethods() []security.AuthMethod {
	return []security.AuthMethod{security.AuthToken}
}

// ServiceToken implements condor.Credentials.
func (c *Credentials) ServiceToken(ctx context.Context) (string, error) {
	if c.o.Service == nil {
		return "", errors.New("grant: no service token source")
	}
	return c.o.Service(ctx)
}

func (c *Credentials) state(user string) *userState {
	c.mu.Lock()
	defer c.mu.Unlock()
	st, ok := c.users[user]
	if !ok {
		st = &userState{}
		c.users[user] = st
	}
	return st
}

func (c *Credentials) parts() (*Store, *Site, error) {
	s, site := c.store.Load(), c.site.Load()
	if s == nil || site == nil || site.Provider == nil {
		return nil, nil, fmt.Errorf("%w: the grant store or the htcondor-api client is not set up yet", ErrUnavailable)
	}
	return s, site, nil
}

func (c *Credentials) checkUser(user string) error {
	if err := issuer.CheckUser(user); err != nil {
		return err
	}
	if user == c.o.ServiceUser {
		return fmt.Errorf("grant: %q is the server's own account, not a user", user)
	}
	return nil
}

func (st *userState) fresh(now time.Time) bool {
	return st.tok != "" && st.exp.Sub(now) > st.life/5
}

func (st *userState) set(tok string, exp time.Time, life time.Duration) {
	st.tok, st.exp, st.life = tok, exp, life
}

func (st *userState) clear() {
	st.tok, st.exp, st.life, st.pending = "", time.Time{}, 0, nil
}

// UserToken implements condor.Credentials.
func (c *Credentials) UserToken(ctx context.Context, user string) (string, error) {
	if err := c.checkUser(user); err != nil {
		return "", err
	}
	st := c.state(user)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.fresh(c.o.Now()) {
		return st.tok, nil
	}
	return c.renew(ctx, user, st)
}

// renewAttempts bounds the rereads of a grant a newer login replaced
// during a refresh.
const renewAttempts = 3

// renew refreshes user's grant; st.mu is held.
func (c *Credentials) renew(ctx context.Context, user string, st *userState) (string, error) {
	store, site, err := c.parts()
	if err != nil {
		return "", err
	}
	now := c.o.Now()
	if p := st.pending; p != nil {
		switch err := store.Rotate(ctx, user, p.old, p.next, now); {
		case err == nil:
			st.pending = nil
			st.set(p.tok, p.exp, p.life)
			if st.fresh(now) {
				return st.tok, nil
			}
		case errors.Is(err, errChanged):
			// A newer login replaced the grant this rotation belongs to.
			st.pending = nil
			c.revoke(ctx, site, p.next, user)
		default:
			return "", fmt.Errorf("%w: storing %s's rotated refresh token: %w", ErrUnavailable, user, err)
		}
	}
	for range renewAttempts {
		g, ok, err := store.Get(ctx, user)
		if err != nil {
			return "", fmt.Errorf("%w: %w", ErrUnavailable, err)
		}
		if !ok || g.Issuer != site.Provider.Issuer() {
			st.clear()
			return "", ErrNoGrant
		}
		toks, err := site.Provider.Refresh(ctx, g.RefreshToken, site.ClientID, site.ClientSecret)
		if err != nil {
			var te *htcapi.TokenError
			if !errors.As(err, &te) || !te.GrantEnded() {
				return "", fmt.Errorf("%w: refreshing %s's grant: %w", ErrUnavailable, user, err)
			}
			st.clear()
			removed, derr := store.Delete(ctx, user, g.RefreshToken)
			if derr != nil {
				c.o.Logger.WarnContext(ctx, "htcondor-api ended a grant that cannot be deleted now", "user", user, "error", derr)
			} else if !removed {
				// A newer login replaced it meanwhile: use that one.
				continue
			}
			c.o.Logger.InfoContext(ctx, "htcondor-api ended the user's grant", "user", user, "reason", te.Code)
			return "", ErrGrantEnded
		}
		next := toks.RefreshToken
		if next == "" {
			next = g.RefreshToken
		}
		tok, exp, life := accessExpiry(toks, now)
		if next != g.RefreshToken {
			if err := store.Rotate(ctx, user, g.RefreshToken, next, now); err != nil {
				if errors.Is(err, errChanged) {
					c.revoke(ctx, site, next, user)
					continue
				}
				// htcondor-api has already retired the stored token: keep
				// the new one and store it first next time.
				st.pending = &rotation{old: g.RefreshToken, next: next, tok: tok, exp: exp, life: life}
				return "", fmt.Errorf("%w: storing %s's rotated refresh token: %w", ErrUnavailable, user, err)
			}
		}
		if !looksLikeJWT(tok) {
			st.clear()
			return "", ErrNotIDToken
		}
		st.set(tok, exp, life)
		return tok, nil
	}
	return "", fmt.Errorf("%w: %s's grant changed during every refresh", ErrUnavailable, user)
}

// Login keeps the grant a web login through htcondor-api gave for user:
// it replaces the user's stored grant, and the replaced refresh token is
// revoked at htcondor-api.
func (c *Credentials) Login(ctx context.Context, user string, toks htcapi.Tokens) error {
	if err := c.checkUser(user); err != nil {
		return err
	}
	if toks.RefreshToken == "" {
		return ErrNoRefreshToken
	}
	if !looksLikeJWT(toks.AccessToken) {
		return ErrNotIDToken
	}
	store, site, err := c.parts()
	if err != nil {
		return err
	}
	st := c.state(user)
	st.mu.Lock()
	now := c.o.Now()
	old, had, err := store.Put(ctx, Grant{User: user, Issuer: site.Provider.Issuer(), RefreshToken: toks.RefreshToken, GrantedAt: now, RefreshedAt: now})
	if err != nil {
		st.mu.Unlock()
		return err
	}
	pending := st.pending
	st.clear()
	tok, exp, life := accessExpiry(toks, now)
	st.set(tok, exp, life)
	st.mu.Unlock()
	if had && old.RefreshToken != toks.RefreshToken && old.Issuer == site.Provider.Issuer() {
		c.revoke(ctx, site, old.RefreshToken, user)
	}
	if pending != nil {
		c.revoke(ctx, site, pending.next, user)
	}
	c.o.Logger.InfoContext(ctx, "kept the user's htcondor-api grant", "user", user, "replaced", had)
	return nil
}

// revoke revokes refresh token tok at htcondor-api, best effort.
func (c *Credentials) revoke(ctx context.Context, site *Site, tok, user string) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revokeTimeout)
	defer cancel()
	if err := site.Provider.RevokeRefresh(rctx, tok, site.ClientID, site.ClientSecret); err != nil {
		c.o.Logger.WarnContext(ctx, "a replaced htcondor-api grant could not be revoked", "user", user, "error", err)
	}
}

// accessExpiry is the access token's expiry: expires_in from now, else
// the token's exp claim, else a minute.
func accessExpiry(t htcapi.Tokens, now time.Time) (string, time.Time, time.Duration) {
	if t.ExpiresIn > 0 {
		life := time.Duration(t.ExpiresIn) * time.Second
		return t.AccessToken, now.Add(life), life
	}
	if exp := expClaim(t.AccessToken); exp > now.Unix() {
		e := time.Unix(exp, 0)
		return t.AccessToken, e, e.Sub(now)
	}
	return t.AccessToken, now.Add(time.Minute), time.Minute
}

// looksLikeJWT reports whether tok has a JWT's three segments, as an
// IDTOKEN does; htcondor-api's opaque tokens start with ory_.
func looksLikeJWT(tok string) bool {
	return !strings.HasPrefix(tok, "ory_") && strings.Count(tok, ".") == 2
}

// expClaim reads a JWT's exp without verifying it; 0 when it has none.
func expClaim(tok string) int64 {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return 0
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return 0
	}
	var c struct {
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(b, &c) != nil {
		return 0
	}
	return c.Exp
}
