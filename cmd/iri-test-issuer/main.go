// Command iri-test-issuer is a test OIDC issuer for htcondor-iri's
// integration tests and client harness. It is not for production use.
//
//	iri-test-issuer serve -listen 127.0.0.1:8900 -keys keys.json [-tls-self-signed -tls-ca-out ca.pem]
//	                      [-dns-listen 127.0.0.1:8953 -zone revoked.test] [-issuer-url URL]
//	                      [-client-secret client-id=secret]
//	iri-test-issuer mint  -keys keys.json -iss URL -aud AUD -sub SUB [-project P] [-jti J]
//	                      [-ttl 10m] [-claim k=v ...] [-bad expired|not-yet-valid|alg-none|hs256-pubkey|unknown-kid|wrong-key|no-exp]
//	iri-test-issuer dnsname -iss URL -jti J [-zone revoked.test]
//
// serve creates the key file if it does not exist, so mint run separately
// with the same -keys signs with the key serve publishes. serve prints one
// line of JSON with its issuer URL, discovery URL and DNS address when
// it is ready. While serving, POST /test/mint (JSON body, see
// tokenissuer.MintRequest) returns a token, and POST /test/revoke with
// form values jti (and optionally iss) lists the token in the DNSBL.
// /authorize and /token run the authorization code flow with PKCE; the
// sign-in page asks only for the subject.
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/bbockelm/htcondor-iri/test/tokenissuer"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = serve(os.Args[2:])
	case "mint":
		err = mint(os.Args[2:])
	case "dnsname":
		err = dnsname(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "iri-test-issuer:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: iri-test-issuer serve|mint|dnsname [flags]")
	os.Exit(2)
}

func loadOrCreate(path, alg string) (*tokenissuer.Issuer, error) {
	if path != "" {
		set, err := tokenissuer.LoadKeys(path)
		if err == nil {
			return tokenissuer.New(tokenissuer.Options{Keys: set})
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	iss, err := tokenissuer.New(tokenissuer.Options{Alg: alg})
	if err != nil {
		return nil, err
	}
	if path != "" {
		if err := tokenissuer.SaveKeys(path, iss.PrivateKeys()); err != nil {
			return nil, err
		}
	}
	return iss, nil
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:8900", "HTTP(S) listen address")
	keys := fs.String("keys", "", "private key file (created if missing)")
	alg := fs.String("alg", "RS256", "key algorithm when creating keys: RS256 or ES256")
	issuerURL := fs.String("issuer-url", "", "issuer URL (default: scheme://listen address)")
	certFile := fs.String("tls-cert", "", "TLS certificate file")
	keyFile := fs.String("tls-key", "", "TLS key file")
	selfSigned := fs.Bool("tls-self-signed", false, "serve HTTPS with a generated self-signed certificate")
	tlsHosts := fs.String("tls-hosts", "127.0.0.1,localhost", "host names / IPs for the self-signed certificate")
	caOut := fs.String("tls-ca-out", "", "write the self-signed certificate (to trust as a CA) here")
	dnsListen := fs.String("dns-listen", "", "serve the revocation DNSBL over UDP here (e.g. 127.0.0.1:8953)")
	zone := fs.String("zone", tokenissuer.DefaultZone, "DNSBL zone")
	revoked := fs.String("revoke", "", "comma-separated jti values to list in the DNSBL at startup (for the issuer URL)")
	clientSecret := fs.String("client-secret", "", "client-id=secret: the token endpoint requires this secret from that client")
	_ = fs.Parse(args)

	iss, err := loadOrCreate(*keys, *alg)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	scheme := "http"
	var tlsCfg *tls.Config
	switch {
	case *selfSigned:
		cert, pemBytes, err := tokenissuer.SelfSignedCert(strings.Split(*tlsHosts, ","))
		if err != nil {
			return err
		}
		if *caOut != "" {
			if err := os.WriteFile(*caOut, pemBytes, 0o644); err != nil {
				return err
			}
		}
		tlsCfg = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	case *certFile != "":
		cert, err := tls.LoadX509KeyPair(*certFile, *keyFile)
		if err != nil {
			return err
		}
		tlsCfg = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	}
	if tlsCfg != nil {
		scheme = "https"
		ln = tls.NewListener(ln, tlsCfg)
	}
	u := *issuerURL
	if u == "" {
		u = scheme + "://" + ln.Addr().String()
	}
	iss.SetURL(u)
	if *clientSecret != "" {
		id, secret, ok := strings.Cut(*clientSecret, "=")
		if !ok || id == "" {
			return fmt.Errorf("-client-secret: want client-id=secret")
		}
		iss.SetClientSecret(id, secret)
	}

	var dnsAddr string
	if *dnsListen != "" {
		bl := tokenissuer.NewDNSBL(*zone)
		addr, stop, err := bl.Serve(*dnsListen)
		if err != nil {
			return err
		}
		defer func() { _ = stop() }()
		dnsAddr = addr
		for _, jti := range strings.Split(*revoked, ",") {
			if jti = strings.TrimSpace(jti); jti != "" {
				bl.Revoke(u, jti)
			}
		}
		iss.SetDNSBL(bl)
	}

	srv := &http.Server{Handler: iss.Handler(), ReadHeaderTimeout: 10 * time.Second}
	ready, _ := json.Marshal(map[string]string{
		"issuer":        u,
		"discovery_url": u + tokenissuer.DiscoveryPath,
		"jwks_url":      u + tokenissuer.JWKSPath,
		"dns":           dnsAddr,
		"zone":          *zone,
	})
	fmt.Println(string(ready))

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		shutdown, c2 := context.WithTimeout(context.Background(), 5*time.Second)
		defer c2()
		return srv.Shutdown(shutdown)
	}
}

type claimFlags map[string]any

func (c claimFlags) String() string { return "" }

// Set parses k=v; v is used as JSON if it parses (numbers, lists, true),
// otherwise as a string.
func (c claimFlags) Set(s string) error {
	k, v, ok := strings.Cut(s, "=")
	if !ok || k == "" {
		return fmt.Errorf("want key=value, got %q", s)
	}
	var j any
	if err := json.Unmarshal([]byte(v), &j); err == nil {
		c[k] = j
	} else {
		c[k] = v
	}
	return nil
}

func mint(args []string) error {
	fs := flag.NewFlagSet("mint", flag.ExitOnError)
	keys := fs.String("keys", "", "private key file written by serve (required)")
	iss := fs.String("iss", "", "issuer URL (required; must match serve's)")
	sub := fs.String("sub", "", "sub")
	aud := fs.String("aud", "", "aud; comma-separated for a list")
	project := fs.String("project", "", "amsc_project_context (omit for a generic token)")
	jti := fs.String("jti", "", "jti (default: generated)")
	noJTI := fs.Bool("no-jti", false, "omit jti")
	ttl := fs.Duration("ttl", 10*time.Minute, "lifetime")
	bad := fs.String("bad", "", "make a bad token: "+badList())
	extra := claimFlags{}
	fs.Var(extra, "claim", "extra claim key=value (repeatable)")
	_ = fs.Parse(args)
	if *keys == "" || *iss == "" {
		return errors.New("mint: -keys and -iss are required")
	}
	set, err := tokenissuer.LoadKeys(*keys)
	if err != nil {
		return err
	}
	is, err := tokenissuer.New(tokenissuer.Options{URL: *iss, Keys: set})
	if err != nil {
		return err
	}
	b := tokenissuer.Bad(*bad)
	if b != tokenissuer.Good && !validBad(b) {
		return fmt.Errorf("mint: unknown -bad %q (want %s)", *bad, badList())
	}
	t := tokenissuer.Token{
		Subject: *sub, Project: *project, ID: *jti, OmitID: *noJTI,
		Lifetime: *ttl, Extra: extra, Bad: b,
	}
	if *aud != "" {
		t.Audience = strings.Split(*aud, ",")
	}
	tok, err := is.Mint(t)
	if err != nil {
		return err
	}
	fmt.Println(tok)
	return nil
}

func validBad(b tokenissuer.Bad) bool {
	for _, k := range tokenissuer.BadKinds {
		if k == b {
			return true
		}
	}
	return false
}

func badList() string {
	s := make([]string, len(tokenissuer.BadKinds))
	for i, k := range tokenissuer.BadKinds {
		s[i] = string(k)
	}
	return strings.Join(s, "|")
}

func dnsname(args []string) error {
	fs := flag.NewFlagSet("dnsname", flag.ExitOnError)
	iss := fs.String("iss", "", "issuer URL")
	jti := fs.String("jti", "", "jti")
	zone := fs.String("zone", tokenissuer.DefaultZone, "zone")
	_ = fs.Parse(args)
	if *iss == "" || *jti == "" {
		return errors.New("dnsname: -iss and -jti are required")
	}
	fmt.Println(tokenissuer.RevocationName(*iss, *jti, *zone))
	return nil
}
