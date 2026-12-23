//go:build linux || darwin

package condortest

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/PelicanPlatform/classad/classad"
	htcondor "github.com/htcondor/golang-htcondor"
	htcconfig "github.com/htcondor/golang-htcondor/config"

	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/internal/config"
)

// Conn is the server's own way to the schedd and htcondordb, built from
// the environment's configuration: IDTOKENs minted with the pool signing
// key, for the server's service account (Conn.AsService) or for a user
// (Conn.AsUser).
func (e *Env) Conn() (*condor.Conn, error) {
	e.connOnce.Do(func() {
		cfg, err := config.LoadFile(e.ConfigFile)
		if err != nil {
			e.connErr = err
			return
		}
		hc, ok := cfg.Params().(*htcconfig.Config)
		if !ok {
			e.connErr = errors.New("no HTCondor configuration")
			return
		}
		creds, err := condor.IDTokensFromConfig(hc, cfg.ServiceUser)
		if err != nil {
			e.connErr = err
			return
		}
		e.conn, e.connErr = condor.New(condor.Options{Config: hc, Credentials: creds})
	})
	return e.conn, e.connErr
}

// Where a job was found.
const (
	InQueue   = "queue"
	InHistory = "history"
)

// JobAttrs reads attributes of job id ("cluster.proc") as the service
// account: from the schedd's queue, else from htcondordb's history
// table. Strings come back unquoted, other values as ClassAd
// expressions; absent attributes are left out. where is InQueue,
// InHistory, or "" when the job is in neither.
func (e *Env) JobAttrs(ctx context.Context, id string, attrs ...string) (vals map[string]string, where string, err error) {
	constraint, err := jobConstraint(id)
	if err != nil {
		return nil, "", err
	}
	ads, err := e.QueueAds(ctx, constraint, attrs...)
	if err != nil {
		return nil, "", err
	}
	if len(ads) > 0 {
		return adValues(ads[0], attrs), InQueue, nil
	}
	ads, err = e.MirrorAds(ctx, "history", constraint, attrs...)
	if err != nil {
		return nil, "", err
	}
	if len(ads) > 0 {
		return adValues(ads[0], attrs), InHistory, nil
	}
	return nil, "", nil
}

// QueueAds queries the schedd's queue as the service account.
func (e *Env) QueueAds(ctx context.Context, constraint string, attrs ...string) ([]*classad.ClassAd, error) {
	conn, err := e.Conn()
	if err != nil {
		return nil, err
	}
	sctx, err := conn.AsService(ctx)
	if err != nil {
		return nil, err
	}
	s, err := conn.Schedd(sctx)
	if err != nil {
		return nil, err
	}
	ads, _, err := s.QueryWithOptions(sctx, constraint, &htcondor.QueryOptions{Projection: attrs})
	return ads, err
}

// MirrorAds reads rows of an htcondordb table ("jobs" or "history") as
// the service account.
func (e *Env) MirrorAds(ctx context.Context, table, constraint string, attrs ...string) ([]*classad.ClassAd, error) {
	conn, err := e.Conn()
	if err != nil {
		return nil, err
	}
	cctx, err := conn.AsServiceToCollector(ctx)
	if err != nil {
		return nil, err
	}
	dbc, release, _, err := conn.Mirror().Client(cctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rows, err := dbc.QueryRawProject(cctx, table, constraint, attrs, 0)
	if err != nil {
		return nil, err
	}
	ads := make([]*classad.ClassAd, 0, len(rows))
	for _, r := range rows {
		ad, err := classad.ParseOld(r)
		if err != nil {
			return nil, fmt.Errorf("parsing a %s row: %w", table, err)
		}
		ads = append(ads, ad)
	}
	return ads, nil
}

func jobConstraint(id string) (string, error) {
	c, p, ok := strings.Cut(id, ".")
	cluster, err1 := strconv.Atoi(c)
	proc, err2 := strconv.Atoi(p)
	if !ok || err1 != nil || err2 != nil {
		return "", fmt.Errorf("job id %q is not cluster.proc", id)
	}
	return fmt.Sprintf("ClusterId == %d && ProcId == %d", cluster, proc), nil
}

func adValues(ad *classad.ClassAd, attrs []string) map[string]string {
	out := map[string]string{}
	for _, a := range attrs {
		if s, ok := ad.EvaluateAttrString(a); ok {
			out[a] = s
			continue
		}
		if e, ok := ad.Lookup(a); ok && e != nil {
			out[a] = e.String()
		}
	}
	return out
}
