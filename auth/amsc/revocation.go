package amsc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
)

// DefaultRevocationZone is the AmSC revocation DNSBL zone.
const DefaultRevocationZone = "revoked.americansciencecloud.org"

// Resolver looks up TXT records. *net.Resolver satisfies it. A name with
// no TXT record must be reported as a *net.DNSError with IsNotFound set.
type Resolver interface {
	LookupTXT(ctx context.Context, name string) ([]string, error)
}

// Errors from the revocation check.
var (
	ErrRevoked = errors.New("AmSC token has been revoked")
	// ErrRevocationUnchecked: the token lacks the iss or jti the lookup
	// needs, or (with fail-open off) the lookup failed.
	ErrRevocationUnchecked = errors.New("AmSC token revocation status could not be checked")
)

// issuerHost reduces an iss value to the bare, lower-case host name used
// in the DNSBL key: https://identity.amsc.ornl.gov/am/oauth2 becomes
// identity.amsc.ornl.gov.
func issuerHost(issuer string) string {
	issuer = strings.TrimSpace(issuer)
	if !strings.Contains(issuer, "://") {
		issuer = "//" + issuer
	}
	u, err := url.Parse(issuer)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// RevocationName returns the DNSBL TXT name for a token:
// sha256(<issuer host> + "\x00" + jti) as lower-case hex, split into two
// 32-character labels (a DNS label holds at most 63 octets), under zone.
func RevocationName(issuer, jti, zone string) (string, error) {
	host := issuerHost(issuer)
	if host == "" {
		return "", fmt.Errorf("%w: issuer %q has no host name", ErrRevocationUnchecked, issuer)
	}
	sum := sha256.Sum256([]byte(host + "\x00" + jti))
	h := hex.EncodeToString(sum[:])
	return h[:32] + "." + h[32:] + "." + strings.Trim(strings.TrimSpace(zone), "."), nil
}

// ResolverAt returns a Resolver that sends every query to the DNS server
// at addr (host:port), for pointing the check at a private or test zone.
func ResolverAt(addr string) Resolver {
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
	}
}

// checkRevocation looks the token up in the DNSBL. Any TXT record means
// revoked. NXDOMAIN or no TXT record means not revoked. Any other resolver
// failure is ErrRevocationUnchecked unless the authenticator is configured
// to fail open, in which case it is logged and the token is accepted.
func (a *Authenticator) checkRevocation(ctx context.Context, iss, jti, sub string) error {
	if iss == "" || jti == "" {
		return fmt.Errorf("%w: token has no iss or jti", ErrRevocationUnchecked)
	}
	name, err := RevocationName(iss, jti, a.cfg.RevocationZone)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, a.cfg.RevocationTimeout)
	defer cancel()
	// The trailing dot keeps the resolver from applying search domains.
	txt, err := a.cfg.Resolver.LookupTXT(ctx, name+".")
	if err != nil {
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
			return nil
		}
		if a.cfg.RevocationFailOpen {
			a.log.Warn("amsc: revocation lookup failed; accepting the token (fail-open)",
				"provider", a.cfg.Name, "name", name, "jti", jti, "error", err)
			return nil
		}
		return fmt.Errorf("%w: lookup %s: %v", ErrRevocationUnchecked, name, err)
	}
	if len(txt) == 0 {
		return nil
	}
	a.log.Warn("amsc: refused a revoked token", "provider", a.cfg.Name, "sub", sub, "jti", jti,
		"name", name, "txt", strings.Join(txt, " "))
	return ErrRevoked
}
