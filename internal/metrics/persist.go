package metrics

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/PelicanPlatform/classad/classad"
)

// Table is the htcondordb table the counters are kept in. Only the
// server's identity writes it (HTCONDORDB_TABLE_IRI_METRICS_OWNER).
const Table = "iri_metrics"

// Row kinds of the table: one totals row per server instance, and one
// row per instance and hour.
const (
	kindTotals = "totals"
	kindHour   = "hour"
)

// DB is the part of htcondordb the counters are kept in: store.Mirror,
// or store.Memory in tests.
type DB interface {
	// Query returns the ads (ClassAd text) of table matching constraint,
	// at most limit of them; a table that does not exist has none.
	Query(ctx context.Context, table, constraint string, limit int) ([]string, error)
	// Write stores puts and removes deletes in one transaction, creating
	// the table when needed.
	Write(ctx context.Context, table string, puts map[string]string, deletes []string) error
}

// PersistOptions configures a Persister.
type PersistOptions struct {
	DB DB
	// Instance names this server among those sharing the table. Each
	// instance keeps its own rows, so the totals of several servers are
	// never added into one another; two processes must not share a name.
	Instance string
	// Interval is how often the counters are written. Default 60 s.
	Interval time.Duration
	// Retention is how long hour rows are kept. Default 14 days.
	Retention time.Duration
	// History, when set, is read every Interval to count the API's jobs
	// and tasks as they leave the queue.
	History HistoryMirror
	Logger  *slog.Logger
}

// Persister keeps the counters in htcondordb: it loads this instance's
// totals at start, writes them every Interval and at a clean stop, and
// keeps an hour-by-hour history of the main counts.
type Persister struct {
	m       *Metrics
	o       PersistOptions
	log     *slog.Logger
	process string
	follow  *follower

	mu      sync.Mutex
	lastRaw map[string]series
	hours   map[int64]*Bucket // this instance's hour buckets, by hour
	dirty   map[int64]bool    // buckets changed since the last write
	pruned  int64             // the hour retention last ran in
}

// NewPersister returns a Persister for m. It reads and writes nothing
// until Load.
func (m *Metrics) NewPersister(o PersistOptions) *Persister {
	if o.Interval <= 0 {
		o.Interval = time.Minute
	}
	if o.Retention <= 0 {
		o.Retention = 14 * 24 * time.Hour
	}
	log := o.Logger
	if log == nil {
		log = slog.Default()
	}
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return &Persister{
		m: m, o: o, log: log, process: hex.EncodeToString(b),
		follow:  newFollower(m, o.History),
		lastRaw: map[string]series{},
		hours:   map[int64]*Bucket{},
		dirty:   map[int64]bool{},
	}
}

// Instance is the name the persister keeps its rows under.
func (p *Persister) Instance() string { return p.o.Instance }

// Interval is how often the counters are written.
func (p *Persister) Interval() time.Duration { return p.o.Interval }

// Retention is how long hour rows are kept.
func (p *Persister) Retention() time.Duration { return p.o.Retention }

func totalsKey(instance string) string { return kindTotals + "/" + instance }

func hourKey(instance string, hour int64) string {
	return fmt.Sprintf("%s/%s/%d", kindHour, instance, hour)
}

// Load reads this instance's stored totals, its current hour and the
// history watermark. Call it before /metrics is first served: the
// counters continue from the stored totals only when they are installed
// before any value is served.
func (p *Persister) Load(ctx context.Context) error {
	if p.m.baseLoaded() {
		return nil
	}
	if p.o.DB == nil {
		p.m.setBase(nil, false)
		return nil
	}
	inst := classad.Quote(p.o.Instance)
	rows, err := p.o.DB.Query(ctx, Table, fmt.Sprintf("Kind == %q && Instance == %s", kindTotals, inst), 2)
	if err != nil {
		return fmt.Errorf("reading %s: %w", Table, err)
	}
	stored := map[string]series{}
	clean := false
	var mark int64
	for _, text := range rows {
		ad, err := parseAd(text)
		if err != nil {
			return fmt.Errorf("reading %s: %w", Table, err)
		}
		if s, _ := ad.EvaluateAttrString("Instance"); s != p.o.Instance {
			continue
		}
		clean, _ = ad.EvaluateAttrBool("Clean")
		mark, _ = ad.EvaluateAttrInt("HistoryWatermark")
		updated, _ := ad.EvaluateAttrInt("Updated")
		if !clean && time.Since(time.Unix(updated, 0)) < 2*p.o.Interval {
			p.log.Warn("metrics: this instance's stored totals were written moments ago by a process that has not stopped; if another server runs with the same IRI_METRICS_INSTANCE, give each its own",
				"instance", p.o.Instance)
		}
		js, _ := ad.EvaluateAttrString("Counters")
		var list []series
		if js != "" {
			if err := json.Unmarshal([]byte(js), &list); err != nil {
				return fmt.Errorf("reading %s: the stored counters: %w", Table, err)
			}
		}
		for _, s := range list {
			if _, known := p.m.help[s.Name]; known && s.Value > 0 {
				stored[seriesKey(s.Name, s.Labels)] = s
			}
		}
	}
	hour := hourOf(p.m.now())
	hrows, err := p.o.DB.Query(ctx, Table, fmt.Sprintf("Kind == %q && Instance == %s && Hour == %d", kindHour, inst, hour), 2)
	if err != nil {
		return fmt.Errorf("reading %s: %w", Table, err)
	}
	p.mu.Lock()
	for _, text := range hrows {
		if ad, err := parseAd(text); err == nil {
			b := decodeBucket(ad)
			if cur := p.hours[hour]; cur != nil {
				b.add(cur)
			}
			p.hours[hour] = &b
		}
	}
	p.mu.Unlock()
	p.follow.mark = max(p.follow.mark, mark)
	p.m.setBase(stored, clean)
	p.log.Info("metrics: counters loaded from htcondordb", "instance", p.o.Instance, "series", len(stored), "continued", clean)
	return nil
}

// Run writes the counters every Interval until ctx ends, then once more,
// marked as a clean stop. Until Load succeeds it retries Load instead:
// writing before would replace the stored totals.
func (p *Persister) Run(ctx context.Context) {
	t := time.NewTicker(p.o.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if p.o.DB != nil && p.m.baseLoaded() {
				if err := p.Save(sctx, true); err != nil {
					p.log.Warn("metrics: the counters were not written at stop", "error", err)
				}
			}
			return
		case <-t.C:
		}
		p.Tick(ctx)
	}
}

// Tick is one Interval's work: Load if it has not succeeded, the history
// read, and a write.
func (p *Persister) Tick(ctx context.Context) {
	if p.o.DB == nil {
		// Nothing to keep the counters in: the hours stay in memory.
		p.mu.Lock()
		p.accrue(p.m.rawCounters(), p.m.now())
		p.mu.Unlock()
		return
	}
	if !p.m.baseLoaded() {
		if err := p.Load(ctx); err != nil {
			p.log.Warn("metrics: cannot read the stored counters yet; nothing is written until they are read", "error", err)
			p.m.persists.WithLabelValues("error").Inc()
			return
		}
	}
	if err := p.follow.poll(ctx, p.m.now().Unix()); err != nil {
		p.log.Warn("metrics: history read failed", "error", err)
	}
	if err := p.Save(ctx, false); err != nil {
		p.log.Warn("metrics: cannot write the counters", "error", err)
	}
}

// Save writes this instance's totals and changed hour rows, and removes
// hour rows past Retention (once an hour). clean marks the totals as
// written at a clean stop.
func (p *Persister) Save(ctx context.Context, clean bool) error {
	now := p.m.now()
	raw := p.m.rawCounters()
	p.mu.Lock()
	p.accrue(raw, now)
	life := p.m.lifetimeCounters(raw)
	puts := map[string]string{totalsKey(p.o.Instance): p.encodeTotals(life, now, clean)}
	for h := range p.dirty {
		if b := p.hours[h]; b != nil {
			puts[hourKey(p.o.Instance, h)] = encodeBucket(p.o.Instance, *b, now)
		}
	}
	cutoff := hourOf(now.Add(-p.o.Retention))
	for h := range p.hours {
		if h < cutoff {
			delete(p.hours, h)
		}
	}
	prune := hourOf(now) != p.pruned
	p.mu.Unlock()

	var deletes []string
	if prune {
		old, err := p.o.DB.Query(ctx, Table, fmt.Sprintf("Kind == %q && Hour < %d", kindHour, cutoff), 10000)
		if err == nil {
			for _, text := range old {
				if ad, err := parseAd(text); err == nil {
					if k, ok := ad.EvaluateAttrString("Key"); ok && strings.HasPrefix(k, kindHour+"/") {
						deletes = append(deletes, k)
					}
				}
			}
		}
	}
	err := p.o.DB.Write(ctx, Table, puts, deletes)
	if err != nil {
		p.m.persists.WithLabelValues("error").Inc()
		return fmt.Errorf("writing %s: %w", Table, err)
	}
	p.m.persists.WithLabelValues("ok").Inc()
	p.m.persistLast.Set(float64(now.Unix()))
	p.mu.Lock()
	clear(p.dirty)
	if prune {
		p.pruned = hourOf(now)
	}
	p.mu.Unlock()
	return nil
}

// accrue adds what each counter gained since the last call to the
// current hour's bucket. p.mu is held.
func (p *Persister) accrue(raw map[string]series, now time.Time) {
	h := hourOf(now)
	b := p.hours[h]
	if b == nil {
		b = &Bucket{Hour: h}
		p.hours[h] = b
	}
	for k, s := range raw {
		d := s.Value - p.lastRaw[k].Value
		if d > 0 {
			b.count(s, d)
		}
	}
	p.lastRaw = raw
	p.dirty[h] = true
}

func (p *Persister) encodeTotals(life map[string]series, now time.Time, clean bool) string {
	list := make([]series, 0, len(life))
	for _, k := range slices.Sorted(maps.Keys(life)) {
		if s := life[k]; s.Value > 0 {
			list = append(list, s)
		}
	}
	js, _ := json.Marshal(list)
	ad := classad.New()
	ad.InsertAttrString("MyType", "IriMetricsTotals")
	ad.InsertAttrString("Kind", kindTotals)
	ad.InsertAttrString("Key", totalsKey(p.o.Instance))
	ad.InsertAttrString("Instance", p.o.Instance)
	ad.InsertAttrString("Process", p.process)
	ad.InsertAttr("Updated", now.Unix())
	ad.InsertAttrBool("Clean", clean)
	ad.InsertAttr("HistoryWatermark", p.follow.mark)
	ad.InsertAttrString("Counters", string(js))
	return ad.MarshalOld()
}

func hourOf(t time.Time) int64 { return t.Unix() / 3600 * 3600 }

func parseAd(text string) (*classad.ClassAd, error) {
	if t := strings.TrimSpace(text); strings.HasPrefix(t, "[") {
		return classad.Parse(t)
	}
	return classad.ParseOld(text)
}

// Bucket is one hour's counts. Each instance writes its own; Hours adds
// the instances' buckets of each hour together.
type Bucket struct {
	// Hour is the hour's start (Unix time).
	Hour            int64   `json:"t"`
	Requests        float64 `json:"requests"`
	ClientErrors    float64 `json:"client_errors"`
	ServerErrors    float64 `json:"server_errors"`
	AuthRefused     float64 `json:"auth_refused"`
	RateLimited     float64 `json:"rate_limited"`
	JobsSubmitted   float64 `json:"jobs_submitted"`
	JobsCanceled    float64 `json:"jobs_canceled"`
	TasksSubmitted  float64 `json:"tasks_submitted"`
	Logins          float64 `json:"logins"`
	TokensMinted    float64 `json:"tokens_minted"`
	ScheddWaits     float64 `json:"schedd_waits"`
	HTCondorDBWaits float64 `json:"htcondordb_waits"`
}

// bucketFields are the Bucket's counts and their attribute names.
var bucketFields = []struct {
	attr string
	f    func(*Bucket) *float64
}{
	{"Requests", func(b *Bucket) *float64 { return &b.Requests }},
	{"ClientErrors", func(b *Bucket) *float64 { return &b.ClientErrors }},
	{"ServerErrors", func(b *Bucket) *float64 { return &b.ServerErrors }},
	{"AuthRefused", func(b *Bucket) *float64 { return &b.AuthRefused }},
	{"RateLimited", func(b *Bucket) *float64 { return &b.RateLimited }},
	{"JobsSubmitted", func(b *Bucket) *float64 { return &b.JobsSubmitted }},
	{"JobsCanceled", func(b *Bucket) *float64 { return &b.JobsCanceled }},
	{"TasksSubmitted", func(b *Bucket) *float64 { return &b.TasksSubmitted }},
	{"Logins", func(b *Bucket) *float64 { return &b.Logins }},
	{"TokensMinted", func(b *Bucket) *float64 { return &b.TokensMinted }},
	{"ScheddWaits", func(b *Bucket) *float64 { return &b.ScheddWaits }},
	{"HTCondorDBWaits", func(b *Bucket) *float64 { return &b.HTCondorDBWaits }},
}

// count adds d of the counter s to the bucket's counts it feeds.
func (b *Bucket) count(s series, d float64) {
	l := s.Labels
	switch s.Name {
	case Namespace + "_http_requests_total":
		b.Requests += d
		switch {
		case strings.HasPrefix(l["code"], "5"):
			b.ServerErrors += d
		case strings.HasPrefix(l["code"], "4"):
			b.ClientErrors += d
		}
	case Namespace + "_auth_total":
		if l["outcome"] == AuthRefused {
			b.AuthRefused += d
		}
	case Namespace + "_ratelimit_refused_total":
		b.RateLimited += d
	case Namespace + "_jobs_total":
		if l["outcome"] == OutcomeOK {
			switch l["action"] {
			case ActionSubmit:
				b.JobsSubmitted += d
			case ActionCancel:
				b.JobsCanceled += d
			}
		}
	case Namespace + "_tasks_total":
		if l["outcome"] == OutcomeOK {
			b.TasksSubmitted += d
		}
	case Namespace + "_web_logins_total":
		if l["outcome"] == "ok" {
			b.Logins += d
		}
	case Namespace + "_tokens_minted_total":
		if l["outcome"] == "ok" {
			b.TokensMinted += d
		}
	case Namespace + "_outgoing_waited_total":
		switch l["target"] {
		case "schedd":
			b.ScheddWaits += d
		case "htcondordb":
			b.HTCondorDBWaits += d
		}
	}
}

func (b *Bucket) add(o *Bucket) {
	for _, f := range bucketFields {
		*f.f(b) += *f.f(o)
	}
}

func encodeBucket(instance string, b Bucket, now time.Time) string {
	ad := classad.New()
	ad.InsertAttrString("MyType", "IriMetricsHour")
	ad.InsertAttrString("Kind", kindHour)
	ad.InsertAttrString("Key", hourKey(instance, b.Hour))
	ad.InsertAttrString("Instance", instance)
	ad.InsertAttr("Hour", b.Hour)
	ad.InsertAttr("Updated", now.Unix())
	for _, f := range bucketFields {
		ad.InsertAttrFloat(f.attr, *f.f(&b))
	}
	return ad.MarshalOld()
}

// HourRow is the table row of instance's bucket b, for fixtures: its key
// and its ad.
func HourRow(instance string, b Bucket) (key, text string) {
	return hourKey(instance, b.Hour), encodeBucket(instance, b, time.Unix(b.Hour, 0))
}

func decodeBucket(ad *classad.ClassAd) Bucket {
	var b Bucket
	b.Hour, _ = ad.EvaluateAttrInt("Hour")
	for _, f := range bucketFields {
		if v, ok := ad.EvaluateAttrNumber(f.attr); ok && v > 0 {
			*f.f(&b) = v
		}
	}
	return b
}

// maxHourRows bounds one read of the hour rows.
const maxHourRows = 100000

// Hours returns the hour buckets from since on, every instance's added
// together, oldest first; the hours with nothing are left out. Without a
// DB (or when it cannot be read: err is then set too) they are this
// instance's alone, from memory.
func (p *Persister) Hours(ctx context.Context, since time.Time) ([]Bucket, error) {
	floor := hourOf(since)
	sum := map[int64]*Bucket{}
	var err error
	if p.o.DB != nil {
		var rows []string
		rows, err = p.o.DB.Query(ctx, Table, fmt.Sprintf("Kind == %q && Hour >= %d", kindHour, floor), maxHourRows)
		if err == nil {
			for _, text := range rows {
				ad, perr := parseAd(text)
				if perr != nil {
					continue
				}
				b := decodeBucket(ad)
				if b.Hour < floor {
					continue
				}
				if s := sum[b.Hour]; s != nil {
					s.add(&b)
				} else {
					sum[b.Hour] = &b
				}
			}
		}
	}
	if p.o.DB == nil || err != nil {
		p.mu.Lock()
		// Brought up to this moment: nothing writes them out.
		p.accrue(p.m.rawCounters(), p.m.now())
		for h, b := range p.hours {
			if h >= floor {
				c := *b
				sum[h] = &c
			}
		}
		p.mu.Unlock()
	}
	out := make([]Bucket, 0, len(sum))
	for _, b := range sum {
		out = append(out, *b)
	}
	slices.SortFunc(out, func(a, b Bucket) int { return cmp.Compare(a.Hour, b.Hour) })
	return out, err
}

// InstanceInfo is one server instance's totals row.
type InstanceInfo struct {
	Instance string `json:"instance"`
	Updated  int64  `json:"updated"`
	// Running: the row was not written at a clean stop.
	Running bool `json:"running"`
}

// Instances lists the instances that keep counters in the table.
func (p *Persister) Instances(ctx context.Context) ([]InstanceInfo, error) {
	if p.o.DB == nil {
		return nil, errors.New("metrics: no htcondordb")
	}
	rows, err := p.o.DB.Query(ctx, Table, fmt.Sprintf("Kind == %q", kindTotals), 1000)
	if err != nil {
		return nil, err
	}
	out := make([]InstanceInfo, 0, len(rows))
	for _, text := range rows {
		ad, err := parseAd(text)
		if err != nil {
			continue
		}
		var in InstanceInfo
		in.Instance, _ = ad.EvaluateAttrString("Instance")
		in.Updated, _ = ad.EvaluateAttrInt("Updated")
		clean, _ := ad.EvaluateAttrBool("Clean")
		in.Running = !clean
		out = append(out, in)
	}
	slices.SortFunc(out, func(a, b InstanceInfo) int { return cmp.Compare(a.Instance, b.Instance) })
	return out, nil
}
