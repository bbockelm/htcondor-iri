package selftest

import (
	"context"
	"errors"
	"fmt"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/dbmirror"

	"github.com/bbockelm/htcondor-iri/condor"
)

// ConnSchedd is Schedd over the server's own connection, as its service
// account.
type ConnSchedd struct{ Conn *condor.Conn }

func (s ConnSchedd) schedd(ctx context.Context) (context.Context, *htcondor.Schedd, error) {
	sctx, err := s.Conn.AsService(ctx)
	if err != nil {
		return nil, nil, err
	}
	sd, err := s.Conn.Schedd(sctx)
	if err != nil {
		return nil, nil, err
	}
	return sctx, sd, nil
}

// Ping implements Schedd.
func (s ConnSchedd) Ping(ctx context.Context) (string, error) {
	sctx, sd, err := s.schedd(ctx)
	if err != nil {
		return "", err
	}
	res, err := sd.PingWithOptions(sctx, &htcondor.PingOptions{Command: int(htcondor.DCNopRead)})
	if err != nil {
		return "", err
	}
	return res.User, nil
}

// Version implements Schedd.
func (s ConnSchedd) Version(ctx context.Context) (string, string, error) {
	_, sd, err := s.schedd(ctx)
	if err != nil {
		return "", "", err
	}
	coll := s.Conn.Collector()
	if coll == nil {
		return sd.Name(), "", errors.New("no collector to read the schedd's ad from")
	}
	constraint := fmt.Sprintf("Name == %q", sd.Name())
	if sd.Name() == "" {
		constraint = fmt.Sprintf("MyAddress == %q", sd.Address())
	}
	cctx, err := s.Conn.AsServiceToCollector(ctx)
	if err != nil {
		return sd.Name(), "", err
	}
	ads, _, err := coll.QueryAdsWithOptions(cctx, "ScheddAd", constraint, &htcondor.QueryOptions{Limit: 1, Projection: []string{"Name", "CondorVersion"}})
	if err != nil {
		return sd.Name(), "", err
	}
	if len(ads) == 0 {
		return sd.Name(), "", errors.New("the collector has no ad for it")
	}
	name, _ := ads[0].EvaluateAttrString("Name")
	v, _ := ads[0].EvaluateAttrString("CondorVersion")
	return name, v, nil
}

// ConfigVal implements Schedd.
func (s ConnSchedd) ConfigVal(ctx context.Context, name string) (string, bool, error) {
	sctx, sd, err := s.schedd(ctx)
	if err != nil {
		return "", false, err
	}
	return sd.ConfigVal(sctx, name)
}

// ConnMirror is Mirror over the server's own connection. The collector is
// asked at its own authentication level, as the server's reads ask it;
// the dial to htcondordb presents the service token either way.
type ConnMirror struct{ Conn *condor.Conn }

// Discover implements Mirror.
func (m ConnMirror) Discover(ctx context.Context) (*dbmirror.Info, error) {
	cctx, err := m.Conn.AsServiceToCollector(ctx)
	if err != nil {
		return nil, err
	}
	return m.Conn.Mirror().Discover(cctx)
}

// Open implements Mirror.
func (m ConnMirror) Open(ctx context.Context) error {
	cctx, err := m.Conn.AsServiceToCollector(ctx)
	if err != nil {
		return err
	}
	_, release, _, err := m.Conn.Mirror().Client(cctx)
	if err != nil {
		return err
	}
	release()
	return nil
}

// LocateSchedd is Env.Collector over golang-htcondor, with this process's
// own client security configuration.
func LocateSchedd(ctx context.Context, pool, schedd string) error {
	_, err := htcondor.NewCollector(pool).LocateDaemon(ctx, htcondor.DaemonSchedd, schedd)
	return err
}
