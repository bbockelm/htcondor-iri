// Command iri-offhost-ce-client is the token half of the REMOTE topology
// test against an HTCondor-CE (test/offhost/ce/run.sh). It runs in the
// ce-remote container under the server's own HTCondor configuration and
// acts toward the CE's schedd through condor.Conn:
//
//   - with the server's issuer (the keystore `htcondor-iri serve` uses),
//     alice's submit is accepted and the job is owned by alice;
//   - with a second issuer, served from this process over HTTPS with the
//     same certificate but absent from the CE's mapfile, the same submit is
//     refused.
//
// Each check prints one `RESULT {json}` line.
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
	"path/filepath"
	"strconv"
	"sync/atomic"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	htcconfig "github.com/htcondor/golang-htcondor/config"

	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/issuer"
	"github.com/bbockelm/htcondor-iri/store/keystore"
)

type result struct {
	Test    string         `json:"test"`
	Status  string         `json:"status"`
	Summary string         `json:"summary"`
	Details map[string]any `json:"details,omitempty"`
}

func emit(r result) {
	b, _ := json.Marshal(r)
	fmt.Println("RESULT " + string(b))
}

func verdict(ok bool) string {
	if ok {
		return "PASS"
	}
	return "FAIL"
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func main() {
	if len(os.Args) < 2 || os.Args[1] != "issuers" {
		fmt.Fprintln(os.Stderr, "usage: iri-offhost-ce-client issuers [flags]")
		os.Exit(2)
	}
	if err := cmdIssuers(os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "iri-offhost-ce-client:", err)
		os.Exit(1)
	}
}

func submitDescription(dir, marker string) string {
	return fmt.Sprintf(`universe = vanilla
executable = /bin/true
transfer_executable = false
initialdir = %s
hold = true
MY.IriOffhostMarker = "%s"
queue
`, dir, marker)
}

// conn builds a condor.Conn toward the CE with creds, as the server does.
func conn(cfg *config.Config, hc *htcconfig.Config, creds condor.Credentials) (*condor.Conn, error) {
	return condor.New(condor.Options{Config: hc, Credentials: creds, ScheddName: cfg.ScheddName,
		ScheddAddress: cfg.ScheddAddress, HTCondorDBAddress: cfg.HTCondorDBAddress})
}

// trySubmit locates the schedd through the collector, submits a held job
// as user, and returns its cluster and the schedd.
func trySubmit(ctx context.Context, c *condor.Conn, user, dir, marker string) (int, *htcondor.Schedd, error) {
	schedd, err := c.Schedd(ctx)
	if err != nil {
		return 0, nil, fmt.Errorf("locating the schedd: %w", err)
	}
	actx, err := c.AsUser(ctx, user)
	if err != nil {
		return 0, nil, err
	}
	s, err := schedd.Submit(actx, submitDescription(dir, marker))
	if err != nil {
		return 0, schedd, err
	}
	n, err := strconv.Atoi(s)
	return n, schedd, err
}

func cmdIssuers(args []string) error {
	fs := flag.NewFlagSet("issuers", flag.ExitOnError)
	user := fs.String("user", "alice", "local user to act as")
	dir := fs.String("dir", "/home/alice", "initialdir on the CE")
	marker := fs.String("marker", "", "marker the held jobs carry")
	rogueListen := fs.String("rogue-listen", ":8444", "where the second issuer listens")
	rogueURL := fs.String("rogue-url", "https://remote.iri.test:8444/rogue", "the second issuer's URL")
	cert := fs.String("cert", "/opt/offhost/certs/remote.crt", "TLS certificate for the second issuer")
	key := fs.String("key", "/opt/offhost/certs/remote.key", "TLS key for the second issuer")
	_ = fs.Parse(args)
	if *marker == "" {
		*marker = "iri-offhost-ce-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	ctx := context.Background()
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	hc, ok := cfg.Params().(*htcconfig.Config)
	if !ok {
		return errors.New("configuration is not an HTCondor configuration")
	}
	keks, err := keystore.SigningKEKs(hc)
	if err != nil {
		return err
	}

	// The server's own issuer.
	ks, err := keystore.Open(ctx, filepath.Join(cfg.StateDir, keystore.FileName), keystore.Options{KEKs: keks})
	if err != nil {
		return err
	}
	iss, err := issuer.New(issuer.Options{URL: cfg.Issuer.URL, Audience: cfg.Issuer.Audience,
		ServiceUser: cfg.Issuer.ServiceUser, Keys: ks, Lifetime: cfg.Issuer.TokenLifetime,
		Algorithm: cfg.Issuer.Algorithm, Standby: cfg.Issuer.Standby})
	if err != nil {
		return err
	}
	good, err := conn(cfg, hc, iss)
	if err != nil {
		return err
	}
	cluster, schedd, serr := trySubmit(ctx, good, *user, *dir, *marker)
	var owner string
	if serr == nil {
		actx, _ := good.AsUser(ctx, *user)
		ads, _, qerr := schedd.QueryWithOptions(actx, fmt.Sprintf("ClusterId == %d", cluster),
			&htcondor.QueryOptions{Projection: []string{"Owner"}})
		if qerr == nil && len(ads) == 1 {
			owner, _ = ads[0].EvaluateAttrString("Owner")
		}
		_, _ = schedd.RemoveJobs(actx, fmt.Sprintf("ClusterId == %d", cluster), "iri offhost CE issuer test")
	}
	emit(result{Test: "issuer-accepted", Status: verdict(serr == nil && owner == *user),
		Summary: "the CE schedd accepts a token from the server's issuer: " + *user + " submits and owns the job",
		Details: map[string]any{"issuer": iss.URL(), "cluster": cluster, "owner": owner, "error": errString(serr)}})

	// A second issuer with its own keys, published over HTTPS the CE
	// trusts, but with no line in the CE's mapfile.
	tmp, err := os.MkdirTemp("", "rogue-issuer-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	rks, err := keystore.Open(ctx, filepath.Join(tmp, keystore.FileName), keystore.Options{KEKs: keks})
	if err != nil {
		return err
	}
	if _, err := rks.Ensure(ctx, []string{keystore.RS256}); err != nil {
		return err
	}
	rogue, err := issuer.New(issuer.Options{URL: *rogueURL, Audience: cfg.Issuer.Audience,
		ServiceUser: cfg.Issuer.ServiceUser, Keys: rks})
	if err != nil {
		return err
	}
	pair, err := tls.LoadX509KeyPair(*cert, *key)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", *rogueListen)
	if err != nil {
		return err
	}
	var fetches atomic.Int64
	inner := rogue.Mount(http.NotFoundHandler())
	counted := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		inner.ServeHTTP(w, r)
	})
	srv := &http.Server{Handler: counted, ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}}
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	defer func() { _ = srv.Close() }()

	bad, err := conn(cfg, hc, rogue)
	if err != nil {
		return err
	}
	// Straight to the schedd the server located, so the schedd itself
	// refuses (the collector would too).
	var rerr error
	if schedd == nil {
		rerr = errors.New("no schedd address from the accepted submit")
	} else {
		bctx, err := bad.AsUser(ctx, *user)
		if err != nil {
			return err
		}
		_, rerr = htcondor.NewSchedd(schedd.Name(), schedd.Address()).Submit(bctx, submitDescription(*dir, *marker+"-rogue"))
	}
	// The CE fetched the second issuer's keys, so the refusal is the
	// mapping, not an unverifiable token.
	emit(result{Test: "wrong-issuer-refused", Status: verdict(rerr != nil && fetches.Load() > 0),
		Summary: "a token from an issuer the CE verifies but its mapfile does not name is refused",
		Details: map[string]any{"issuer": rogue.URL(), "error": errString(rerr), "issuer_requests": fetches.Load()}})
	return nil
}
