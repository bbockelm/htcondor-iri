package testtoken

import (
	"context"
	"fmt"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/security"
	htcondor "github.com/htcondor/golang-htcondor"
)

// Call opens an authenticated connection to the server's command port at
// address (a sinful string) for Command, sends req and returns the reply.
// sec is the client's security configuration, as htcondor.GetSecurityConfig
// builds it for Command.
func Call(ctx context.Context, address string, sec *security.SecurityConfig, req *classad.ClassAd) (Reply, error) {
	c := *sec
	c.Command = Command
	cl, err := htcondor.DialSinful(ctx, address, &c, nil)
	if err != nil {
		return Reply{}, fmt.Errorf("connecting to %s: %w", address, err)
	}
	defer func() { _ = cl.Close() }()
	return Exchange(ctx, cl.GetStream(), req)
}
