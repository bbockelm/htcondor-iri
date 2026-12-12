package config

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestJobsDefaults(t *testing.T) {
	c, err := FromParams(minimal())
	if err != nil {
		t.Fatal(err)
	}
	if c.Jobs.APExclusive != ExclusiveIgnore || c.Jobs.RecentWindow != 24*time.Hour || c.Jobs.CustomAttributes != nil {
		t.Errorf("jobs defaults = %+v", c.Jobs)
	}
}

func TestJobsKnobs(t *testing.T) {
	c, err := FromParams(with(minimal(),
		"IRI_AP_EXCLUSIVE", "Reject",
		"IRI_JOB_RECENT_WINDOW", "600",
		"IRI_CUSTOM_ATTRIBUTES", "constraint=IriConstraint, gpu.kind=WantGPUKind",
	))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"constraint": "IriConstraint", "gpu.kind": "WantGPUKind"}
	if c.Jobs.APExclusive != ExclusiveReject || c.Jobs.RecentWindow != 10*time.Minute || !reflect.DeepEqual(c.Jobs.CustomAttributes, want) {
		t.Errorf("jobs = %+v", c.Jobs)
	}
}

func TestJobsKnobsRefused(t *testing.T) {
	cases := map[string][]string{
		"IRI_AP_EXCLUSIVE":      {"IRI_AP_EXCLUSIVE", "whole_machine"},
		"IRI_JOB_RECENT_WINDOW": {"IRI_JOB_RECENT_WINDOW", "-5"},
		"not key=JobAttribute":  {"IRI_CUSTOM_ATTRIBUTES", "novalue"},
		"sets itself":           {"IRI_CUSTOM_ATTRIBUTES", "x=Owner"},
		"test job mark":         {"IRI_CUSTOM_ATTRIBUTES", "x=IriTestJob"},
		"resource":              {"IRI_CUSTOM_ATTRIBUTES", "x=iriresource"},
		"listed twice":          {"IRI_CUSTOM_ATTRIBUTES", "x=A x=B"},
		"bad attribute":         {"IRI_CUSTOM_ATTRIBUTES", "x=1A"},
	}
	for want, kv := range cases {
		_, err := FromParams(with(minimal(), kv...))
		var ce *Error
		if !errors.As(err, &ce) {
			t.Errorf("%v: err = %v, want a configuration error", kv, err)
			continue
		}
		if want == "test job mark" || want == "resource" {
			want = "sets itself"
		}
		if want == "bad attribute" {
			want = "not key=JobAttribute"
		}
		if !strings.Contains(err.Error(), want) && !strings.Contains(err.Error(), kv[0]) {
			t.Errorf("%v: %v does not mention %q", kv, err, want)
		}
	}
}

func TestQueueNames(t *testing.T) {
	cases := map[string][]string{
		"":              {"default"},
		"debug":         {"debug"},
		"debug,default": {"debug", "default"},
		"a b\tc":        {"a", "b", "c"},
	}
	for in, want := range cases {
		if got := (ComputeResource{Queue: in}).QueueNames(); !reflect.DeepEqual(got, want) {
			t.Errorf("QueueNames(%q) = %v, want %v", in, got, want)
		}
	}
}
