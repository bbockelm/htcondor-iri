//go:build linux || darwin

package condortest

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
)

func TestPoll(t *testing.T) {
	calls := 0
	err := Poll(context.Background(), time.Minute, time.Millisecond, func(context.Context) (bool, error) {
		calls++
		return calls == 3, errors.New("not yet")
	})
	if err != nil || calls != 3 {
		t.Fatalf("Poll: %v after %d calls, want nil after 3", err, calls)
	}

	err = Poll(context.Background(), 20*time.Millisecond, time.Millisecond, func(context.Context) (bool, error) {
		return false, errors.New("still queued")
	})
	if err == nil || !strings.Contains(err.Error(), "still queued") {
		t.Fatalf("Poll past its timeout: %v, want the last error", err)
	}
}

func TestJobConstraint(t *testing.T) {
	c, err := jobConstraint("12.3")
	if err != nil || c != "ClusterId == 12 && ProcId == 3" {
		t.Fatalf("jobConstraint(12.3) = %q, %v", c, err)
	}
	for _, bad := range []string{"12", "a.b", "12.3 || true", ""} {
		if _, err := jobConstraint(bad); err == nil {
			t.Errorf("jobConstraint(%q) accepted", bad)
		}
	}
}

func TestAdValues(t *testing.T) {
	ad, err := classad.ParseOld("Owner = \"alice\"\nIriJob = true\nRequestMemory = 1048576")
	if err != nil {
		t.Fatal(err)
	}
	got := adValues(ad, []string{"Owner", "IriJob", "RequestMemory", "Missing"})
	want := map[string]string{"Owner": "alice", "IriJob": "true", "RequestMemory": "1048576"}
	if len(got) != len(want) {
		t.Fatalf("adValues = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}

func TestChecksCount(t *testing.T) {
	ck := NewChecks(t)
	ck.Check("one", true, "fine")
	ck.Check("two", true, "fine")
	ck.Done(2)
}
