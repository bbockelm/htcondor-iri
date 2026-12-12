package condortest

import (
	"context"
	"fmt"
	"time"
)

// Poll calls f now and then every interval until it reports done, ctx
// ends, or timeout passes. The error it returns on a timeout includes the
// last error f gave, which may explain why it is not done yet.
func Poll(ctx context.Context, timeout, interval time.Duration, f func(context.Context) (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tick := time.NewTicker(interval)
	defer tick.Stop()
	var last error
	for {
		done, err := f(ctx)
		if done {
			return nil
		}
		last = err
		select {
		case <-ctx.Done():
			if last == nil {
				return fmt.Errorf("not done after %s", timeout)
			}
			return fmt.Errorf("not done after %s: %w", timeout, last)
		case <-tick.C:
		}
	}
}
