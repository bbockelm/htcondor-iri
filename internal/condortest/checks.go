package condortest

import (
	"fmt"
	"testing"
)

// Checks counts a test's named checks, so the test can prove how many
// it made. A failed check fails the test and lets it continue.
type Checks struct {
	t      testing.TB
	n      int
	failed int
}

// NewChecks returns a counter for t.
func NewChecks(t testing.TB) *Checks { return &Checks{t: t} }

// Check records one check: PASS or FAIL, its name and a summary.
func (c *Checks) Check(name string, ok bool, format string, args ...any) bool {
	c.t.Helper()
	c.n++
	summary := fmt.Sprintf(format, args...)
	if ok {
		c.t.Logf("PASS %s: %s", name, summary)
	} else {
		c.failed++
		c.t.Errorf("FAIL %s: %s", name, summary)
	}
	return ok
}

// Done fails the test unless exactly want checks were made.
func (c *Checks) Done(want int) {
	c.t.Helper()
	if c.n != want {
		c.t.Fatalf("made %d checks, want %d", c.n, want)
	}
	c.t.Logf("%d checks, %d passed, %d failed", c.n, c.n-c.failed, c.failed)
}
