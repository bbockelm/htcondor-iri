package config

import (
	"strings"
	"testing"
)

// TestMetricsListen: the open /metrics listener is loopback unless
// IRI_METRICS_LISTEN_ALLOW_REMOTE says otherwise.
func TestMetricsListen(t *testing.T) {
	cases := []struct {
		listen, allow string
		ok            bool
	}{
		{"127.0.0.1:9464", "", true},
		{"[::1]:9464", "", true},
		{"localhost:9464", "", true},
		{":9464", "", false},
		{"0.0.0.0:9464", "", false},
		{"10.1.2.3:9464", "", false},
		{"metrics.example.org:9464", "", false},
		{"10.1.2.3:9464", "true", true},
		{":9464", "true", true},
		{"10.1.2.3", "true", false},
	}
	for _, c := range cases {
		p := params{"IRI_FACILITY_NAME": "T", "IRI_FACILITY_SHORT_NAME": "t", "IRI_METRICS_LISTEN": c.listen}
		if c.allow != "" {
			p["IRI_METRICS_LISTEN_ALLOW_REMOTE"] = c.allow
		}
		_, err := FromParams(p)
		if got := err == nil || !strings.Contains(err.Error(), "IRI_METRICS_LISTEN"); got != c.ok {
			t.Errorf("%q allow=%q: %v", c.listen, c.allow, err)
		}
	}
	if len(cases) != 10 {
		t.Fatal(len(cases))
	}
}
