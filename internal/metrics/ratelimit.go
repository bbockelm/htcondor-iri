package metrics

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
)

// limitsCollector exports the rate limits' own counters
// (ratelimit.Incoming and Gate keep them) when Prometheus asks: nothing
// is counted twice.
type limitsCollector struct {
	mu    sync.Mutex
	in    *ratelimit.Incoming
	gates []*ratelimit.Gate

	refused, inFlight, clients, evicted                          *prometheus.Desc
	calls, waited, busy, canceled, waitSeconds, outgoingInFlight *prometheus.Desc
}

func newLimitsCollector(m *Metrics) *limitsCollector {
	d := func(name, help string, counter bool, labels ...string) *prometheus.Desc {
		full := prometheus.BuildFQName(Namespace, "", name)
		if counter {
			m.help[full] = help
			m.labels[full] = labels
		}
		return prometheus.NewDesc(full, help, labels, nil)
	}
	return &limitsCollector{
		refused:          d("ratelimit_refused_total", "Requests the rate limits refused, by the limit that refused them.", true, "reason"),
		inFlight:         d("ratelimit_in_flight", "Requests in progress.", false),
		clients:          d("ratelimit_clients", "Clients (accounts and addresses) the per-client limits track.", false),
		evicted:          d("ratelimit_evictions_total", "Clients the per-client limits forgot to stay within their bound.", true),
		calls:            d("outgoing_calls_total", "Calls to the schedd or htcondordb let through their limit.", true, "target"),
		waited:           d("outgoing_waited_total", "Calls to the schedd or htcondordb that waited for room before they went.", true, "target"),
		busy:             d("outgoing_busy_total", "Calls to the schedd or htcondordb refused after waiting as long as allowed.", true, "target"),
		canceled:         d("outgoing_canceled_total", "Calls to the schedd or htcondordb whose caller gave up while waiting.", true, "target"),
		waitSeconds:      d("outgoing_wait_seconds_total", "Time calls to the schedd or htcondordb spent waiting for room.", true, "target"),
		outgoingInFlight: d("outgoing_in_flight", "Calls to the schedd or htcondordb in progress.", false, "target"),
	}
}

// SetLimits names the request limits and the outgoing gates whose
// counters the metrics export. Each gate's Name is its target label.
func (m *Metrics) SetLimits(in *ratelimit.Incoming, gates ...*ratelimit.Gate) {
	if m == nil {
		return
	}
	m.limits.mu.Lock()
	defer m.limits.mu.Unlock()
	m.limits.in = in
	m.limits.gates = gates
}

func (c *limitsCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{c.refused, c.inFlight, c.clients, c.evicted, c.calls, c.waited, c.busy, c.canceled, c.waitSeconds, c.outgoingInFlight} {
		ch <- d
	}
}

func (c *limitsCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	in, gates := c.in, c.gates
	c.mu.Unlock()
	if in != nil {
		s := in.Stats()
		for reason, n := range s.Refused {
			ch <- prometheus.MustNewConstMetric(c.refused, prometheus.CounterValue, float64(n), string(reason))
		}
		ch <- prometheus.MustNewConstMetric(c.inFlight, prometheus.GaugeValue, float64(s.InFlight))
		ch <- prometheus.MustNewConstMetric(c.clients, prometheus.GaugeValue, float64(s.Clients))
		ch <- prometheus.MustNewConstMetric(c.evicted, prometheus.CounterValue, float64(s.Evicted))
	}
	for _, g := range gates {
		if g == nil {
			continue
		}
		s, name := g.Stats(), g.Name()
		ch <- prometheus.MustNewConstMetric(c.calls, prometheus.CounterValue, float64(s.Calls), name)
		ch <- prometheus.MustNewConstMetric(c.waited, prometheus.CounterValue, float64(s.Waited), name)
		ch <- prometheus.MustNewConstMetric(c.busy, prometheus.CounterValue, float64(s.Busy), name)
		ch <- prometheus.MustNewConstMetric(c.canceled, prometheus.CounterValue, float64(s.Canceled), name)
		ch <- prometheus.MustNewConstMetric(c.waitSeconds, prometheus.CounterValue, s.WaitTime.Seconds(), name)
		ch <- prometheus.MustNewConstMetric(c.outgoingInFlight, prometheus.GaugeValue, float64(s.InFlight), name)
	}
}
