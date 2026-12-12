package config

import (
	"strings"
	"testing"
)

func TestCEKnobs(t *testing.T) {
	c, err := FromParams(minimal())
	if err != nil {
		t.Fatal(err)
	}
	if c.CE != (CEConfig{Exclusive: CEExclusiveHonor, MultiNode: CEMultiNodeAuto, RouterInfo: "condor_ce_job_router_info"}) {
		t.Errorf("defaults = %+v", c.CE)
	}
	c, err = FromParams(with(minimal(), "IRI_CE_EXCLUSIVE", "Ignore", "IRI_CE_MULTINODE", "false", "IRI_CE_JOB_ROUTER_INFO", "/usr/bin/x"))
	if err != nil {
		t.Fatal(err)
	}
	if c.CE != (CEConfig{Exclusive: CEExclusiveIgnore, MultiNode: CEMultiNodeNo, RouterInfo: "/usr/bin/x"}) {
		t.Errorf("set = %+v", c.CE)
	}
	for _, kv := range [][2]string{{"IRI_CE_EXCLUSIVE", "sometimes"}, {"IRI_CE_MULTINODE", "maybe"}} {
		_, err := FromParams(with(minimal(), kv[0], kv[1]))
		if err == nil || !strings.Contains(err.Error(), kv[0]) {
			t.Errorf("%s=%s: err = %v, want one naming the knob", kv[0], kv[1], err)
		}
	}
}
