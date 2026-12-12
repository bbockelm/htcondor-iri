package config

import (
	"net"
	"path/filepath"
	"regexp"
	"strconv"
	"time"
)

// Metrics configures the Prometheus metrics (IRI_METRICS_*).
type Metrics struct {
	// Listen (IRI_METRICS_LISTEN, default none) is an address where
	// /metrics is served over plain HTTP to anyone who reaches it, beside
	// the API's listener. Empty: no such listener. A loopback address,
	// unless AllowRemote.
	Listen string
	// AllowRemote (IRI_METRICS_LISTEN_ALLOW_REMOTE, default false)
	// accepts a Listen address that is not loopback: a private address,
	// or all addresses.
	AllowRemote bool
	// TokenFile (IRI_METRICS_TOKEN_FILE, default none) holds a bearer
	// token that reads /metrics on the API's listener. Administrators'
	// API tokens read it there too.
	TokenFile string
	// Instance (IRI_METRICS_INSTANCE) names this server among those
	// keeping counters in htcondordb. Empty: <host name>:<IRI_LISTEN port>.
	Instance string
	// PersistInterval (IRI_METRICS_PERSIST_INTERVAL, seconds, default
	// 60) is how often the counters are written to htcondordb; 0 keeps
	// them in memory only.
	PersistInterval time.Duration
	// History (IRI_METRICS_HISTORY_DAYS, default 14, at most 90) is how
	// long the hour-by-hour counts are kept.
	History time.Duration
}

// loopbackHost reports whether host is localhost or a loopback IP
// address: not a name that may resolve elsewhere, not a wildcard.
func loopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// instanceRE matches an instance name.
var instanceRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:@-]{0,127}$`)

func (r *reader) metrics() Metrics {
	m := Metrics{
		Listen:    r.str("IRI_METRICS_LISTEN", ""),
		TokenFile: r.str("IRI_METRICS_TOKEN_FILE", ""),
		Instance:  r.str("IRI_METRICS_INSTANCE", ""),
	}
	m.AllowRemote = r.boolean("IRI_METRICS_LISTEN_ALLOW_REMOTE", false)
	if m.Listen != "" {
		host, port, err := net.SplitHostPort(m.Listen)
		switch {
		case err != nil || port == "":
			r.errf("IRI_METRICS_LISTEN", "%q is not a host:port address", m.Listen)
		case !m.AllowRemote && !loopbackHost(host):
			r.errf("IRI_METRICS_LISTEN", "%q is not a loopback address: /metrics there needs no token; set IRI_METRICS_LISTEN_ALLOW_REMOTE = true to listen on another address", m.Listen)
		}
	}
	if m.TokenFile != "" && !filepath.IsAbs(m.TokenFile) {
		r.errf("IRI_METRICS_TOKEN_FILE", "%q is not an absolute path", m.TokenFile)
	}
	if m.Instance != "" && !instanceRE.MatchString(m.Instance) {
		r.errf("IRI_METRICS_INSTANCE", "%q may contain only letters, digits and _ . : @ -, at most 128 characters", m.Instance)
	}
	m.PersistInterval = time.Duration(r.nonNegInt("IRI_METRICS_PERSIST_INTERVAL", 60)) * time.Second
	if m.PersistInterval > 0 && m.PersistInterval < 10*time.Second {
		r.errf("IRI_METRICS_PERSIST_INTERVAL", "must be 0 or at least 10 seconds, not %d", int(m.PersistInterval.Seconds()))
	}
	days := r.nonNegInt("IRI_METRICS_HISTORY_DAYS", 14)
	if days < 1 || days > 90 {
		r.errf("IRI_METRICS_HISTORY_DAYS", "must be between 1 and 90, not %s", strconv.Itoa(days))
		days = 14
	}
	m.History = time.Duration(days) * 24 * time.Hour
	return m
}
