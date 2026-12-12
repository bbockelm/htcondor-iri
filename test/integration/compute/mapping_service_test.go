//go:build linux || darwin

// Package compute_test drives the compute API end to end against a
// personal HTCondor (internal/condortest): it submits, polls, updates and
// cancels jobs as alice, checks the schedd's and htcondordb's side, and
// checks that bob cannot see alice's jobs. Identities the demo's mapfile
// does not map go to the mapping service of
// docs/operating/authentication.md, run unchanged but for its paths, port
// and issuers.
//
//	PATH=<htcondor>/sbin:<htcondor>/bin:$PATH go test -v ./test/integration/compute
package compute_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/docs"
	"github.com/bbockelm/htcondor-iri/internal/condortest"
	"github.com/bbockelm/htcondor-iri/test/tokenissuer"
)

// The subject the mapping service maps to alice, from either issuer.
const calloutSubject = "http://cilogon.org/serverA/users/1234"

// Issuers of tokens the demo's mapfile does not map: generic OIDC tokens
// (the "test" provider) and AmSC Keycards (the "keycard" provider).
var testIssuer, keycardIssuer *tokenissuer.Issuer

func TestMain(m *testing.M) {
	os.Exit(condortest.Run(m, condortest.Options{
		Require: []string{"python3"},
		Setup:   setup,
	}))
}

// setup starts the two issuers and the documented mapping service, and
// configures the server to use them.
func setup(s *condortest.Setup) error {
	var err error
	var testURL, keycardURL string
	if testIssuer, testURL, err = startIssuer(s); err != nil {
		return err
	}
	if keycardIssuer, keycardURL, err = startIssuer(s); err != nil {
		return err
	}
	mapURL, err := startMappingService(s, testURL, keycardURL)
	if err != nil {
		return err
	}
	dir := s.Dir
	s.AddConfig(`IRI_AUTH_PROVIDERS = demo test keycard
IRI_AUTH_test_TYPE = oidc
IRI_AUTH_test_ISSUER = %[1]s
IRI_AUTH_test_AUDIENCE = %[2]s
IRI_AUTH_test_MAPPING_URL = %[3]s
IRI_AUTH_test_MAPPING_TOKEN_FILE = %[4]s/client.token
IRI_AUTH_test_MAPPING_CA_FILE = %[4]s/cert.pem
IRI_AUTH_keycard_TYPE = amsc_keycard
IRI_AUTH_keycard_ISSUER = %[5]s
IRI_AUTH_keycard_AUDIENCE = %[2]s
IRI_AUTH_keycard_REVOCATION_CHECK = false
IRI_AUTH_keycard_MAPPING_URL = %[3]s
IRI_AUTH_keycard_MAPPING_TOKEN_FILE = %[4]s/client.token
IRI_AUTH_keycard_MAPPING_CA_FILE = %[4]s/cert.pem
`, testURL, s.URL, mapURL, dir, keycardURL)
	return nil
}

func startIssuer(s *condortest.Setup) (*tokenissuer.Issuer, string, error) {
	iss, err := tokenissuer.New(tokenissuer.Options{Alg: "ES256"})
	if err != nil {
		return nil, "", err
	}
	srv := httptest.NewServer(iss.Handler())
	s.Cleanup(srv.Close)
	iss.SetURL(srv.URL)
	return iss, srv.URL, nil
}

// mappingServiceScript is the example mapping service from the docs, with
// its files in dir, listening on port, mapping calloutSubject from both
// issuers to alice.
func mappingServiceScript(dir string, port int, testURL, keycardURL string) (string, error) {
	b, err := fs.ReadFile(docs.FS, "operating/authentication.md")
	if err != nil {
		return "", err
	}
	m := regexp.MustCompile("(?s)```python\n(.*?)```").FindSubmatch(b)
	if m == nil {
		return "", errors.New("no python example in docs/operating/authentication.md")
	}
	script := string(m[1])
	for _, r := range []struct{ old, new string }{
		{"/etc/idmap/", dir + "/"},
		{`("", 8444)`, fmt.Sprintf(`("127.0.0.1", %d)`, port)},
		{`USERS = {("https://cilogon.org", "` + calloutSubject + `"): "alice"}`,
			fmt.Sprintf("USERS = {(%q, %q): \"alice\"}\nUSERS[(%q, %q)] = \"alice\"", testURL, calloutSubject, keycardURL, calloutSubject)},
	} {
		if !strings.Contains(script, r.old) {
			return "", fmt.Errorf("the mapping service example in docs/operating/authentication.md has no %q", r.old)
		}
		script = strings.ReplaceAll(script, r.old, r.new)
	}
	return script, nil
}

// startMappingService runs the docs' mapping service with python3 and
// returns its URL.
func startMappingService(s *condortest.Setup, testURL, keycardURL string) (string, error) {
	dir := s.Dir
	port, err := freePort()
	if err != nil {
		return "", err
	}
	script, err := mappingServiceScript(dir, port, testURL, keycardURL)
	if err != nil {
		return "", err
	}
	cert, certPEM, err := tokenissuer.SelfSignedCert([]string{"localhost", "127.0.0.1"})
	if err != nil {
		return "", err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		return "", err
	}
	cred := make([]byte, 32)
	if _, err := rand.Read(cred); err != nil {
		return "", err
	}
	credential := base64.StdEncoding.EncodeToString(cred)
	for name, content := range map[string][]byte{
		"cert.pem":          certPEM,
		"key.pem":           pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
		"credential":        []byte(credential),
		"client.token":      []byte(credential),
		"mapping-server.py": []byte(script),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			return "", err
		}
	}
	logf, err := os.Create(filepath.Join(dir, "mapping-service.log"))
	if err != nil {
		return "", err
	}
	cmd := exec.Command("python3", filepath.Join(dir, "mapping-server.py"))
	cmd.Stdout, cmd.Stderr = logf, logf
	if err := cmd.Start(); err != nil {
		_ = logf.Close()
		return "", err
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	s.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
		_ = logf.Close()
	})

	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(certPEM)
	hc := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}
	u := "https://localhost:" + strconv.Itoa(port) + "/map"
	err = condortest.Poll(context.Background(), 30*time.Second, 100*time.Millisecond, func(ctx context.Context) (bool, error) {
		select {
		case <-exited:
			return false, errors.New("the mapping service exited")
		default:
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader([]byte("{}")))
		resp, err := hc.Do(req)
		if err != nil {
			return false, err
		}
		_ = resp.Body.Close()
		// No credential: refused, so it is up.
		return resp.StatusCode == http.StatusUnauthorized, fmt.Errorf("status %d", resp.StatusCode)
	})
	if err != nil {
		log, _ := os.ReadFile(logf.Name())
		return "", fmt.Errorf("mapping service: %w\n%s", err, log)
	}
	return u, nil
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port, nil
}
