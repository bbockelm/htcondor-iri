package tokenissuer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"

	"github.com/miekg/dns"
)

// DefaultZone is the zone test DNSBLs serve when none is given.
const DefaultZone = "revoked.test"

// RevocationName returns the DNSBL TXT name for (iss, jti) under zone, the
// way the AmSC revocation publisher builds it: the lowercase hex SHA-256 of
// "<issuer host>\x00<jti>", split into two 32-character labels. The issuer
// is reduced to its host name (no scheme, port or path).
//
// This is written independently of the authenticator's own copy, so that a
// test against this issuer checks the authenticator's name construction.
func RevocationName(iss, jti, zone string) string {
	host := iss
	if !strings.Contains(host, "://") {
		host = "//" + host
	}
	if u, err := url.Parse(host); err == nil {
		host = strings.ToLower(u.Hostname())
	}
	sum := sha256.Sum256([]byte(host + "\x00" + jti))
	h := hex.EncodeToString(sum[:])
	return h[:32] + "." + h[32:] + "." + strings.Trim(zone, ".")
}

// DNSBL is a revocation list. It answers LookupTXT in process (so it can
// be handed to the amsc authenticator as its resolver) and can serve the
// zone over DNS with Serve.
type DNSBL struct {
	Zone string

	mu      sync.Mutex
	revoked map[string]string // lower-case FQDN without trailing dot -> TXT
	fail    error
}

// NewDNSBL returns an empty list for zone (DefaultZone if empty).
func NewDNSBL(zone string) *DNSBL {
	if zone == "" {
		zone = DefaultZone
	}
	return &DNSBL{Zone: strings.Trim(zone, "."), revoked: map[string]string{}}
}

// Revoke lists (iss, jti) and returns the DNS name it is listed under.
func (d *DNSBL) Revoke(iss, jti string) string {
	name := RevocationName(iss, jti, d.Zone)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.revoked[strings.ToLower(name)] = "revoked=1"
	return name
}

// FailWith makes every lookup fail with err (nil restores normal answers),
// to test the authenticator's behavior when the resolver is down.
func (d *DNSBL) FailWith(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.fail = err
}

func (d *DNSBL) lookup(name string) (string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	txt, ok := d.revoked[strings.ToLower(strings.TrimSuffix(name, "."))]
	return txt, ok
}

// LookupTXT answers as net.Resolver does: the TXT strings for a listed
// name, and a *net.DNSError with IsNotFound for any other.
func (d *DNSBL) LookupTXT(_ context.Context, name string) ([]string, error) {
	d.mu.Lock()
	fail := d.fail
	d.mu.Unlock()
	if fail != nil {
		return nil, fail
	}
	if txt, ok := d.lookup(name); ok {
		return []string{txt}, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
}

// Serve answers DNS queries for the zone on a UDP socket at addr
// ("127.0.0.1:0" picks a port). It returns the bound address and a
// function that stops the server. Listed names get a TXT record; other
// names in the zone get NXDOMAIN; names outside it get REFUSED.
func (d *DNSBL) Serve(addr string) (string, func() error, error) {
	pc, err := net.ListenPacket("udp", addr)
	if err != nil {
		return "", nil, err
	}
	srv := &dns.Server{PacketConn: pc, Handler: dns.HandlerFunc(d.serveDNS)}
	started := make(chan struct{})
	srv.NotifyStartedFunc = func() { close(started) }
	errc := make(chan error, 1)
	go func() { errc <- srv.ActivateAndServe() }()
	select {
	case <-started:
	case err := <-errc:
		return "", nil, fmt.Errorf("dnsbl: %w", err)
	}
	return pc.LocalAddr().String(), srv.Shutdown, nil
}

func (d *DNSBL) serveDNS(w dns.ResponseWriter, req *dns.Msg) {
	m := new(dns.Msg)
	m.SetReply(req)
	m.Authoritative = true
	if len(req.Question) != 1 {
		m.Rcode = dns.RcodeFormatError
		_ = w.WriteMsg(m)
		return
	}
	q := req.Question[0]
	name := strings.ToLower(strings.TrimSuffix(q.Name, "."))
	zone := strings.ToLower(d.Zone)
	if name != zone && !strings.HasSuffix(name, "."+zone) {
		m.Rcode = dns.RcodeRefused
		_ = w.WriteMsg(m)
		return
	}
	txt, ok := d.lookup(name)
	switch {
	case !ok:
		m.Rcode = dns.RcodeNameError
	case q.Qtype == dns.TypeTXT:
		m.Answer = append(m.Answer, &dns.TXT{
			Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: 60},
			Txt: []string{txt},
		})
	}
	_ = w.WriteMsg(m)
}

// ErrResolverDown is a convenient error for FailWith.
var ErrResolverDown = errors.New("dnsbl: simulated resolver failure")
