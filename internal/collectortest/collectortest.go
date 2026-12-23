// Package collectortest is a stand-in for a pool's collector that answers
// queries without authenticating anybody, as the OSPool's does: it offers
// no method a token can use, so a client that requires authentication
// finds none and is refused, and one at OPTIONAL is answered.
package collectortest

import (
	"context"
	"net"
	"sync"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/message"
	"github.com/htcondor/cedar/security"
	cedarserver "github.com/htcondor/cedar/server"
)

// Collector is a fake collector.
type Collector struct {
	// Address is its sinful string.
	Address string

	mu      sync.Mutex
	ads     map[commands.CommandType][]*classad.ClassAd
	queries int
}

// Start starts a fake collector on a loopback port. It answers each
// query command with the ads set for it by SetAds, whatever the
// constraint.
func Start(t testing.TB) *Collector {
	t.Helper()
	c := &Collector{ads: map[commands.CommandType][]*classad.ClassAd{}}
	srv := cedarserver.New(&security.SecurityConfig{
		AuthMethods:    []security.AuthMethod{security.AuthFS},
		Authentication: security.SecurityOptional,
		Encryption:     security.SecurityOptional,
		Integrity:      security.SecurityOptional,
		CryptoMethods:  []security.CryptoMethod{security.CryptoAES},
		SessionCache:   security.NewSessionCache(),
	})
	for _, cmd := range []commands.CommandType{commands.QUERY_STARTD_ADS, commands.QUERY_SCHEDD_ADS, commands.QUERY_GENERIC_ADS} {
		srv.Handle(int(cmd), func(ctx context.Context, conn *cedarserver.Conn) error {
			return c.answer(ctx, conn, cmd)
		}, "ALLOW")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // test-only loopback listener
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ctx, ln)
	}()
	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
		<-done
	})
	c.Address = "<" + ln.Addr().String() + ">"
	return c
}

// SetAds sets the ads a query command is answered with.
func (c *Collector) SetAds(cmd commands.CommandType, ads ...*classad.ClassAd) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ads[cmd] = ads
}

// Queries counts the queries answered.
func (c *Collector) Queries() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.queries
}

func (c *Collector) answer(ctx context.Context, conn *cedarserver.Conn, cmd commands.CommandType) error {
	if _, err := message.NewMessageFromStream(conn.Stream).GetClassAd(ctx); err != nil {
		return err
	}
	c.mu.Lock()
	ads := c.ads[cmd]
	c.queries++
	c.mu.Unlock()
	out := message.NewMessageForStream(conn.Stream)
	for _, ad := range ads {
		if err := out.PutInt32(ctx, 1); err != nil {
			return err
		}
		if err := out.PutClassAd(ctx, ad); err != nil {
			return err
		}
	}
	if err := out.PutInt32(ctx, 0); err != nil {
		return err
	}
	return out.FlushFrame(ctx, true)
}
