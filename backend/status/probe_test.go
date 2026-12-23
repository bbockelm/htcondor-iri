package status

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

	"github.com/bbockelm/htcondor-iri/api"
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

// TestProbeSlotsWithoutAuthentication: a pool's collector that
// authenticates nobody, as the OSPool's, is asked for slots at
// SEC_CLIENT_AUTHENTICATION, not at the REQUIRED the schedd ping uses.
func TestProbeSlotsWithoutAuthentication(t *testing.T) {
	fc := collectortest.Start(t)
	cfg, err := config.NewFromReader(strings.NewReader("SEC_CLIENT_AUTHENTICATION = OPTIONAL\n"))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := condor.New(condor.Options{Config: cfg, Credentials: tokenCreds{}, Collector: htcondor.NewCollector(fc.Address),
		ScheddName: "ap.example.org", ScheddAddress: "<127.0.0.1:9618>"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if p := probeSlots(ctx, conn); p.Status != api.Degraded || p.Reason != "the pool has no execute slots" {
		t.Errorf("no slots: %+v", p)
	}
	slot := classad.New()
	slot.InsertAttrString("Name", "slot1@ep.example.org")
	fc.SetAds(commands.QUERY_STARTD_ADS, slot)
	if p := probeSlots(ctx, conn); p.Status != api.Up {
		t.Errorf("a slot: %+v", p)
	}
	if fc.Queries() != 2 {
		t.Errorf("the collector answered %d queries, want 2", fc.Queries())
	}
}
