package metrics

import (
	"cmp"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
)

// series is one counter series and its value.
type series struct {
	Name   string            `json:"n"`
	Labels map[string]string `json:"l,omitempty"`
	Value  float64           `json:"v"`
}

// seriesKey names a series: its family and its labels, sorted.
func seriesKey(name string, labels map[string]string) string {
	if len(labels) == 0 {
		return name
	}
	var b strings.Builder
	b.WriteString(name)
	b.WriteByte('{')
	for i, k := range slices.Sorted(maps.Keys(labels)) {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(strconv.Quote(labels[k]))
	}
	b.WriteByte('}')
	return b.String()
}

// baseState is what the counters continue from: the totals stored for
// this instance.
//
// lifetime is the stored totals, whatever the last process's end: the
// totals the next write stores are lifetime plus this process's counts.
// exposed is what /metrics adds to this process's counts: the values the
// last process served at its last write, when it ended cleanly (that
// write was its last answer's values, and the series go on without a
// drop); nothing otherwise. After a crash the last write can be behind
// what was last served, and a counter that goes down reads to Prometheus
// as a reset whose increase is the whole value; starting again from zero
// is an ordinary reset. Each write stores what is served (exposed plus
// this process's counts) beside the lifetime totals.
type baseState struct {
	mu       sync.Mutex
	loaded   bool
	served   bool // exposed values have been read: exposed is fixed
	lifetime map[string]series
	exposed  map[string]series
}

// setBase installs the totals read for this instance: lifetime, and
// lastServed, what the last process served at its last write. clean
// says that process ended cleanly. Once /metrics or the daemon ad has
// read a value, the exposed base stays as it is.
func (m *Metrics) setBase(lifetime, lastServed map[string]series, clean bool) {
	m.base.mu.Lock()
	defer m.base.mu.Unlock()
	m.base.loaded = true
	m.base.lifetime = lifetime
	if clean && !m.base.served {
		m.base.exposed = lastServed
	}
}

// baseLoaded reports whether the stored totals have been read.
func (m *Metrics) baseLoaded() bool {
	m.base.mu.Lock()
	defer m.base.mu.Unlock()
	return m.base.loaded
}

func (m *Metrics) exposedBase() map[string]series {
	m.base.mu.Lock()
	defer m.base.mu.Unlock()
	m.base.served = true
	return m.base.exposed
}

// gatherRaw is the registry's metrics: this process's counts alone.
func (m *Metrics) gatherRaw() []*dto.MetricFamily {
	fams, _ := m.reg.Gather()
	return fams
}

// rawCounters are this process's counter series.
func (m *Metrics) rawCounters() map[string]series {
	out := map[string]series{}
	for _, f := range m.gatherRaw() {
		if f.GetType() != dto.MetricType_COUNTER || !strings.HasPrefix(f.GetName(), Namespace+"_") {
			continue
		}
		for _, mt := range f.GetMetric() {
			s := series{Name: f.GetName(), Labels: labelsOf(mt), Value: mt.GetCounter().GetValue()}
			out[seriesKey(s.Name, s.Labels)] = s
		}
	}
	return out
}

// lifetimeCounters are the totals to store: the stored base plus this
// process's counts.
func (m *Metrics) lifetimeCounters(raw map[string]series) map[string]series {
	m.base.mu.Lock()
	base := m.base.lifetime
	m.base.mu.Unlock()
	return addSeries(base, raw)
}

// servedCounters are the counters as /metrics serves them now: the
// exposed base plus this process's counts.
func (m *Metrics) servedCounters(raw map[string]series) map[string]series {
	return addSeries(m.exposedBase(), raw)
}

func addSeries(base, raw map[string]series) map[string]series {
	out := make(map[string]series, len(raw)+len(base))
	for k, s := range base {
		out[k] = s
	}
	for k, s := range raw {
		if b, ok := out[k]; ok {
			s.Value += b.Value
		}
		out[k] = s
	}
	return out
}

func labelsOf(mt *dto.Metric) map[string]string {
	if len(mt.GetLabel()) == 0 {
		return nil
	}
	out := make(map[string]string, len(mt.GetLabel()))
	for _, lp := range mt.GetLabel() {
		out[lp.GetName()] = lp.GetValue()
	}
	return out
}

func labelOf(mt *dto.Metric, name string) string {
	for _, lp := range mt.GetLabel() {
		if lp.GetName() == name {
			return lp.GetValue()
		}
	}
	return ""
}

// Gatherer is what /metrics serves: the registry's metrics with the
// exposed base added to each counter, and the stored series this process
// has not counted yet.
func (m *Metrics) Gatherer() prometheus.Gatherer {
	return prometheus.GathererFunc(m.gatherExposed)
}

// maxBaseSeries bounds the stored series added to the served ones.
const maxBaseSeries = 5000

func (m *Metrics) gatherExposed() ([]*dto.MetricFamily, error) {
	fams, err := m.reg.Gather()
	base := m.exposedBase()
	if len(base) == 0 {
		return fams, err
	}
	byName := map[string]*dto.MetricFamily{}
	for _, f := range fams {
		byName[f.GetName()] = f
	}
	seen := map[string]bool{}
	for _, f := range fams {
		if f.GetType() != dto.MetricType_COUNTER {
			continue
		}
		for _, mt := range f.GetMetric() {
			k := seriesKey(f.GetName(), labelsOf(mt))
			if b, ok := base[k]; ok {
				seen[k] = true
				mt.Counter.Value = new(mt.GetCounter().GetValue() + b.Value)
			}
		}
	}
	added := 0
	for _, k := range slices.Sorted(maps.Keys(base)) {
		b := base[k]
		help, known := m.help[b.Name]
		if seen[k] || !known || added >= maxBaseSeries {
			continue
		}
		f := byName[b.Name]
		if f == nil {
			f = &dto.MetricFamily{Name: new(b.Name), Help: new(help), Type: dto.MetricType_COUNTER.Enum()}
			byName[b.Name] = f
			fams = append(fams, f)
		} else if f.GetType() != dto.MetricType_COUNTER {
			continue
		}
		mt := &dto.Metric{Counter: &dto.Counter{Value: new(b.Value)}}
		for _, ln := range slices.Sorted(maps.Keys(b.Labels)) {
			mt.Label = append(mt.Label, &dto.LabelPair{Name: new(ln), Value: new(b.Labels[ln])})
		}
		f.Metric = append(f.Metric, mt)
		added++
	}
	for _, f := range fams {
		slices.SortFunc(f.Metric, func(a, b *dto.Metric) int {
			return cmp.Compare(seriesKey("", labelsOf(a)), seriesKey("", labelsOf(b)))
		})
	}
	slices.SortFunc(fams, func(a, b *dto.MetricFamily) int { return cmp.Compare(a.GetName(), b.GetName()) })
	return fams, err
}

// Values are the served metrics at one moment.
type Values []*dto.MetricFamily

// Served returns the metrics as /metrics serves them now.
func (m *Metrics) Served() Values {
	if m == nil {
		return nil
	}
	fams, _ := m.gatherExposed()
	return fams
}

// Sum is the total of family name's counter or gauge values over the
// series whose labels include every name/value pair of kv.
func (v Values) Sum(name string, kv ...string) float64 {
	var total float64
	for _, f := range v {
		if f.GetName() != name {
			continue
		}
	next:
		for _, mt := range f.GetMetric() {
			for i := 0; i+1 < len(kv); i += 2 {
				if labelOf(mt, kv[i]) != kv[i+1] {
					continue next
				}
			}
			switch {
			case mt.Counter != nil:
				total += mt.GetCounter().GetValue()
			case mt.Gauge != nil:
				total += mt.GetGauge().GetValue()
			}
		}
	}
	return total
}

// SumIf is the total of family name's values over the series whose
// labels match.
func (v Values) SumIf(name string, match func(labels map[string]string) bool) float64 {
	var total float64
	for _, f := range v {
		if f.GetName() != name {
			continue
		}
		for _, mt := range f.GetMetric() {
			if !match(labelsOf(mt)) {
				continue
			}
			switch {
			case mt.Counter != nil:
				total += mt.GetCounter().GetValue()
			case mt.Gauge != nil:
				total += mt.GetGauge().GetValue()
			}
		}
	}
	return total
}

// fixedValues are the values of the labels that take a fixed set:
// action, outcome (but a login's), kind and target.
var fixedValues = map[string]bool{
	ActionSubmit: true, ActionUpdate: true, ActionCancel: true,
	OutcomeOK: true, OutcomeReplay: true, OutcomeRefused: true, OutcomeBusy: true, OutcomeError: true,
	AuthAccepted: true, FinishedCompleted: true, FinishedFailed: true, FinishedCanceled: true,
	TokenWebSession: true, TokenIDToken: true, TokenSciToken: true,
	"schedd": true, "htcondordb": true,
}

// rateLimitReasons are the reasons a rate limit refuses a request.
var rateLimitReasons = map[string]bool{
	string(ratelimit.ReasonInFlight): true, string(ratelimit.ReasonGlobal): true, string(ratelimit.ReasonClient): true,
	string(ratelimit.ReasonWrite): true, string(ratelimit.ReasonLogin): true, string(ratelimit.ReasonAuthFailure): true,
}

// sanitize checks a stored series against the counter family it names:
// the same label names, and each value as the live counters would label
// it ("other" for a value they would not). ok is false for a family this
// server does not count or a series with other label names.
func (m *Metrics) sanitize(name string, labels map[string]string) (map[string]string, bool) {
	want, known := m.labels[name]
	if !known || len(labels) != len(want) {
		return nil, false
	}
	out := make(map[string]string, len(want))
	for _, l := range want {
		v, ok := labels[l]
		if !ok {
			return nil, false
		}
		out[l] = m.labelValue(name, l, v)
	}
	return out, true
}

// labelValue is v as the live counters label it.
func (m *Metrics) labelValue(name, label, v string) string {
	switch {
	case label == "operation" && strings.HasPrefix(name, Namespace+"_tasks_"):
		return taskOp(v)
	case label == "operation":
		return m.ops.value(v)
	case label == "resource":
		return m.resource(v)
	case label == "provider":
		return m.providers.value(v)
	case label == "reason" && name == Namespace+"_ratelimit_refused_total":
		if rateLimitReasons[v] {
			return v
		}
		return Other
	case label == "reason", label == "outcome" && name == Namespace+"_web_logins_total":
		return m.reasons.value(v)
	case label == "code":
		code, err := strconv.Atoi(v)
		if err != nil {
			return Other
		}
		return statusLabel(code)
	case fixedValues[v]:
		return v
	}
	return Other
}
