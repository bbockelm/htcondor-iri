package websessions

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/htcondor/cedar/security"
	cedarserver "github.com/htcondor/cedar/server"
)

const command = 76001

type fakeWeb struct {
	mu    sync.Mutex
	calls []string
	n     int
}

func (f *fakeWeb) RevokeUser(user string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, user)
	return f.n
}

func fsConfig() *security.SecurityConfig {
	return &security.SecurityConfig{
		AuthMethods:    []security.AuthMethod{security.AuthFS},
		Authentication: security.SecurityRequired,
		Encryption:     security.SecurityRequired,
		Integrity:      security.SecurityRequired,
		CryptoMethods:  []security.CryptoMethod{security.CryptoAES},
		UIDDomain:      "pool",
		SessionCache:   security.NewSessionCache(),
	}
}

func serve(t *testing.T, o Options, authorize func(user string) bool) string {
	t.Helper()
	srv := cedarserver.New(fsConfig())
	srv.Authorizer = func(_, _, user string) bool { return authorize(user) }
	srv.Handle(command, Handler(o), Permission)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = srv.Serve(ctx, ln) }()
	t.Cleanup(func() { cancel(); _ = ln.Close(); <-done })
	return "<" + ln.Addr().String() + ">"
}

func TestRevoke(t *testing.T) {
	web := &fakeWeb{n: 2}
	var mu sync.Mutex
	var evs []Event
	audit := func(e Event) { mu.Lock(); defer mu.Unlock(); evs = append(evs, e) }
	enabled := true
	addr := serve(t, Options{
		Revoker: func() Revoker {
			if !enabled {
				return nil
			}
			return web
		},
		Audit: audit,
	}, func(user string) bool { return user != cedarserver.UnauthenticatedFQU })
	ctx := t.Context()

	n, err := Revoke(ctx, addr, command, fsConfig(), "alice")
	if err != nil || n != 2 {
		t.Fatalf("revoke: %d %v", n, err)
	}
	if len(web.calls) != 1 || web.calls[0] != "alice" {
		t.Errorf("calls %v", web.calls)
	}
	for _, bad := range []string{"", "alice;rm", "../x"} {
		if _, err := Revoke(ctx, addr, command, fsConfig(), bad); err == nil || !strings.Contains(err.Error(), "not a local account") {
			t.Errorf("user %q: %v", bad, err)
		}
	}
	enabled = false
	if _, err := Revoke(ctx, addr, command, fsConfig(), "alice"); err == nil || !strings.Contains(err.Error(), "not enabled") {
		t.Errorf("web interface off: %v", err)
	}
	if len(web.calls) != 1 {
		t.Errorf("refused requests reached the web interface: %v", web.calls)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(evs) != 5 || evs[0].User != "alice" || evs[0].Sessions != 2 || evs[0].Err != "" || evs[0].Actor == "" || evs[4].Err == "" {
		t.Errorf("audit events %+v", evs)
	}
}

func TestRevokeNeedsAdministrator(t *testing.T) {
	web := &fakeWeb{n: 1}
	addr := serve(t, Options{Revoker: func() Revoker { return web }}, func(string) bool { return false })
	if _, err := Revoke(t.Context(), addr, command, fsConfig(), "alice"); err == nil {
		t.Error("an unauthorized peer revoked")
	}
	if len(web.calls) != 0 {
		t.Errorf("calls %v", web.calls)
	}
}
