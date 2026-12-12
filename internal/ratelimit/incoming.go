package ratelimit

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// IncomingConfig configures an Incoming. Zero values are no limit.
type IncomingConfig struct {
	// Global bounds every request the server answers.
	Global Rate
	// InFlight caps the requests in progress at once.
	InFlight int
	// Client bounds each client's requests: an authenticated account's,
	// or, for a request that authenticates no account, its address's.
	Client Rate
	// Write bounds each account's requests that change something or
	// start work on the schedd: job submits, updates and cancels, and
	// every filesystem operation (each one a task job).
	Write Rate
	// Login bounds each address's requests to the login and token
	// endpoints, which need no credential and cost an outgoing call.
	Login Rate
	// AuthFailure bounds each address's requests that carry a credential
	// the server refuses. Once it is spent, the address's requests with
	// credentials are refused before they are checked.
	AuthFailure Rate
	// MaxClients bounds the keys each bucket set tracks (DefaultMaxKeys
	// when 0).
	MaxClients int
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Reason names the limit a request was refused by.
type Reason string

// Reasons.
const (
	ReasonInFlight    Reason = "in_flight"
	ReasonGlobal      Reason = "global"
	ReasonClient      Reason = "client"
	ReasonWrite       Reason = "write"
	ReasonLogin       Reason = "login"
	ReasonAuthFailure Reason = "auth_failure"
)

var reasons = []Reason{ReasonInFlight, ReasonGlobal, ReasonClient, ReasonWrite, ReasonLogin, ReasonAuthFailure}

// Refusal is a request refused by a limit.
type Refusal struct {
	Reason Reason
	// Key is the client the limit was kept for: "account:<name>" or
	// "address:<address>"; empty for the global limits.
	Key string
	// RetryAfter is when the limit will next let a request through.
	RetryAfter time.Duration
}

// Incoming holds the limits on requests to the server.
type Incoming struct {
	cfg      IncomingConfig
	now      func() time.Time
	inFlight atomic.Int64
	global   single

	client, write, login, authFailure *Keyed

	refused map[Reason]*atomic.Int64
}

// NewIncoming returns the limits c describes.
func NewIncoming(c IncomingConfig) *Incoming {
	i := &Incoming{
		cfg:         c,
		now:         c.Now,
		global:      single{rate: c.Global},
		client:      NewKeyed(c.Client, c.MaxClients),
		write:       NewKeyed(c.Write, c.MaxClients),
		login:       NewKeyed(c.Login, c.MaxClients),
		authFailure: NewKeyed(c.AuthFailure, c.MaxClients),
		refused:     map[Reason]*atomic.Int64{},
	}
	if i.now == nil {
		i.now = time.Now
	}
	for _, r := range reasons {
		i.refused[r] = new(atomic.Int64)
	}
	return i
}

// AccountKey is the key an authenticated account is tracked under.
func AccountKey(account string) string { return "account:" + account }

// AddressKey is the key a client address is tracked under.
func AddressKey(addr string) string { return "address:" + addr }

// Credential is what a request carries that may name an account.
type Credential int

// Credentials.
const (
	// NoCredential: the request is charged to its address at once.
	NoCredential Credential = iota
	// Bearer: a bearer token, checked by the API. A refused one spends
	// the address's auth-failure bucket.
	Bearer
	// Session: a web session cookie, looked up by the web interface. One
	// that names no session is charged to the address and spends no
	// auth-failure token: an expired browser session is not an attack.
	Session
)

// Request is one request's passage through the limits. Begin returns it;
// the handlers it reaches attribute it with Admit or AdmitAddress.
type Request struct {
	in         *Incoming
	addr       string // AddressKey of the client's address
	credential Credential

	mu         sync.Mutex
	attributed bool
	account    string
	ended      bool
}

// Begin admits a request from addr (the client's address) before anything
// reads it, or refuses it. In order: the in-flight cap, the global rate,
// the login bucket of a login request, and then, for a request without a
// credential, its address's client bucket; for one with a bearer token,
// its address's auth-failure bucket. A request with a credential is
// charged to a client bucket later, when Admit or AdmitAddress says whose
// it is.
//
// The returned Request must be ended with End.
func (i *Incoming) Begin(addr string, login bool, cred Credential) (*Request, *Refusal) {
	if n := i.inFlight.Add(1); i.cfg.InFlight > 0 && n > int64(i.cfg.InFlight) {
		i.inFlight.Add(-1)
		return nil, i.refuse(ReasonInFlight, "", time.Second)
	}
	r := &Request{in: i, addr: AddressKey(addr), credential: cred}
	now := i.now()
	if ok, wait := i.global.take(now); !ok {
		r.release()
		return nil, i.refuse(ReasonGlobal, "", wait)
	}
	if login {
		if ok, wait := i.login.Take(r.addr, now); !ok {
			r.release()
			return nil, i.refuse(ReasonLogin, r.addr, wait)
		}
	}
	switch cred {
	case Bearer:
		if ok, wait := i.authFailure.Peek(r.addr, now); !ok {
			r.release()
			return nil, i.refuse(ReasonAuthFailure, r.addr, wait)
		}
		return r, nil
	case Session:
		return r, nil
	}
	r.attributed = true
	if ok, wait := i.client.Take(r.addr, now); !ok {
		r.release()
		return nil, i.refuse(ReasonClient, r.addr, wait)
	}
	return r, nil
}

// BeginUnmetered admits a request that only the in-flight cap and the
// global rate apply to, such as a static file of the web interface: it
// spends no client's tokens. The returned Request must be ended with End.
func (i *Incoming) BeginUnmetered() (*Request, *Refusal) {
	if n := i.inFlight.Add(1); i.cfg.InFlight > 0 && n > int64(i.cfg.InFlight) {
		i.inFlight.Add(-1)
		return nil, i.refuse(ReasonInFlight, "", time.Second)
	}
	r := &Request{in: i, attributed: true}
	if ok, wait := i.global.take(i.now()); !ok {
		r.release()
		return nil, i.refuse(ReasonGlobal, "", wait)
	}
	return r, nil
}

func (r *Request) release() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.ended {
		r.ended = true
		r.in.inFlight.Add(-1)
	}
}

// LongLived releases the in-flight slot of the request ctx carries: a
// stream that stays open (the web interface's live updates) is bounded by
// its own caps, not by the requests in progress. Its End then charges as
// usual.
func LongLived(ctx context.Context) {
	if r := requestFrom(ctx); r != nil {
		r.release()
	}
}

func (i *Incoming) refuse(reason Reason, key string, wait time.Duration) *Refusal {
	i.refused[reason].Add(1)
	return &Refusal{Reason: reason, Key: key, RetryAfter: max(wait, time.Second)}
}

// End finishes the request answered with status. A request with a
// credential that no handler attributed is charged to its address's
// client bucket; one with a bearer token answered 401, to its
// auth-failure bucket too.
func (r *Request) End(status int) {
	if r == nil {
		return
	}
	r.mu.Lock()
	unattributed := r.credential != NoCredential && !r.attributed
	r.mu.Unlock()
	now := r.in.now()
	if unattributed {
		r.in.client.Take(r.addr, now)
		if status == 401 && r.credential == Bearer {
			r.in.authFailure.Take(r.addr, now)
		}
	}
	r.release()
}

type requestKey struct{}

// WithRequest returns ctx carrying r, for Admit and AdmitAddress.
func WithRequest(ctx context.Context, r *Request) context.Context {
	return context.WithValue(ctx, requestKey{}, r)
}

// Detach returns ctx without the request it carries: what is done with it
// (the web interface's own calls to the API handler, made inside a request
// already charged) is not charged again.
func Detach(ctx context.Context) context.Context {
	return context.WithValue(ctx, requestKey{}, (*Request)(nil))
}

func requestFrom(ctx context.Context) *Request {
	r, _ := ctx.Value(requestKey{}).(*Request)
	return r
}

// Admit attributes the request ctx carries to account, which its
// credentials authenticated, and charges account's client bucket. Without
// a request in ctx (no limits in front of the handler) it does nothing.
func Admit(ctx context.Context, account string) *Refusal {
	r := requestFrom(ctx)
	if r == nil {
		return nil
	}
	key := AccountKey(account)
	r.mu.Lock()
	r.attributed, r.account = true, key
	r.mu.Unlock()
	if ok, wait := r.in.client.Take(key, r.in.now()); !ok {
		return r.in.refuse(ReasonClient, key, wait)
	}
	return nil
}

// AdmitAddress attributes the request ctx carries to its client's
// address: the handler serves it without checking its credentials. A
// request without a credential was charged when it began.
func AdmitAddress(ctx context.Context) *Refusal {
	r := requestFrom(ctx)
	if r == nil {
		return nil
	}
	r.mu.Lock()
	already := r.attributed
	r.attributed = true
	r.mu.Unlock()
	if already {
		return nil
	}
	if ok, wait := r.in.client.Take(r.addr, r.in.now()); !ok {
		return r.in.refuse(ReasonClient, r.addr, wait)
	}
	return nil
}

// AdmitWrite charges the write bucket of the request's account (or of its
// address, when no account was admitted).
func AdmitWrite(ctx context.Context) *Refusal {
	r := requestFrom(ctx)
	if r == nil {
		return nil
	}
	r.mu.Lock()
	key := r.account
	r.mu.Unlock()
	if key == "" {
		key = r.addr
	}
	if ok, wait := r.in.write.Take(key, r.in.now()); !ok {
		return r.in.refuse(ReasonWrite, key, wait)
	}
	return nil
}

// IncomingStats counts an Incoming's work.
type IncomingStats struct {
	// Refused is the requests refused, by reason.
	Refused map[Reason]int64
	// InFlight is the requests in progress now.
	InFlight int64
	// Clients is the keys tracked across the bucket sets; Evicted, those
	// forgotten to stay within MaxClients.
	Clients int
	Evicted int64
}

// TotalRefused is the requests refused for any reason.
func (s IncomingStats) TotalRefused() int64 {
	var n int64
	for _, v := range s.Refused {
		n += v
	}
	return n
}

// Stats returns i's counters.
func (i *Incoming) Stats() IncomingStats {
	s := IncomingStats{Refused: map[Reason]int64{}, InFlight: i.inFlight.Load()}
	for _, r := range reasons {
		s.Refused[r] = i.refused[r].Load()
	}
	for _, k := range []*Keyed{i.client, i.write, i.login, i.authFailure} {
		s.Clients += k.Len()
		s.Evicted += k.Evicted()
	}
	return s
}
