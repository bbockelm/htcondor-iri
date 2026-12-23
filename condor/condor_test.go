package condor

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/security"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"

	"github.com/bbockelm/htcondor-iri/internal/collectortest"
)

func TestTokenOnlyDropsProcessIdentity(t *testing.T) {
	in := []security.AuthMethod{security.AuthFS, security.AuthIDTokens, security.AuthClaimToBe,
		security.AuthSciTokens, security.AuthNone, security.AuthSSL}
	got := TokenOnly(in)
	want := []security.AuthMethod{security.AuthIDTokens, security.AuthSciTokens, security.AuthSSL}
	if !slices.Equal(got, want) {
		t.Fatalf("TokenOnly = %v, want %v", got, want)
	}
}

func jwtClaims(t *testing.T, tok string) map[string]any {
	t.Helper()
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %q", tok)
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestIDTokensMintAndCache(t *testing.T) {
	dir := t.TempDir()
	if err := security.GeneratePoolSigningKey(filepath.Join(dir, "POOL")); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	it := &IDTokens{KeyDir: dir, Issuer: "pool.example", UIDDomain: "example", ServiceUser: "htcondor-iri",
		Lifetime: 10 * time.Minute, Now: func() time.Time { return now }}
	ctx := context.Background()

	a1, err := it.UserToken(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	c := jwtClaims(t, a1)
	if c["sub"] != "alice@example" || c["iss"] != "pool.example" {
		t.Fatalf("claims = %v", c)
	}
	if exp, _ := c["exp"].(float64); int64(exp) != now.Add(10*time.Minute).Unix() {
		t.Fatalf("exp = %v", c["exp"])
	}

	b, err := it.UserToken(ctx, "bob")
	if err != nil {
		t.Fatal(err)
	}
	if jwtClaims(t, b)["sub"] != "bob@example" {
		t.Fatal("bob's token names someone else")
	}

	now = now.Add(7 * time.Minute) // 3 minutes left: more than a fifth
	if a2, _ := it.UserToken(ctx, "alice"); a2 != a1 {
		t.Fatal("token not reused while fresh")
	}
	now = now.Add(2 * time.Minute) // 1 minute left: less than a fifth
	a3, _ := it.UserToken(ctx, "alice")
	if a3 == a1 {
		t.Fatal("token reused past its refresh point")
	}

	s, err := it.ServiceToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if jwtClaims(t, s)["sub"] != "htcondor-iri@example" {
		t.Fatal("service token subject")
	}
}

func TestIDTokensOfferOnlyTOKEN(t *testing.T) {
	var creds Credentials = &IDTokens{}
	m, ok := creds.(MethodRestricter)
	if !ok {
		t.Fatal("IDTokens does not limit the methods it is offered with")
	}
	if got := m.AuthMethods(); !slices.Equal(got, []security.AuthMethod{security.AuthToken}) {
		t.Fatalf("AuthMethods = %v, want [TOKEN]", got)
	}
}

// restrictedCreds is a Credentials that presents its tokens over SCITOKENS
// only, as the off-host issuer does.
type restrictedCreds struct{ methods []security.AuthMethod }

func (restrictedCreds) UserToken(_ context.Context, u string) (string, error) { return "tok-" + u, nil }
func (restrictedCreds) ServiceToken(context.Context) (string, error)          { return "tok-svc", nil }
func (r restrictedCreds) AuthMethods() []security.AuthMethod                  { return r.methods }

func TestMethodRestricterReplacesConfiguredMethods(t *testing.T) {
	cfg, err := config.NewFromReader(strings.NewReader(
		"SEC_CLIENT_AUTHENTICATION_METHODS = FS, IDTOKENS\n" +
			"AUTH_SSL_CLIENT_CAFILE = /etc/iri/ca.pem\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		methods []security.AuthMethod
		want    []security.AuthMethod
	}{
		{"scitokens", []security.AuthMethod{security.AuthSciTokens}, []security.AuthMethod{security.AuthSciTokens}},
		// FS is dropped even when the credential asks for it.
		{"fs dropped", []security.AuthMethod{security.AuthFS, security.AuthSciTokens}, []security.AuthMethod{security.AuthSciTokens}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := New(Options{Config: cfg, Credentials: restrictedCreds{tc.methods}, ScheddAddress: "<127.0.0.1:9618>"})
			if err != nil {
				t.Fatal(err)
			}
			ctx, err := c.AsUser(context.Background(), "alice")
			if err != nil {
				t.Fatal(err)
			}
			sec, ok := htcondor.GetSecurityConfigFromContext(ctx)
			if !ok {
				t.Fatal("no security config in the context")
			}
			if !slices.Equal(sec.AuthMethods, tc.want) {
				t.Errorf("methods = %v, want %v", sec.AuthMethods, tc.want)
			}
			if sec.Token != "tok-alice" || sec.CAFile != "/etc/iri/ca.pem" || sec.Authentication != security.SecurityRequired {
				t.Errorf("token %q cafile %q authentication %v", sec.Token, sec.CAFile, sec.Authentication)
			}
		})
	}
	// Only FS asked for: nothing is left to offer, and AsUser refuses.
	c, err := New(Options{Config: cfg, Credentials: restrictedCreds{[]security.AuthMethod{security.AuthFS}}, ScheddAddress: "<127.0.0.1:9618>"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.AsUser(context.Background(), "alice"); err == nil {
		t.Error("AsUser offered FS")
	}
}

// TestCollectorQueryAuthenticationFollowsConfig: the schedd is located with
// the service token offered, at the configured client authentication
// level, since a collector may answer queries without authentication;
// requests as a user or as the service still require it.
func TestCollectorQueryAuthenticationFollowsConfig(t *testing.T) {
	for _, tc := range []struct {
		conf string
		want security.SecurityLevel
	}{
		{"SEC_CLIENT_AUTHENTICATION = OPTIONAL\n", security.SecurityOptional},
		{"SEC_DEFAULT_AUTHENTICATION = REQUIRED\n", security.SecurityRequired},
	} {
		cfg, err := config.NewFromReader(strings.NewReader(tc.conf))
		if err != nil {
			t.Fatal(err)
		}
		c, err := New(Options{Config: cfg, Credentials: restrictedCreds{[]security.AuthMethod{security.AuthSciTokens}},
			Collector: htcondor.NewCollector("127.0.0.1:9618")})
		if err != nil {
			t.Fatal(err)
		}
		ctx, err := c.AsServiceToCollector(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		sec, _ := htcondor.GetSecurityConfigFromContext(ctx)
		if sec.Authentication != tc.want || sec.Token != "tok-svc" ||
			!slices.Equal(sec.AuthMethods, []security.AuthMethod{security.AuthSciTokens}) {
			t.Errorf("%q: authentication %v token %q methods %v", tc.conf, sec.Authentication, sec.Token, sec.AuthMethods)
		}
		ctx, err = c.AsService(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if sec, _ := htcondor.GetSecurityConfigFromContext(ctx); sec.Authentication != security.SecurityRequired {
			t.Errorf("%q: AsService authentication %v", tc.conf, sec.Authentication)
		}
	}
}

// TestScheddAddressForMirror: the htcondordb locator is told the schedd's
// address, so it can pick the mirror on the schedd's host when several
// advertise.
func TestScheddAddressForMirror(t *testing.T) {
	cfg, err := config.NewFromReader(strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	const addr = "<192.0.2.7:9618?sock=schedd>"
	c, err := New(Options{Config: cfg, Credentials: restrictedCreds{[]security.AuthMethod{security.AuthSciTokens}},
		ScheddName: "ap.example.org", ScheddAddress: addr, HTCondorDBAddress: "<192.0.2.7:9618?sock=htcondordb>"})
	if err != nil {
		t.Fatal(err)
	}
	if got := c.scheddAddress(); got != addr {
		t.Errorf("scheddAddress = %q, want %q", got, addr)
	}
	// A collector that cannot be reached: nothing to tell, within the timeout.
	c, err = New(Options{Config: cfg, Credentials: restrictedCreds{}, Collector: htcondor.NewCollector("127.0.0.1:1"), ScheddName: "ap.example.org"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	done := make(chan string, 1)
	go func() { done <- c.scheddAddress() }()
	select {
	case got := <-done:
		if got != "" {
			t.Errorf("scheddAddress with an unreachable collector = %q", got)
		}
	case <-ctx.Done():
		t.Error("scheddAddress did not return")
	}
}

// tokenCreds presents its tokens over TOKEN only, as the co-located
// IDTOKENs do.
type tokenCreds struct{}

func (tokenCreds) UserToken(_ context.Context, u string) (string, error) { return "tok-" + u, nil }
func (tokenCreds) ServiceToken(context.Context) (string, error)          { return "tok-svc", nil }
func (tokenCreds) AuthMethods() []security.AuthMethod {
	return []security.AuthMethod{security.AuthToken}
}

// TestCollectorQueryWithoutAuthentication: a collector that authenticates
// nobody (it offers no method the token can use) answers a query made
// with AsServiceToCollector under SEC_CLIENT_AUTHENTICATION = OPTIONAL,
// and refuses one made with AsService.
func TestCollectorQueryWithoutAuthentication(t *testing.T) {
	fc := collectortest.Start(t)
	ad := classad.New()
	ad.InsertAttrString("Name", "slot1@ep.example.org")
	fc.SetAds(commands.QUERY_STARTD_ADS, ad)
	cfg, err := config.NewFromReader(strings.NewReader("SEC_CLIENT_AUTHENTICATION = OPTIONAL\n"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(Options{Config: cfg, Credentials: tokenCreds{}, Collector: htcondor.NewCollector(fc.Address)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	query := func(ctx context.Context) ([]*classad.ClassAd, error) {
		ads, _, err := c.Collector().QueryAdsWithOptions(ctx, "StartdAd", "true", &htcondor.QueryOptions{Limit: 1, Projection: []string{"Name"}})
		return ads, err
	}

	cctx, err := c.AsServiceToCollector(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ads, err := query(cctx)
	if err != nil || len(ads) != 1 {
		t.Fatalf("AsServiceToCollector: %d ads, %v", len(ads), err)
	}

	sctx, err := c.AsService(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := query(sctx); err == nil {
		t.Error("AsService: the query was answered without authentication")
	}
}
