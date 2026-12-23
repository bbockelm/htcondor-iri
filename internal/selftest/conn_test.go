package selftest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/security"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"

	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/internal/collectortest"
)

// tokenCreds presents its tokens over TOKEN only.
type tokenCreds struct{}

func (tokenCreds) UserToken(_ context.Context, u string) (string, error) { return "tok-" + u, nil }
func (tokenCreds) ServiceToken(context.Context) (string, error)          { return "tok-svc", nil }
func (tokenCreds) AuthMethods() []security.AuthMethod {
	return []security.AuthMethod{security.AuthToken}
}

// TestConnCollectorWithoutAuthentication: the schedd's ad and the
// htcondordb ad are read from a collector that authenticates nobody, as
// the OSPool's, at SEC_CLIENT_AUTHENTICATION.
func TestConnCollectorWithoutAuthentication(t *testing.T) {
	fc := collectortest.Start(t)
	const scheddAddr = "<127.0.0.1:9618?sock=schedd>"
	schedd := classad.New()
	schedd.InsertAttrString("Name", "ap.example.org")
	schedd.InsertAttrString("CondorVersion", "$CondorVersion: 25.0.0 $")
	fc.SetAds(commands.QUERY_SCHEDD_ADS, schedd)
	db := classad.New()
	db.InsertAttrString("Name", "htcondordb@ap.example.org")
	db.InsertAttrString("MyAddress", "<127.0.0.1:9618?sock=htcondordb>")
	db.InsertAttrString("MirroredScheddName", "ap.example.org")
	fc.SetAds(commands.QUERY_GENERIC_ADS, db)

	cfg, err := config.NewFromReader(strings.NewReader("SEC_CLIENT_AUTHENTICATION = OPTIONAL\n"))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := condor.New(condor.Options{Config: cfg, Credentials: tokenCreds{}, Collector: htcondor.NewCollector(fc.Address),
		ScheddName: "ap.example.org", ScheddAddress: scheddAddr})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	name, version, err := ConnSchedd{Conn: conn}.Version(ctx)
	if err != nil || name != "ap.example.org" || version != "$CondorVersion: 25.0.0 $" {
		t.Errorf("Version = %q, %q, %v", name, version, err)
	}
	info, err := ConnMirror{Conn: conn}.Discover(ctx)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if info.Name != "htcondordb@ap.example.org" || info.MirroredScheddName != "ap.example.org" {
		t.Errorf("Discover = %+v", info)
	}
}
