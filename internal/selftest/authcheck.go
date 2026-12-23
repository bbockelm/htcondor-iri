package selftest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/auth/amsc"
	"github.com/bbockelm/htcondor-iri/auth/htcapi"
	"github.com/bbockelm/htcondor-iri/auth/jwtauth"
	"github.com/bbockelm/htcondor-iri/internal/config"
)

// SkewWarn is the clock difference with an issuer above which the check
// warns; above the provider's leeway it fails.
const SkewWarn = 5 * time.Second

func checkAuth(ctx context.Context, r *Report, e *Env) {
	cfg := e.Config
	if len(cfg.AuthProviders) == 0 {
		r.Warn("auth", "providers", "configure IRI_AUTH_PROVIDERS", "no authentication provider: every operation that needs a token answers 401")
		return
	}
	for _, p := range cfg.AuthProviders {
		checkProvider(ctx, r, e, p)
	}
}

func checkProvider(ctx context.Context, r *Report, e *Env, p config.AuthProvider) {
	g := "auth"
	name := p.Name
	knob := func(s string) string { v, _ := e.Config.Param(p.Knob(s)); return v }
	single := func(n string) (string, bool) {
		if strings.EqualFold(n, "IRI_AUTH_PROVIDERS") {
			return p.Name, true
		}
		return e.Config.Param(n)
	}
	fix, parsed := "fix the provider's knobs and its mapfile "+p.Mapfile, "mapfile "+p.Mapfile+" parses"
	switch p.Type {
	case config.AuthAmscKeycard:
		fix, parsed = "fix the provider's knobs and its project map "+p.ProjectMap, "project map "+p.ProjectMap+" parses"
	case config.AuthHTCondorAPI:
		fix, parsed = "fix the provider's knobs", "its knobs parse"
	}
	if _, err := auth.FromConfig(single); err != nil {
		r.Fail(g, name+"/config", fix, "%v", err)
		return
	}
	r.Pass(g, name+"/config", "%s provider; %s", p.Type, parsed)

	timeout := amsc.DefaultHTTPTimeout
	if v := knob("HTTP_TIMEOUT"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
			timeout = time.Duration(f * float64(time.Second))
		}
	}
	mk := e.HTTPClient
	if mk == nil {
		mk = jwtauth.HTTPClient
	}
	client, err := mk(knob("CA_FILE"), timeout)
	if err != nil {
		r.Fail(g, name+"/config", "fix "+p.Knob("CA_FILE"), "%v", err)
		return
	}
	leeway := jwtauth.DefaultLeeway
	if v := knob("LEEWAY"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 {
			leeway = time.Duration(f * float64(time.Second))
		}
	}

	if p.Type == config.AuthHTCondorAPI {
		checkHTCondorAPI(ctx, r, e, p, client, knob("WHOAMI_URL"), leeway)
		return
	}

	jwksURL := knob("JWKS_URL")
	discURL := knob("DISCOVERY_URL")
	if discURL == "" && jwksURL == "" {
		discURL = strings.TrimRight(p.Issuer, "/") + "/.well-known/openid-configuration"
	}
	var date time.Time
	if discURL != "" {
		var d jwtauth.Discovery
		hdr, err := getJSON(ctx, e, client, discURL, &d)
		if err != nil {
			r.Fail(g, name+"/discovery", "the server must reach the issuer over HTTPS; check the URL, proxies and "+p.Knob("CA_FILE"),
				"discovery document %s: %v", discURL, err)
			return
		}
		date = parseDate(hdr)
		switch {
		case d.Issuer != "" && d.Issuer != p.Issuer:
			r.Fail(g, name+"/discovery", "set "+p.Knob("ISSUER")+" to the issuer's own iss value",
				"the discovery document names issuer %q, not %q: every token would be refused", d.Issuer, p.Issuer)
		default:
			r.Pass(g, name+"/discovery", "%s answers", discURL)
		}
		if jwksURL == "" {
			jwksURL = d.JWKSURI
		}
		if jwksURL == "" {
			r.Fail(g, name+"/jwks", "set "+p.Knob("JWKS_URL"), "the discovery document has no jwks_uri")
			return
		}
	}
	var set jose.JSONWebKeySet
	hdr, err := getJSON(ctx, e, client, jwksURL, &set)
	if err != nil {
		r.Fail(g, name+"/jwks", "the server must reach the issuer's key set; check "+p.Knob("JWKS_URL")+" and "+p.Knob("CA_FILE"),
			"key set %s: %v", jwksURL, err)
		return
	}
	if date.IsZero() {
		date = parseDate(hdr)
	}
	n := 0
	for _, k := range set.Keys {
		if (k.Use == "" || k.Use == "sig") && k.Valid() {
			n++
		}
	}
	if n == 0 {
		r.Fail(g, name+"/jwks", "the issuer must publish its signing keys", "key set %s holds no usable signing key", jwksURL)
	} else {
		r.Pass(g, name+"/jwks", "%s holds %d signing keys", jwksURL, n)
	}

	checkClock(r, e, name, date, leeway)
}

// checkHTCondorAPI checks an htcondor_api provider, which reads
// htcondor-api's authorization server metadata (RFC 8414) and its whoami,
// and no discovery document or key set.
func checkHTCondorAPI(ctx context.Context, r *Report, e *Env, p config.AuthProvider, client *http.Client, whoamiURL string, leeway time.Duration) {
	g, name := "auth", p.Name
	hp, err := htcapi.New(htcapi.Config{Name: p.Name, Issuer: p.Issuer, WhoamiURL: whoamiURL, HTTPClient: client})
	if err != nil {
		r.Fail(g, name+"/config", "fix "+p.Knob("ISSUER"), "%v", err)
		return
	}
	metaURL := hp.MetadataURL()
	var m htcapi.Metadata
	hdr, err := getJSON(ctx, e, client, metaURL, &m)
	if err != nil {
		r.Fail(g, name+"/metadata", "the server must reach htcondor-api over HTTPS; check "+p.Knob("ISSUER")+", proxies and "+p.Knob("CA_FILE"),
			"authorization server metadata %s: %v", metaURL, err)
		return
	}
	switch {
	case strings.TrimRight(m.Issuer, "/") != strings.TrimRight(p.Issuer, "/"):
		r.Fail(g, name+"/metadata", "set "+p.Knob("ISSUER")+" to htcondor-api's HTTP_API_OAUTH2_ISSUER",
			"the metadata at %s names issuer %q, not %q", metaURL, m.Issuer, p.Issuer)
	case m.AuthorizationEndpoint == "" || m.TokenEndpoint == "":
		r.Fail(g, name+"/metadata", "enable htcondor-api's OAuth2 server",
			"the metadata at %s names no authorization_endpoint or token_endpoint: no browser can log in", metaURL)
	default:
		r.Pass(g, name+"/metadata", "%s answers", metaURL)
	}

	// Without a token, htcondor-api's whoami answers authenticated false;
	// a proxy in front of it may answer 401 instead.
	var w struct {
		Authenticated *bool `json:"authenticated"`
	}
	var st statusError
	_, err = getJSON(ctx, e, client, hp.WhoamiURL(), &w)
	switch {
	case errors.As(err, &st) && int(st) == http.StatusUnauthorized:
		r.Pass(g, name+"/whoami", "%s answers 401 without a token", hp.WhoamiURL())
	case err == nil && w.Authenticated != nil:
		r.Pass(g, name+"/whoami", "%s answers", hp.WhoamiURL())
	default:
		if err == nil {
			err = errors.New("the answer has no authenticated field")
		}
		r.Fail(g, name+"/whoami", "check "+p.Knob("WHOAMI_URL")+" (default <ISSUER>/api/v1/whoami)",
			"whoami %s: %v: no login can name its user", hp.WhoamiURL(), err)
	}

	checkClock(r, e, name, parseDate(hdr), leeway)
}

// checkClock compares this host's clock with date, the issuer's Date
// header.
func checkClock(r *Report, e *Env, name string, date time.Time, leeway time.Duration) {
	g := "auth"
	if date.IsZero() {
		r.Skip(g, name+"/clock", "the issuer sent no Date header")
		return
	}
	skew := e.Now().Sub(date).Round(time.Second)
	abs := skew
	if abs < 0 {
		abs = -abs
	}
	// Date has one-second resolution.
	switch {
	case abs > leeway+time.Second:
		r.Fail(g, name+"/clock", "synchronize this host's clock (chronyd, ntpd)",
			"this host's clock is %s off the issuer's, beyond the %s leeway: fresh tokens look expired or not yet valid", skew, leeway)
	case abs > SkewWarn:
		r.Warn(g, name+"/clock", "synchronize this host's clock (chronyd, ntpd)", "this host's clock is %s off the issuer's (leeway %s)", skew, leeway)
	default:
		r.Pass(g, name+"/clock", "clock within %s of the issuer's", max(abs, time.Second))
	}
}

// getJSON fetches url into out and returns the response headers.
func getJSON(ctx context.Context, e *Env, c *http.Client, url string, out any) (http.Header, error) {
	tctx, cancel := e.timeout(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(tctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.Header, err
	}
	if resp.StatusCode != http.StatusOK {
		return resp.Header, statusError(resp.StatusCode)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return resp.Header, fmt.Errorf("not JSON: %w", err)
	}
	return resp.Header, nil
}

// statusError is an answer other than 200.
type statusError int

func (s statusError) Error() string { return fmt.Sprintf("HTTP status %d", int(s)) }

func parseDate(h http.Header) time.Time {
	if h == nil {
		return time.Time{}
	}
	t, err := http.ParseTime(h.Get("Date"))
	if err != nil {
		return time.Time{}
	}
	return t
}
