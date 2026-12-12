package config

import "time"

// Rate is a token bucket: PerSecond requests a second on average, Burst
// at once. A PerSecond of 0 is no limit.
type Rate struct {
	PerSecond float64
	Burst     int
}

// Limits are the rate limits (IRI_RATE_LIMIT_*): on requests to the
// server, and on the server's calls to the schedd and htcondordb.
type Limits struct {
	// Global (IRI_RATE_LIMIT_GLOBAL_RATE, _BURST) bounds every request.
	Global Rate
	// InFlight (IRI_RATE_LIMIT_IN_FLIGHT) caps the requests in progress
	// at once; 0 is no cap.
	InFlight int
	// Client (IRI_RATE_LIMIT_CLIENT_RATE, _BURST) bounds each account's
	// requests, or each client address's when no account is
	// authenticated.
	Client Rate
	// Write (IRI_RATE_LIMIT_WRITE_RATE, _BURST) bounds each account's job
	// submits, updates and cancels, filesystem operations and task
	// deletes.
	Write Rate
	// Login (IRI_RATE_LIMIT_LOGIN_RATE, _BURST) bounds each address's
	// requests to the login and token endpoints.
	Login Rate
	// AuthFailure (IRI_RATE_LIMIT_AUTH_FAILURE_RATE, _BURST) bounds each
	// address's requests whose credentials are refused.
	AuthFailure Rate
	// Clients (IRI_RATE_LIMIT_CLIENTS) is how many clients each limit
	// tracks at once.
	Clients int

	// Schedd and HTCondorDB bound the server's calls to them
	// (IRI_RATE_LIMIT_SCHEDD_*, IRI_RATE_LIMIT_HTCONDORDB_*).
	Schedd, HTCondorDB Outgoing
	// QueueTimeout (IRI_RATE_LIMIT_QUEUE_TIMEOUT, seconds) is the longest
	// a call to either waits for room before its request answers 503.
	QueueTimeout time.Duration
}

// Outgoing bounds the calls to one daemon.
type Outgoing struct {
	// Concurrency (_CONCURRENCY) caps the calls in progress; 0 is no cap.
	Concurrency int
	// Rate (_RATE, _BURST) bounds how often calls start.
	Rate Rate
}

// Default rate limits.
var (
	DefaultGlobal       = Rate{PerSecond: 1000, Burst: 3000}
	DefaultInFlight     = 256
	DefaultClient       = Rate{PerSecond: 20, Burst: 200}
	DefaultWrite        = Rate{PerSecond: 5, Burst: 50}
	DefaultLogin        = Rate{PerSecond: 2, Burst: 60}
	DefaultAuthFailure  = Rate{PerSecond: 1, Burst: 30}
	DefaultClients      = 10000
	DefaultSchedd       = Outgoing{Concurrency: 8, Rate: Rate{PerSecond: 20, Burst: 40}}
	DefaultHTCondorDB   = Outgoing{Concurrency: 64, Rate: Rate{PerSecond: 500, Burst: 1000}}
	DefaultQueueTimeout = 10 * time.Second
)

func (r *reader) limits() Limits {
	return Limits{
		Global:      r.rate("IRI_RATE_LIMIT_GLOBAL", DefaultGlobal),
		InFlight:    r.nonNegInt("IRI_RATE_LIMIT_IN_FLIGHT", DefaultInFlight),
		Client:      r.rate("IRI_RATE_LIMIT_CLIENT", DefaultClient),
		Write:       r.rate("IRI_RATE_LIMIT_WRITE", DefaultWrite),
		Login:       r.rate("IRI_RATE_LIMIT_LOGIN", DefaultLogin),
		AuthFailure: r.rate("IRI_RATE_LIMIT_AUTH_FAILURE", DefaultAuthFailure),
		Clients:     int(r.positive("IRI_RATE_LIMIT_CLIENTS", int64(DefaultClients))),
		Schedd:      r.outgoing("IRI_RATE_LIMIT_SCHEDD", DefaultSchedd),
		HTCondorDB:  r.outgoing("IRI_RATE_LIMIT_HTCONDORDB", DefaultHTCondorDB),
		QueueTimeout: time.Duration(r.positive("IRI_RATE_LIMIT_QUEUE_TIMEOUT",
			int64(DefaultQueueTimeout/time.Second))) * time.Second,
	}
}

// rate reads <prefix>_RATE (a non-negative number; 0 is no limit) and
// <prefix>_BURST (a positive integer).
func (r *reader) rate(prefix string, def Rate) Rate {
	out := def
	if r.str(prefix+"_RATE", "") != "" {
		out.PerSecond = r.nonNegFloat(prefix + "_RATE")
	}
	out.Burst = int(r.positive(prefix+"_BURST", int64(def.Burst)))
	return out
}

func (r *reader) outgoing(prefix string, def Outgoing) Outgoing {
	return Outgoing{
		Concurrency: r.nonNegInt(prefix+"_CONCURRENCY", def.Concurrency),
		Rate:        r.rate(prefix, def.Rate),
	}
}
