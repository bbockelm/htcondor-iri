package testtoken

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/go-jose/go-jose/v4"
	"github.com/htcondor/cedar/security"
	cedarserver "github.com/htcondor/cedar/server"

	"github.com/bbockelm/htcondor-iri/auth"
)

// fakeInstaller answers queries for provider "p" and counts calls.
type fakeInstaller struct{ name string }

func (f *fakeInstaller) Info(context.Context, string) (auth.ProviderInfo, error) {
	return auth.ProviderInfo{Name: f.name, Algorithms: []string{"ES256"}, Audiences: []string{"a"}, Issuer: "https://idp.example.net"}, nil
}

func (f *fakeInstaller) InstallTemporaryKey(ctx context.Context, p string, _ jose.JSONWebKey, _ time.Time, _, _ string) (auth.ProviderInfo, error) {
	return f.Info(ctx, p)
}

func (f *fakeInstaller) RemoveTemporaryKey(ctx context.Context, p, _, _ string) (auth.ProviderInfo, error) {
	return f.Info(ctx, p)
}

func conn(method security.AuthMethod, addr string) *cedarserver.Conn {
	return &cedarserver.Conn{RemoteAddr: addr, Negotiation: &security.SecurityNegotiation{
		Authentication: true, Encryption: true, Integrity: true, NegotiatedAuth: method, User: "admin@pool",
	}}
}

func result(ad *classad.ClassAd) (string, string) {
	r, _ := ad.EvaluateAttrString(attrResult)
	e, _ := ad.EvaluateAttrString(attrError)
	return r, e
}

func TestIsLocal(t *testing.T) {
	cases := []struct {
		method security.AuthMethod
		addr   string
		want   bool
	}{
		{security.AuthFS, "10.1.2.3:9618", true},
		{security.AuthClaimToBe, "127.0.0.1:40000", true},
		{security.AuthIDTokens, "[::1]:40000", true},
		{security.AuthIDTokens, "[::ffff:127.0.0.1]:1", true},
		{security.AuthIDTokens, "10.1.2.3:40000", false},
		{security.AuthSSL, "[2001:db8::1]:40000", false},
		{security.AuthIDTokens, "garbage", false},
	}
	for _, c := range cases {
		if got := isLocal(conn(c.method, c.addr)); got != c.want {
			t.Errorf("%s from %s: local = %v, want %v", c.method, c.addr, got, c.want)
		}
	}
}

// TestSettingsReadPerRequest: the handler asks for the installer, the
// enabled flag and the local-only flag on every request, so a reconfigured
// server's settings apply without re-registering.
func TestSettingsReadPerRequest(t *testing.T) {
	var (
		inst      Installer = &fakeInstaller{name: "first"}
		enabled             = true
		localOnly           = true
	)
	o := Options{
		Installer: func() Installer { return inst },
		Enabled:   func() bool { return enabled },
		LocalOnly: func() bool { return localOnly },
	}
	o.Logger, o.Now = slog.New(slog.NewTextHandler(io.Discard, nil)), time.Now
	h := func(c *cedarserver.Conn) *classad.ClassAd {
		return handle(context.Background(), o, c, QueryRequest("p"))
	}
	remote := conn(security.AuthIDTokens, "10.1.2.3:40000")
	local := conn(security.AuthFS, "10.1.2.3:40000")

	if r, e := result(h(remote)); r != resultError || e == "" {
		t.Fatalf("a remote peer with local-only: %s %q", r, e)
	}
	if r, _ := result(h(local)); r != resultOK {
		t.Fatal("a local peer was refused")
	}
	localOnly = false
	if r, _ := result(h(remote)); r != resultOK {
		t.Fatal("a remote peer with IRI_TEST_TOKENS_LOCAL_ONLY = false was refused")
	}
	inst = &fakeInstaller{name: "second"}
	if p, _ := h(local).EvaluateAttrString(attrProvider); p != "second" {
		t.Errorf("the installer was not resolved per request: provider %q", p)
	}
	inst = nil
	if _, e := result(h(local)); e == "" {
		t.Error("no installer: not refused")
	}
	inst = &fakeInstaller{name: "third"}
	enabled = false
	if _, e := result(h(local)); e == "" {
		t.Error("disabled after registration: not refused")
	}
}
