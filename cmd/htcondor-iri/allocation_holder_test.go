package main

import (
	"errors"
	"fmt"
	"testing"

	htcondor "github.com/htcondor/golang-htcondor"
)

func TestNothingToDo(t *testing.T) {
	refused := func(r htcondor.JobActionResults) error {
		return fmt.Errorf("alice: %w", &htcondor.JobActionRefusedError{Results: &r})
	}
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"nothing matched", refused(htcondor.JobActionResults{}), true},
		{"already held", refused(htcondor.JobActionResults{AlreadyDone: 1}), true},
		{"gone", refused(htcondor.JobActionResults{NotFound: 1}), true},
		// HTCONDOR-2926: an uninitialized "over a limit" total beside the real answer.
		{"already held, garbage limit count", refused(htcondor.JobActionResults{AlreadyDone: 1, LimitExceeded: 623340880}), true},
		{"permission denied", refused(htcondor.JobActionResults{PermissionDenied: 1}), false},
		{"failed", refused(htcondor.JobActionResults{Error: 1}), false},
		{"bad status", refused(htcondor.JobActionResults{BadStatus: 1}), false},
		{"other error", errors.New("connection refused"), false},
	} {
		if got := nothingToDo(c.err); got != c.want {
			t.Errorf("%s: nothingToDo = %v, want %v", c.name, got, c.want)
		}
	}
}
