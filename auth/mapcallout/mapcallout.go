// Package mapcallout maps a verified token's identity to a local account
// by asking a site's mapping service over HTTPS.
//
// The server POSTs a JSON object to the configured URL:
//
//	{"provider": "cilogon",
//	 "issuer":   "https://cilogon.org",
//	 "subject":  "http://cilogon.org/serverA/users/1234",
//	 "claims":   {"email": "alice@example.edu"}}
//
// claims holds only the claims the configuration lists, and only those the
// token carries; the token itself is never sent. With a token file
// configured the request carries "Authorization: Bearer <file contents>".
//
// The service answers 200 with {"user": "alice"} to map the identity, or
// {"user": null} when it maps to no account. Other members are ignored.
// Any other answer (another status, a redirect, a body that is not such an
// object, an oversized body, a name that is not a plain local account
// name) and any transport error or timeout is an error: the caller is
// refused and the answer is not cached. Mapped and unmapped answers are
// cached for their own TTLs; concurrent lookups of one identity share one
// request.
package mapcallout

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/bbockelm/htcondor-iri/internal/reload"
	"github.com/bbockelm/htcondor-iri/issuer"
)

// Defaults and limits.
const (
	DefaultTimeout          = 5 * time.Second
	DefaultCacheTTL         = 5 * time.Minute
	DefaultNegativeCacheTTL = time.Minute
	// MaxResponseBytes bounds the service's answer.
	MaxResponseBytes = 64 << 10
	// MaxTokenFileBytes bounds the bearer credential file.
	MaxTokenFileBytes = 16 << 10
	// MaxCacheEntries bounds the cache; when it is full, expired entries
	// are dropped first, then arbitrary ones.
	MaxCacheEntries = 10000
)

// Errors.
var (
	// ErrService: the mapping service could not be asked, or gave an
	// answer outside the contract.
	ErrService = errors.New("mapping service failed")
	// ErrBadUser: the service answered with a name that is not a plain
	// local account name, or one no request may act as.
	ErrBadUser = errors.New("mapping service returned an unusable account name")
)

// Config configures a Client.
type Config struct {
	// Provider is the authentication provider's name, sent as "provider".
	Provider string
	// URL is the mapping service; it must be https.
	URL string
	// TokenFile, when set, holds the bearer credential sent to the
	// service. It is read now, and reread when its modification time or
	// size changes. It must not be accessible to other users (no "other"
	// permission bits).
	TokenFile string
	// Claims are the token claims sent beside issuer and subject, when
	// the token carries them.
	Claims []string
	// Timeout bounds one request, connection included (zero: 5 s).
	Timeout time.Duration
	// CacheTTL is how long a mapped answer is kept (zero: 5 minutes;
	// negative: not cached).
	CacheTTL time.Duration
	// NegativeCacheTTL is how long an unmapped answer is kept (zero: 1
	// minute; negative: not cached).
	NegativeCacheTTL time.Duration
	// HTTPClient makes the requests. Nil means one with Timeout that
	// trusts the system roots. Redirects are never followed, whatever
	// the client says.
	HTTPClient *http.Client
	Logger     *slog.Logger
	Now        func() time.Time
}

// Client asks the mapping service. It is safe for concurrent use.
type Client struct {
	cfg   Config
	url   string
	http  *http.Client
	token *reload.File[string]
	log   *slog.Logger
	now   func() time.Time

	group singleflight.Group
	mu    sync.Mutex
	cache map[string]entry
}

type entry struct {
	user    string // empty: no mapping
	expires time.Time
}

// New returns a Client. It checks the URL and reads the token file now; it
// does not contact the service.
func New(cfg Config) (*Client, error) {
	u, err := url.Parse(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("mapping URL: %w", err)
	}
	if u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("mapping URL %q: must be an https URL", cfg.URL)
	}
	if u.User != nil {
		return nil, fmt.Errorf("mapping URL: must not carry credentials; use a token file")
	}
	if u.Fragment != "" {
		return nil, fmt.Errorf("mapping URL %q: must not have a fragment", cfg.URL)
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	if cfg.CacheTTL == 0 {
		cfg.CacheTTL = DefaultCacheTTL
	}
	if cfg.NegativeCacheTTL == 0 {
		cfg.NegativeCacheTTL = DefaultNegativeCacheTTL
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	hc := &http.Client{}
	if cfg.HTTPClient != nil {
		*hc = *cfg.HTTPClient
	}
	hc.Timeout = cfg.Timeout
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c := &Client{
		cfg:   cfg,
		url:   u.String(),
		http:  hc,
		log:   cfg.Logger,
		now:   cfg.Now,
		cache: map[string]entry{},
	}
	if cfg.TokenFile != "" {
		c.token, err = reload.New(cfg.TokenFile, loadToken)
		if err != nil {
			return nil, fmt.Errorf("mapping token file: %w", err)
		}
	}
	return c, nil
}

// URL returns the mapping service's URL.
func (c *Client) URL() string { return c.url }

// request is the body POSTed to the service.
type request struct {
	Provider string         `json:"provider"`
	Issuer   string         `json:"issuer"`
	Subject  string         `json:"subject"`
	Claims   map[string]any `json:"claims"`
}

// Select returns the claims of claims the service is sent (the
// configured MAPPING_CLAIMS), never nil.
func (c *Client) Select(claims map[string]any) map[string]any {
	out := map[string]any{}
	for _, name := range c.cfg.Claims {
		if v, ok := claims[name]; ok {
			out[name] = v
		}
	}
	return out
}

// Map asks the service for the local account of the verified identity
// (iss, subject); claims is the token's whole verified payload, from
// which the configured claims are taken. It returns the account and true,
// "" and false when the service maps the identity to no account, or an
// error. Every error but ctx's own is logged. A caller whose ctx ends
// stops waiting; the request continues for the others.
func (c *Client) Map(ctx context.Context, iss, subject string, claims map[string]any) (string, bool, error) {
	req := request{Provider: c.cfg.Provider, Issuer: iss, Subject: subject, Claims: c.Select(claims)}
	// encoding/json writes map keys sorted, so equal identities give
	// equal bodies; the body is the cache key.
	body, err := json.Marshal(req)
	if err != nil {
		return "", false, fmt.Errorf("%w: encoding the request: %v", ErrService, err)
	}
	key := string(body)
	if e, ok := c.cached(key); ok {
		return e.user, e.user != "", nil
	}
	ch := c.group.DoChan(key, func() (any, error) {
		if e, ok := c.cached(key); ok {
			return e.user, nil
		}
		// The request is shared by every caller waiting on this key, so
		// it is bounded by the timeout only, not by the first caller's
		// cancellation.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.cfg.Timeout)
		defer cancel()
		user, err := c.ask(rctx, body)
		if err != nil {
			return "", err
		}
		c.store(key, user)
		return user, nil
	})
	var res singleflight.Result
	select {
	case res = <-ch:
	case <-ctx.Done():
		return "", false, ctx.Err()
	}
	if res.Err != nil {
		c.log.ErrorContext(ctx, "mapping service: refusing the caller",
			"provider", c.cfg.Provider, "url", c.url, "issuer", iss, "subject", subject, "error", res.Err)
		return "", false, res.Err
	}
	user := res.Val.(string)
	return user, user != "", nil
}

func (c *Client) ask(ctx context.Context, body []byte) (string, error) {
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrService, err)
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Accept", "application/json")
	if c.token != nil {
		tok, err := c.token.Get()
		if err != nil {
			return "", fmt.Errorf("%w: token file: %v", ErrService, err)
		}
		hreq.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := c.http.Do(hreq)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrService, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return "", fmt.Errorf("%w: reading the answer: %v", ErrService, err)
	}
	if resp.StatusCode != http.StatusOK {
		hint := ""
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			hint = " (the service refused the server's credential)"
		}
		return "", fmt.Errorf("%w: status %d%s", ErrService, resp.StatusCode, hint)
	}
	if len(b) > MaxResponseBytes {
		return "", fmt.Errorf("%w: answer larger than %d bytes", ErrService, MaxResponseBytes)
	}
	return parseAnswer(b)
}

// parseAnswer reads {"user": "<name>"} or {"user": null}.
func parseAnswer(b []byte) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	var obj map[string]json.RawMessage
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return "", fmt.Errorf("%w: the answer is not a JSON object", ErrService)
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", fmt.Errorf("%w: data after the answer's JSON object", ErrService)
	}
	raw, ok := obj["user"]
	if !ok {
		return "", fmt.Errorf("%w: the answer has no \"user\" member", ErrService)
	}
	if string(raw) == "null" {
		return "", nil
	}
	var user string
	if err := json.Unmarshal(raw, &user); err != nil {
		return "", fmt.Errorf("%w: \"user\" is neither a string nor null", ErrService)
	}
	if err := issuer.CheckUser(user); err != nil {
		return "", fmt.Errorf("%w: %q", ErrBadUser, user)
	}
	return user, nil
}

func (c *Client) cached(key string) (entry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.cache[key]
	if !ok {
		return entry{}, false
	}
	if !c.now().Before(e.expires) {
		delete(c.cache, key)
		return entry{}, false
	}
	return e, true
}

func (c *Client) store(key, user string) {
	ttl := c.cfg.CacheTTL
	if user == "" {
		ttl = c.cfg.NegativeCacheTTL
	}
	if ttl <= 0 {
		return
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.cache) >= MaxCacheEntries {
		for k, e := range c.cache {
			if !now.Before(e.expires) {
				delete(c.cache, k)
			}
		}
		for k := range c.cache {
			if len(c.cache) < MaxCacheEntries {
				break
			}
			delete(c.cache, k)
		}
	}
	c.cache[key] = entry{user: user, expires: now.Add(ttl)}
}

// cacheLen is the number of cached answers, expired ones included.
func (c *Client) cacheLen() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.cache)
}

// loadToken reads a bearer credential: the file's contents without
// surrounding white space, non-empty, printable ASCII without spaces, and
// the file not accessible to other users.
func loadToken(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	if st.Mode().Perm()&0o007 != 0 {
		return "", fmt.Errorf("%s: mode %04o lets other users at it; remove the \"other\" permissions", path, st.Mode().Perm())
	}
	b, err := io.ReadAll(io.LimitReader(f, MaxTokenFileBytes+1))
	if err != nil {
		return "", err
	}
	if len(b) > MaxTokenFileBytes {
		return "", fmt.Errorf("%s: larger than %d bytes", path, MaxTokenFileBytes)
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", fmt.Errorf("%s: empty", path)
	}
	for i := 0; i < len(tok); i++ {
		if tok[i] <= ' ' || tok[i] >= 0x7f {
			return "", fmt.Errorf("%s: the credential must be one line of printable ASCII without spaces", path)
		}
	}
	return tok, nil
}
