package config

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestTaskDefaults(t *testing.T) {
	c, err := FromParams(minimal())
	if err != nil {
		t.Fatal(err)
	}
	want := Tasks{
		Executable: "/usr/sbin/htcondor-iri",
		Retention:  24 * time.Hour,
		Linger:     5 * time.Minute,
		ViewLimit:  DefaultTaskSizeLimit, HeadLimit: DefaultTaskSizeLimit, TailLimit: DefaultTaskSizeLimit,
		DownloadLimit: DefaultTaskSizeLimit, UploadLimit: DefaultTaskSizeLimit,
		LsEntries: 100000,
	}
	if c.Tasks != want {
		t.Errorf("Tasks = %+v, want %+v", c.Tasks, want)
	}
}

func TestTaskKnobs(t *testing.T) {
	c, err := FromParams(with(minimal(),
		"IRI_TASK_EXECUTABLE", "/opt/iri/bin/htcondor-iri",
		"IRI_TASK_RETENTION", "600",
		"IRI_TASK_LINGER", "7",
		"IRI_TASK_SIZE_LIMIT", "1000",
		"IRI_TASK_DOWNLOAD_SIZE_LIMIT", "2000",
		"IRI_TASK_LS_LIMIT", "50",
	))
	if err != nil {
		t.Fatal(err)
	}
	want := Tasks{
		Executable: "/opt/iri/bin/htcondor-iri",
		Retention:  10 * time.Minute,
		Linger:     7 * time.Second,
		ViewLimit:  1000, HeadLimit: 1000, TailLimit: 1000, DownloadLimit: 2000, UploadLimit: 1000,
		LsEntries: 50,
	}
	if c.Tasks != want {
		t.Errorf("Tasks = %+v, want %+v", c.Tasks, want)
	}
}

func TestTaskKnobErrors(t *testing.T) {
	_, err := FromParams(with(minimal(),
		"IRI_TASK_EXECUTABLE", "htcondor-iri",
		"IRI_TASK_RETENTION", "0",
		"IRI_TASK_UPLOAD_SIZE_LIMIT", "lots",
	))
	var ce *Error
	if !errors.As(err, &ce) {
		t.Fatalf("err = %v, want *Error", err)
	}
	for _, knob := range []string{"IRI_TASK_EXECUTABLE", "IRI_TASK_RETENTION", "IRI_TASK_UPLOAD_SIZE_LIMIT"} {
		found := false
		for _, p := range ce.Problems {
			found = found || strings.HasPrefix(p, knob+":")
		}
		if !found {
			t.Errorf("no problem names %s: %q", knob, ce.Problems)
		}
	}
	if len(ce.Problems) != 3 {
		t.Errorf("problems = %q, want 3", ce.Problems)
	}
}

// A limit whose result could not be fetched is refused, naming the knob
// for the operation even when IRI_TASK_SIZE_LIMIT set it.
func TestTaskLimitsFitTheResult(t *testing.T) {
	_, err := FromParams(with(minimal(), "IRI_TASK_SIZE_LIMIT", "104857600", "IRI_TASK_VIEW_SIZE_LIMIT", "1000"))
	var ce *Error
	if !errors.As(err, &ce) {
		t.Fatalf("err = %v, want *Error", err)
	}
	want := []string{"IRI_TASK_HEAD_SIZE_LIMIT", "IRI_TASK_TAIL_SIZE_LIMIT", "IRI_TASK_DOWNLOAD_SIZE_LIMIT"}
	if len(ce.Problems) != len(want) {
		t.Fatalf("problems = %q, want %d", ce.Problems, len(want))
	}
	for i, knob := range want {
		if !strings.HasPrefix(ce.Problems[i], knob+":") {
			t.Errorf("problem %d = %q, want %s", i, ce.Problems[i], knob)
		}
	}
	if _, err := FromParams(with(minimal(), "IRI_TASK_DOWNLOAD_SIZE_LIMIT", "40000000", "IRI_TASK_VIEW_SIZE_LIMIT", "10000000")); err != nil {
		t.Errorf("limits that fit: %v", err)
	}
}
