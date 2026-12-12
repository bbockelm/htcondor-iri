//go:build unix

package main

import (
	"log/slog"
	"strings"
	"syscall"
	"testing"
	"time"
)

// chanWriter sends each log line on a channel.
type chanWriter chan string

func (w chanWriter) Write(p []byte) (int, error) {
	w <- string(p)
	return len(p), nil
}

// TestSurvivesHangup: condor_master's SIGHUP on reconfig is logged, and the
// process (this test binary) keeps running.
func TestSurvivesHangup(t *testing.T) {
	lines := make(chanWriter, 4)
	stop := survivesHangup(slog.New(slog.NewTextHandler(lines, nil)))
	defer stop()
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	select {
	case l := <-lines:
		if !strings.Contains(l, "SIGHUP received") {
			t.Errorf("log line = %q", l)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("SIGHUP was not handled")
	}
}
