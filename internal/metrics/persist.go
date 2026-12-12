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

// Row kinds of the table: one totals row per server instance, one row
// per instance and hour, and one per instance, hour and user who moved
// files through the API.
const (
	kindTotals   = "totals"
	kindHour     = "hour"
	kindUserHour = "userhour"
)

// DB is the part of htcondordb the counters are kept in: store.Mirror,
// or store.Memory in tests.
type DB interface {
	// Query returns the ads (ClassAd text) of table matching constraint,
	// at most limit of them; a table that does not exist has none.
	Query(ctx context.Context, table, constraint string, limit int) ([]string, error)
	// QueryKeys returns the keys of table's ads matching constraint.
	QueryKeys(ctx context.Context, table, constraint string) ([]string, error)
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
	// Retention is how long hour rows are kept, and how long the totals
	// row of an instance that writes nothing more is. Default 14 days.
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

	mu         sync.Mutex
	lastRaw    map[string]series
	hours      map[int64]*Bucket                // this instance's hour buckets, by hour
	dirty      map[int64]bool                   // buckets changed since the last write
	users      map[int64]map[string]*UserBucket // this instance's user buckets, by hour and user
	dirtyUsers map[int64]map[string]bool
	pruned     int64 // the hour retention last ran in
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
	p := &Persister{
		m: m, o: o, log: log, process: hex.EncodeToString(b),
		follow:     newFollower(m, o.History),
		lastRaw:    map[string]series{},
		hours:      map[int64]*Bucket{},
		dirty:      map[int64]bool{},
		users:      map[int64]map[string]*UserBucket{},
		dirtyUsers: map[int64]map[string]bool{},
	}
	m.mu.Lock()
	m.persister = p
	m.mu.Unlock()
	return p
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

func userHourKey(instance, user string, hour int64) string {
	return fmt.Sprintf("%s/%s/%d/%s", kindUserHour, instance, hour, user)
}

// Load reads this instance's stored totals, its current hour and the
// history watermark. Call it before /metrics is first served: the
// counters continue from the stored totals only when they are installed
// before any value is served.
//
// Each stored series must have its family's label names; its values are
// labelled as the live counters label them.
func (p *Persister) Load(ctx context.Context) error {
	if p.m.baseLoaded() {
		return nil
	}
	if p.o.DB == nil {
		p.m.setBase(nil, nil, false)
		return nil
	}
	inst := classad.Quote(p.o.Instance)
	rows, err := p.o.DB.Query(ctx, Table, fmt.Sprintf("Kind == %q && Instance == %s", kindTotals, inst), 2)
	if err != nil {
		return fmt.Errorf("reading %s: %w", Table, err)
	}
	lifetime, served := map[string]series{}, map[string]series{}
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
		if lifetime, err = p.storedSeries(ad, "Counters"); err != nil {
			return err
		}
		if served, err = p.storedSeries(ad, "Served"); err != nil {
			return err
		}
	}
	hour := hourOf(p.m.now())
	hrows, err := p.o.DB.Query(ctx, Table, fmt.Sprintf("(Kind == %q || Kind == %q) && Instance == %s && Hour == %d",
		kindHour, kindUserHour, inst, hour), maxHourRows)
	if err != nil {
		return fmt.Errorf("reading %s: %w", Table, err)
	}
	p.mu.Lock()
	for _, text := range hrows {
		ad, err := parseAd(text)
		if err != nil {
			continue
		}
		if k, _ := ad.EvaluateAttrString("Kind"); k == kindUserHour {
			u := decodeUserBucket(ad)
			if u.User != "" {
				p.userBucket(hour, u.User).add(&u)
			}
			continue
		}
		b := decodeBucket(ad)
		if cur := p.hours[hour]; cur != nil {
			b.add(cur)
		}
		p.hours[hour] = &b
	}
	p.mu.Unlock()
	p.follow.mark = max(p.follow.mark, mark)
	p.m.setBase(lifetime, served, clean)
	p.log.Info("metrics: counters loaded from htcondordb", "instance", p.o.Instance, "series", len(lifetime), "continued", clean)
	return nil
}

// storedSeries reads the series list in attr of a totals row, keeping
// the series of families this server counts, labelled as it labels them.
func (p *Persister) storedSeries(ad *classad.ClassAd, attr string) (map[string]series, error) {
	out := map[string]series{}
	js, _ := ad.EvaluateAttrString(attr)
	if js == "" {
		return out, nil
	}
	var list []series
	if err := json.Unmarshal([]byte(js), &list); err != nil {
		return nil, fmt.Errorf("reading %s: the stored %s: %w", Table, attr, err)
	}
	for _, s := range list {
		labels, ok := p.m.sanitize(s.Name, s.Labels)
		if !ok || !(s.Value > 0) {
			continue
		}
		k := seriesKey(s.Name, labels)
		cur := out[k]
		out[k] = series{Name: s.Name, Labels: labels, Value: cur.Value + s.Value}
	}
	return out, nil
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
// read, and a write. Without a DB, the history read and the hours in
// memory.
func (p *Persister) Tick(ctx context.Context) {
	if p.o.DB == nil {
		if err := p.follow.poll(ctx, p.m.now().Unix()); err != nil {
			p.log.Warn("metrics: history read failed", "error", err)
		}
		now := p.m.now()
		p.mu.Lock()
		p.accrue(p.m.rawCounters(), now)
		p.pruneMemory(now)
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

// pruneMemory drops the hours past Retention. p.mu is held.
func (p *Persister) pruneMemory(now time.Time) {
	cutoff := hourOf(now.Add(-p.o.Retention))
	for h := range p.hours {
		if h < cutoff {
			delete(p.hours, h)
			delete(p.dirty, h)
		}
	}
	for h := range p.users {
		if h < cutoff {
			delete(p.users, h)
			delete(p.dirtyUsers, h)
		}
	}
}

// Save writes this instance's totals and changed hour rows. Once an hour
// it also removes the hour rows past Retention, and the totals rows of
// instances that have written nothing for as long. clean marks the
// totals as written at a clean stop.
func (p *Persister) Save(ctx context.Context, clean bool) error {
	now := p.m.now()
	raw := p.m.rawCounters()
	p.mu.Lock()
	p.accrue(raw, now)
	p.pruneMemory(now)
	life := p.m.lifetimeCounters(raw)
	served := p.m.servedCounters(raw)
	puts := map[string]string{totalsKey(p.o.Instance): p.encodeTotals(life, served, now, clean)}
	for h := range p.dirty {
		if b := p.hours[h]; b != nil {
			puts[hourKey(p.o.Instance, h)] = encodeBucket(p.o.Instance, *b, now)
		}
	}
	for h, us := range p.dirtyUsers {
		for u := range us {
			if b := p.users[h][u]; b != nil {
				puts[userHourKey(p.o.Instance, u, h)] = encodeUserBucket(p.o.Instance, *b, now)
			}
		}
	}
	prune := hourOf(now) != p.pruned
	p.mu.Unlock()

	var deletes []string
	if prune {
		cutoff := hourOf(now.Add(-p.o.Retention))
		stale := now.Add(-p.o.Retention).Unix()
		keys, err := p.o.DB.QueryKeys(ctx, Table, fmt.Sprintf("((Kind == %q || Kind == %q) && Hour < %d) || (Kind == %q && Updated < %d)",
			kindHour, kindUserHour, cutoff, kindTotals, stale))
		if err == nil {
			for _, k := range keys {
				if _, writing := puts[k]; !writing {
					deletes = append(deletes, k)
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
	clear(p.dirtyUsers)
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

func encodeSeries(m map[string]series) string {
	list := make([]series, 0, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if s := m[k]; s.Value > 0 {
			list = append(list, s)
		}
	}
	js, _ := json.Marshal(list)
	return string(js)
}

// encodeTotals is the totals row: Counters, the lifetime totals; Served,
// what /metrics serves now.
func (p *Persister) encodeTotals(life, served map[string]series, now time.Time, clean bool) string {
	ad := classad.New()
	ad.InsertAttrString("MyType", "IriMetricsTotals")
	ad.InsertAttrString("Kind", kindTotals)
	ad.InsertAttrString("Instance", p.o.Instance)
	ad.InsertAttrString("Process", p.process)
	ad.InsertAttr("Updated", now.Unix())
	ad.InsertAttrBool("Clean", clean)
	ad.InsertAttr("HistoryWatermark", p.follow.mark)
	ad.InsertAttrString("Counters", encodeSeries(life))
	ad.InsertAttrString("Served", encodeSeries(served))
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
// together, oldest first; the hours with nothing are left out. This
// instance's hours come from memory, up to this moment, and from the DB
// for the hours memory does not hold. Without a DB, or when it cannot be
// read (err is then set too), they are this instance's alone.
func (p *Persister) Hours(ctx context.Context, since time.Time) ([]Bucket, error) {
	floor := hourOf(since)
	sum := map[int64]*Bucket{}
	add := func(b Bucket) {
		if s := sum[b.Hour]; s != nil {
			s.add(&b)
		} else {
			sum[b.Hour] = &b
		}
	}
	p.mu.Lock()
	p.accrue(p.m.rawCounters(), p.m.now())
	mine := map[int64]bool{}
	for h, b := range p.hours {
		if h >= floor {
			mine[h] = true
			add(*b)
		}
	}
	p.mu.Unlock()
	var err error
	if p.o.DB != nil {
		var rows []string
		rows, err = p.o.DB.Query(ctx, Table, fmt.Sprintf("Kind == %q && Hour >= %d", kindHour, floor), maxHourRows)
		for _, text := range rows {
			ad, perr := parseAd(text)
			if perr != nil {
				continue
			}
			b := decodeBucket(ad)
			if inst, _ := ad.EvaluateAttrString("Instance"); b.Hour < floor || (inst == p.o.Instance && mine[b.Hour]) {
				continue
			}
			add(b)
		}
	}
	out := make([]Bucket, 0, len(sum))
	for _, b := range sum {
		out = append(out, *b)
	}
	slices.SortFunc(out, func(a, b Bucket) int { return cmp.Compare(a.Hour, b.Hour) })
	return out, err
}

// UserBucket is one user's files moved through the API in one hour.
type UserBucket struct {
	Hour            int64   `json:"t"`
	User            string  `json:"-"`
	Uploads         float64 `json:"uploads"`
	BytesUploaded   float64 `json:"bytes_uploaded"`
	Downloads       float64 `json:"downloads"`
	BytesDownloaded float64 `json:"bytes_downloaded"`
}

func (b *UserBucket) add(o *UserBucket) {
	b.Uploads += o.Uploads
	b.BytesUploaded += o.BytesUploaded
	b.Downloads += o.Downloads
	b.BytesDownloaded += o.BytesDownloaded
}

// maxUsersPerHour bounds the users one instance counts in an hour.
const maxUsersPerHour = 100000

// userBucket is user's bucket for hour, made when missing. p.mu is held.
func (p *Persister) userBucket(hour int64, user string) *UserBucket {
	us := p.users[hour]
	if us == nil {
		us = map[string]*UserBucket{}
		p.users[hour] = us
	}
	b := us[user]
	if b == nil {
		if len(us) >= maxUsersPerHour {
			return &UserBucket{}
		}
		b = &UserBucket{Hour: hour, User: user}
		us[user] = b
	}
	return b
}

// addTransfer counts a file of n bytes that user moved through the API.
func (p *Persister) addTransfer(user string, upload bool, n int64) {
	if user == "" || n < 0 {
		return
	}
	h := hourOf(p.m.now())
	p.mu.Lock()
	defer p.mu.Unlock()
	b := p.userBucket(h, user)
	if upload {
		b.Uploads++
		b.BytesUploaded += float64(n)
	} else {
		b.Downloads++
		b.BytesDownloaded += float64(n)
	}
	if p.dirtyUsers[h] == nil {
		p.dirtyUsers[h] = map[string]bool{}
	}
	p.dirtyUsers[h][user] = true
}

func encodeUserBucket(instance string, b UserBucket, now time.Time) string {
	ad := classad.New()
	ad.InsertAttrString("MyType", "IriMetricsUserHour")
	ad.InsertAttrString("Kind", kindUserHour)
	ad.InsertAttrString("Instance", instance)
	ad.InsertAttrString("User", b.User)
	ad.InsertAttr("Hour", b.Hour)
	ad.InsertAttr("Updated", now.Unix())
	ad.InsertAttrFloat("Uploads", b.Uploads)
	ad.InsertAttrFloat("BytesUploaded", b.BytesUploaded)
	ad.InsertAttrFloat("Downloads", b.Downloads)
	ad.InsertAttrFloat("BytesDownloaded", b.BytesDownloaded)
	return ad.MarshalOld()
}

func decodeUserBucket(ad *classad.ClassAd) UserBucket {
	var b UserBucket
	b.Hour, _ = ad.EvaluateAttrInt("Hour")
	b.User, _ = ad.EvaluateAttrString("User")
	num := func(a string) float64 {
		if v, ok := ad.EvaluateAttrNumber(a); ok && v > 0 {
			return v
		}
		return 0
	}
	b.Uploads, b.BytesUploaded, b.Downloads, b.BytesDownloaded = num("Uploads"), num("BytesUploaded"), num("Downloads"), num("BytesDownloaded")
	return b
}

// UserHours returns user's buckets from since on, every instance's added
// together, oldest first; this instance's come from memory where it has
// them, as in Hours.
func (p *Persister) UserHours(ctx context.Context, user string, since time.Time) ([]UserBucket, error) {
	floor := hourOf(since)
	sum := map[int64]*UserBucket{}
	add := func(b UserBucket) {
		if s := sum[b.Hour]; s != nil {
			s.add(&b)
		} else {
			b.User = user
			sum[b.Hour] = &b
		}
	}
	p.mu.Lock()
	mine := map[int64]bool{}
	for h, us := range p.users {
		if b := us[user]; b != nil && h >= floor {
			mine[h] = true
			add(*b)
		}
	}
	p.mu.Unlock()
	var err error
	if p.o.DB != nil {
		var rows []string
		rows, err = p.o.DB.Query(ctx, Table, fmt.Sprintf("Kind == %q && User == %s && Hour >= %d", kindUserHour, classad.Quote(user), floor), maxHourRows)
		for _, text := range rows {
			ad, perr := parseAd(text)
			if perr != nil {
				continue
			}
			b := decodeUserBucket(ad)
			// User == compares without case; the user is checked here.
			if inst, _ := ad.EvaluateAttrString("Instance"); b.User != user || b.Hour < floor || (inst == p.o.Instance && mine[b.Hour]) {
				continue
			}
			add(b)
		}
	}
	out := make([]UserBucket, 0, len(sum))
	for _, b := range sum {
		out = append(out, *b)
	}
	slices.SortFunc(out, func(a, b UserBucket) int { return cmp.Compare(a.Hour, b.Hour) })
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
