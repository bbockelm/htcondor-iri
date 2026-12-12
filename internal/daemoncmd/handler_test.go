package daemoncmd

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/cedar/security"
	cedarserver "github.com/htcondor/cedar/server"
	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
)

// recorded collects the events the handler records.
type recorded struct {
	mu  sync.Mutex
	evs []audit.AppEvent
}

func (r *recorded) record(_ context.Context, e audit.AppEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.evs = append(r.evs, e)
}

func (r *recorded) all() []audit.AppEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]audit.AppEvent(nil), r.evs...)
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

// serve serves RecordEvent with a per-peer burst of burst events.
func serve(t *testing.T, rec *recorded, burst int) string {
	t.Helper()
	srv := cedarserver.New(fsConfig())
	srv.Authorizer = func(_, _, user string) bool { return user != cedarserver.UnauthenticatedFQU }
	peers := ratelimit.NewKeyed(ratelimit.Rate{PerSecond: 0.001, Burst: burst}, 16)
	srv.Handle(RecordEvent, recordEventHandler(rec.record, peers, time.Now), "ADMINISTRATOR")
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

func TestRecordEventRoundTrip(t *testing.T) {
	AllowReport("app.test.reportable")
	rec := &recorded{}
	addr := serve(t, rec, 100)
	ctx := t.Context()
	ok := Event{Type: "app.test.reportable", Outcome: audit.OutcomeSuccess, Subject: "id-1", ClaimedUser: "someone",
		Details: map[string]any{"Action": "open"}}
	if err := Send(ctx, addr, fsConfig(), ok); err != nil {
		t.Fatal(err)
	}
	// Details that stand for a field the server sets, in any case, or
	// that repeat one another, are refused and record nothing.
	for _, d := range []map[string]any{
		{"via": "spoofed"}, {"ACTOR": "root"}, {"Peer": "elsewhere"}, {"tYpE": "app.other"},
		{"Note": "a", "note": "b"},
	} {
		bad := ok
		bad.Details = d
		err := Send(ctx, addr, fsConfig(), bad)
		refused := errors.Is(err, ErrRefused) && (strings.Contains(err.Error(), "set by the server") || strings.Contains(err.Error(), "repeated"))
		if !refused {
			t.Errorf("details %v: %v", d, err)
		}
	}
	evs := rec.all()
	if len(evs) != 1 {
		t.Fatalf("recorded %d events: %+v", len(evs), evs)
	}
	e := evs[0]
	if e.Actor == "" || e.Actor == "someone" || e.OnBehalfOf != "someone" || e.Details["Via"] != "cli" || e.Subject != "id-1" {
		t.Errorf("recorded %+v", e)
	}
	// A peer past its burst is refused.
	limited := serve(t, &recorded{}, 1)
	if err := Send(ctx, limited, fsConfig(), ok); err != nil {
		t.Fatal(err)
	}
	if err := Send(ctx, limited, fsConfig(), ok); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "too many") {
		t.Errorf("past the peer's rate: %v", err)
	}
}

func TestSessionError(t *testing.T) {
	for _, c := range []struct {
		neg  *security.SecurityNegotiation
		want bool
	}{
		{nil, true},
		{&security.SecurityNegotiation{}, true},
		{&security.SecurityNegotiation{Authentication: true}, true},
		{&security.SecurityNegotiation{Authentication: true, Integrity: true}, false},
		{&security.SecurityNegotiation{Authentication: true, Encryption: true}, false},
	} {
		if err := sessionError(&cedarserver.Conn{Negotiation: c.neg}); (err != nil) != c.want {
			t.Errorf("%+v: %v", c.neg, err)
		}
	}
}
