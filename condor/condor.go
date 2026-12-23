// Package condor is how backends reach HTCondor: the schedd, acting as a
// local user, and the htcondordb mirror of the schedd's queue and history.
//
// Every call the server makes on a user's behalf carries that user's token
// and nothing that identifies the server process itself, so the schedd
// authorizes and records the user, never the service account.
package condor

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/htcondor/cedar/security"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/webapi/dbmirror"

	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
	"github.com/bbockelm/htcondor-iri/issuer"
)

// Credentials produces the tokens the server presents to HTCondor.
type Credentials interface {
	// UserToken returns a token that the schedd maps to localUser.
	UserToken(ctx context.Context, localUser string) (string, error)
	// ServiceToken returns a token for the server's own account, used only
	// for reads that are not on behalf of a user (htcondordb, status).
	ServiceToken(ctx context.Context) (string, error)
}

// MethodRestricter is implemented by Credentials whose tokens only some
// authentication methods can present. Conn then offers exactly those.
type MethodRestricter interface {
	AuthMethods() []security.AuthMethod
}

// Conn is a backend's handle on one schedd and its htcondordb mirror.
// It is safe for concurrent use.
type Conn struct {
	cfg    *config.Config
	creds  Credentials
	schedd *htcondor.Schedd
	coll   *htcondor.Collector
	mirror *dbmirror.Locator

	scheddName string

	// Gates around schedd and htcondordb calls; nil lets every call through.
	scheddGate, mirrorGate *ratelimit.Gate

	mu sync.Mutex
}

// Options configures New.
type Options struct {
	// Config is the HTCondor configuration; SEC_* client settings come
	// from it.
	Config *config.Config
	// Credentials mints user and service tokens.
	Credentials Credentials
	// ScheddName and ScheddAddress pick the schedd. With an address the
	// collector is not asked. With neither, the collector's only (or
	// local) schedd is used.
	ScheddName    string
	ScheddAddress string
	// Collector is the collector to locate the schedd and htcondordb
	// through; nil means COLLECTOR_HOST.
	Collector *htcondor.Collector
	// HTCondorDBAddress, when set, is htcondordb's address; otherwise it
	// is located through the collector.
	HTCondorDBAddress string
	// ScheddGate and MirrorGate bound the calls made to the schedd and to
	// htcondordb (see EnterSchedd and MirrorGate). nil: no bound.
	ScheddGate, MirrorGate *ratelimit.Gate
}

// New returns a Conn. It does not contact anything; the schedd is located
// on first use.
func New(o Options) (*Conn, error) {
	if o.Credentials == nil {
		return nil, errors.New("condor: Credentials is required")
	}
	if o.Config == nil {
		return nil, errors.New("condor: Config is required")
	}
	c := &Conn{cfg: o.Config, creds: o.Credentials, coll: o.Collector, scheddGate: o.ScheddGate, mirrorGate: o.MirrorGate}
	if c.coll == nil {
		host, _ := o.Config.Get("COLLECTOR_HOST")
		if host == "" && o.ScheddAddress == "" {
			return nil, errors.New("condor: COLLECTOR_HOST is not set and no schedd address was given")
		}
		if host != "" {
			c.coll = htcondor.NewCollector(host)
		}
	}
	if o.ScheddAddress != "" {
		c.schedd = htcondor.NewSchedd(o.ScheddName, o.ScheddAddress)
	} else {
		c.scheddName = o.ScheddName
	}
	// Several htcondordb mirrors may advertise to one collector; the
	// locator picks the one on the schedd's host.
	mopts := dbmirror.Options{TokenSource: o.Credentials.ServiceToken, ScheddAddress: c.scheddAddress}
	if o.HTCondorDBAddress != "" {
		mopts.Address = o.HTCondorDBAddress
	}
	if c.coll != nil || o.HTCondorDBAddress != "" {
		c.mirror = dbmirror.NewLocatorWithOptions(c.coll, o.Config, mopts)
	}
	return c, nil
}

// Schedd returns the schedd, locating it through the collector the first
// time. A failed lookup is not cached.
func (c *Conn) Schedd(ctx context.Context) (*htcondor.Schedd, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.schedd != nil {
		return c.schedd, nil
	}
	if c.coll == nil {
		return nil, errors.New("condor: no collector to locate the schedd through")
	}
	sctx, err := c.AsServiceToCollector(ctx)
	if err != nil {
		return nil, err
	}
	loc, err := c.coll.LocateDaemon(sctx, htcondor.DaemonSchedd, c.scheddName)
	if err != nil {
		return nil, fmt.Errorf("locating schedd %q: %w", c.scheddName, err)
	}
	c.schedd = htcondor.NewSchedd(loc.Name, loc.Address)
	return c.schedd, nil
}

// scheddAddress is the schedd's address, locating the schedd if it has not
// been yet; "" when it cannot be located.
func (c *Conn) scheddAddress() string {
	ctx, cancel := context.WithTimeout(context.Background(), scheddLookupTimeout)
	defer cancel()
	s, err := c.Schedd(ctx)
	if err != nil {
		return ""
	}
	return s.Address()
}

// scheddLookupTimeout bounds the schedd lookup scheddAddress makes.
const scheddLookupTimeout = 10 * time.Second

// SetGates sets the gates New takes as ScheddGate and MirrorGate. Call it
// before the Conn is used.
func (c *Conn) SetGates(schedd, mirror *ratelimit.Gate) {
	c.scheddGate, c.mirrorGate = schedd, mirror
}

// EnterSchedd waits for room for one schedd operation (a submit, query,
// action or file transfer, however many commands it takes) and returns
// the function that ends it. Backends call it around every operation on
// a user's behalf; a refusal is a *ratelimit.BusyError.
func (c *Conn) EnterSchedd(ctx context.Context) (done func(), err error) {
	return c.scheddGate.Enter(ctx)
}

// MirrorGate is the gate around htcondordb calls: whoever reads through
// Mirror enters it for each read. nil: no bound.
func (c *Conn) MirrorGate() *ratelimit.Gate { return c.mirrorGate }

// Collector returns the collector the schedd and htcondordb are located
// through, or nil when the schedd is reached by address alone.
func (c *Conn) Collector() *htcondor.Collector { return c.coll }

// Mirror returns the htcondordb locator, or nil when none is configured.
func (c *Conn) Mirror() *dbmirror.Locator { return c.mirror }

// AsUser returns ctx carrying a client security configuration that
// presents localUser's token. FS is never offered: if it were offered
// first, the schedd would map the connection to the server's own uid.
func (c *Conn) AsUser(ctx context.Context, localUser string) (context.Context, error) {
	if localUser == "" {
		return nil, errors.New("condor: no local user")
	}
	tok, err := c.creds.UserToken(ctx, localUser)
	if err != nil {
		return nil, fmt.Errorf("token for %s: %w", localUser, err)
	}
	return c.withToken(ctx, tok)
}

// AsService is AsUser for the server's own account.
func (c *Conn) AsService(ctx context.Context) (context.Context, error) {
	tok, err := c.creds.ServiceToken(ctx)
	if err != nil {
		return nil, fmt.Errorf("service token: %w", err)
	}
	return c.withToken(ctx, tok)
}

// AsServiceToCollector is AsService for a collector query (a locate, an
// ad query, htcondordb discovery): the token is offered, and
// authentication is required only as SEC_CLIENT_AUTHENTICATION says,
// since a pool's collector may answer queries without any (the OSPool's
// offers no method for them). Commands to the schedd keep AsService.
func (c *Conn) AsServiceToCollector(ctx context.Context) (context.Context, error) {
	tok, err := c.creds.ServiceToken(ctx)
	if err != nil {
		return nil, fmt.Errorf("service token: %w", err)
	}
	base, err := htcondor.GetSecurityConfig(c.cfg, 0, "CLIENT")
	if err != nil {
		return nil, err
	}
	return c.withTokenAuth(ctx, tok, base.Authentication)
}

func (c *Conn) withToken(ctx context.Context, tok string) (context.Context, error) {
	return c.withTokenAuth(ctx, tok, security.SecurityRequired)
}

// withTokenAuth is withToken at the authentication level auth.
func (c *Conn) withTokenAuth(ctx context.Context, tok string, auth security.SecurityLevel) (context.Context, error) {
	sec, err := htcondor.NewClientSecurityConfigWithConfig(ctx, c.cfg, tok, "", 0, "CLIENT", nil)
	if err != nil {
		return nil, err
	}
	if m, ok := c.creds.(MethodRestricter); ok {
		// The credential names its own method (SCITOKENS for the
		// off-host issuer), whatever this host's SEC_CLIENT_* list
		// says. Its TLS trust anchors come from AUTH_SSL_CLIENT_*.
		sec.AuthMethods = m.AuthMethods()
		htcondor.ApplySSLClientTrust(c.cfg, sec)
	}
	sec.AuthMethods = TokenOnly(sec.AuthMethods)
	if len(sec.AuthMethods) == 0 {
		return nil, errors.New("condor: no token authentication method left to offer")
	}
	sec.Authentication = auth
	return htcondor.WithSecurityConfig(ctx, sec), nil
}

// TokenOnly returns ms without the methods that identify the calling
// process rather than the presented token (FS, and CLAIMTOBE/NONE).
func TokenOnly(ms []security.AuthMethod) []security.AuthMethod {
	out := make([]security.AuthMethod, 0, len(ms))
	for _, m := range ms {
		switch m {
		case security.AuthFS, security.AuthClaimToBe, security.AuthNone:
			continue
		}
		out = append(out, m)
	}
	return out
}

// IDTokens mints IDTOKENs signed with the pool's signing key, for the
// co-located topology. The key is read once (LoadKey, or the first mint)
// and kept in memory, so a server that has given up root keeps minting.
type IDTokens struct {
	// KeyDir is SEC_TOKEN_POOL_SIGNING_KEY's directory (SEC_PASSWORD_DIRECTORY).
	KeyDir string
	// KeyID is the key's name in KeyDir, normally POOL.
	KeyID string
	// Issuer is TRUST_DOMAIN.
	Issuer string
	// UIDDomain is appended to the local user to form the subject.
	UIDDomain string
	// ServiceUser is the server's own local account.
	ServiceUser string
	// Lifetime of each token; a cached token is reused until less than a
	// fifth of it remains. Default 20 minutes.
	Lifetime time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	mu    sync.Mutex
	key   []byte // the unscrambled signing key, once read
	cache map[string]cachedToken
}

type cachedToken struct {
	tok string
	exp time.Time
}

// AuthMethods implements MethodRestricter: an IDTOKEN authenticates only
// through IDTOKENS. Offering more loses on a daemon that lists another
// method first, as an HTCondor-CE's schedd lists SCITOKENS: the daemon
// picks that method, the client has nothing for it, and the connection
// falls through to an anonymous SSL mapping.
func (t *IDTokens) AuthMethods() []security.AuthMethod {
	return []security.AuthMethod{security.AuthToken}
}

// UserToken implements Credentials. It refuses the names the off-host
// issuer refuses (issuer.CheckUser) and the server\'s own account.
func (t *IDTokens) UserToken(_ context.Context, localUser string) (string, error) {
	if err := issuer.CheckUser(localUser); err != nil {
		return "", err
	}
	if localUser == t.ServiceUser {
		return "", fmt.Errorf("condor: %q is the server's own account, not a user", localUser)
	}
	return t.mint(localUser)
}

// ServiceToken implements Credentials.
func (t *IDTokens) ServiceToken(_ context.Context) (string, error) {
	if t.ServiceUser == "" {
		return "", errors.New("condor: IDTokens.ServiceUser is not set")
	}
	return t.mint(t.ServiceUser)
}

func (t *IDTokens) mint(localUser string) (string, error) {
	now := time.Now
	if t.Now != nil {
		now = t.Now
	}
	life := t.Lifetime
	if life <= 0 {
		life = 20 * time.Minute
	}
	n := now()
	t.mu.Lock()
	defer t.mu.Unlock()
	if c, ok := t.cache[localUser]; ok && c.exp.Sub(n) > life/5 {
		return c.tok, nil
	}
	if err := t.loadKeyLocked(); err != nil {
		return "", err
	}
	sub := localUser + "@" + t.UIDDomain
	exp := n.Add(life)
	tok, err := signIDToken(t.key, t.keyID(), sub, t.Issuer, n.Unix(), exp.Unix(), "")
	if err != nil {
		return "", fmt.Errorf("minting IDTOKEN for %s: %w", sub, err)
	}
	if t.cache == nil {
		t.cache = map[string]cachedToken{}
	}
	t.cache[localUser] = cachedToken{tok: tok, exp: exp}
	return tok, nil
}

// IDTokensFromConfig fills an IDTokens from SEC_PASSWORD_DIRECTORY,
// TRUST_DOMAIN and UID_DOMAIN.
func IDTokensFromConfig(cfg *config.Config, serviceUser string) (*IDTokens, error) {
	get := func(k string) string { v, _ := cfg.Get(k); return v }
	t := &IDTokens{
		KeyDir:      get("SEC_PASSWORD_DIRECTORY"),
		Issuer:      get("TRUST_DOMAIN"),
		UIDDomain:   get("UID_DOMAIN"),
		ServiceUser: serviceUser,
	}
	if t.KeyDir == "" || t.Issuer == "" || t.UIDDomain == "" {
		return nil, fmt.Errorf("condor: SEC_PASSWORD_DIRECTORY=%q TRUST_DOMAIN=%q UID_DOMAIN=%q: all three are needed to mint IDTOKENs",
			t.KeyDir, t.Issuer, t.UIDDomain)
	}
	return t, nil
}
