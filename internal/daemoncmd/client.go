package daemoncmd

import (
	"context"
	"fmt"

	"github.com/htcondor/cedar/message"
	"github.com/htcondor/cedar/security"
	"github.com/htcondor/golang-htcondor/tracehook"
)

// Send reports e to the server at addr, authenticating as sec says.
func Send(ctx context.Context, addr string, sec *security.SecurityConfig, e Event) error {
	ad, err := e.ad()
	if err != nil {
		return err
	}
	cs := *sec
	cs.Command = RecordEvent
	cl, err := tracehook.ConnectAndAuthenticate(ctx, addr, &cs)
	if err != nil {
		return fmt.Errorf("connect to %s: %w", addr, err)
	}
	defer func() { _ = cl.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = cl.Close() })
	defer stop()
	st := cl.GetStream()
	out := message.NewMessageForStream(st)
	if err := out.PutClassAd(ctx, ad); err != nil {
		return fmt.Errorf("send event: %w", err)
	}
	if err := out.FinishMessage(ctx); err != nil {
		return fmt.Errorf("send event: %w", err)
	}
	reply, err := message.NewMessageFromStream(st).GetClassAdWithMaxSize(ctx, maxRequestSize)
	if err != nil {
		return fmt.Errorf("read reply: %w", err)
	}
	return replyError(reply)
}
