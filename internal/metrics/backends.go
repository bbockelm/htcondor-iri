package metrics

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"

	"github.com/htcondor/cedar/security"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
)

// Job actions.
const (
	ActionSubmit = "submit"
	ActionUpdate = "update"
	ActionCancel = "cancel"
)

// Outcomes of a submit, update or cancel.
const (
	OutcomeOK      = "ok"
	OutcomeReplay  = "replay"  // an Idempotency-Key replay answered with the job it made
	OutcomeRefused = "refused" // answered 4xx: the request, not the server
	OutcomeBusy    = "busy"    // the schedd's limit was full
	OutcomeError   = "error"
)

// outcome classifies err as the client sees it.
func outcome(err error) string {
	if err == nil {
		return OutcomeOK
	}
	var busy *ratelimit.BusyError
	if errors.As(err, &busy) {
		return OutcomeBusy
	}
	var e *iri.Error
	if errors.As(err, &e) && e.Status >= 400 && e.Status < 500 {
		return OutcomeRefused
	}
	return OutcomeError
}

// Job counts a job action on resource.
func (m *Metrics) Job(resource, action string, err error, replay bool) {
	if m == nil {
		return
	}
	o := outcome(err)
	if o == OutcomeOK && replay {
		o = OutcomeReplay
	}
	m.jobs.WithLabelValues(m.resources.value(resource), action, o).Inc()
}

// Task counts a filesystem task submission.
func (m *Metrics) Task(op iri.FilesystemOp, err error) {
	if m == nil {
		return
	}
	m.tasks.WithLabelValues(m.ops.value(string(op)), outcome(err)).Inc()
}

// Compute returns c with every submit, update and cancel counted. A nil c
// stays nil.
func (m *Metrics) Compute(c iri.Compute) iri.Compute {
	if c == nil || m == nil {
		return c
	}
	return &compute{Compute: c, m: m}
}

type compute struct {
	iri.Compute
	m *Metrics
}

func (c *compute) Submit(ctx context.Context, p principal.Principal, resourceID string, spec api.JobSpec, key string) (iri.JobResult, error) {
	res, err := c.Compute.Submit(ctx, p, resourceID, spec, key)
	c.m.Job(resourceID, ActionSubmit, err, res.IdempotencyReply == "hit")
	return res, err
}

func (c *compute) Update(ctx context.Context, p principal.Principal, resourceID, jobID string, spec api.JobSpec, key string) (iri.JobResult, error) {
	res, err := c.Compute.Update(ctx, p, resourceID, jobID, spec, key)
	c.m.Job(resourceID, ActionUpdate, err, res.IdempotencyReply == "hit")
	return res, err
}

func (c *compute) Cancel(ctx context.Context, p principal.Principal, resourceID, jobID string) error {
	err := c.Compute.Cancel(ctx, p, resourceID, jobID)
	c.m.Job(resourceID, ActionCancel, err, false)
	return err
}

// Tasks returns t with every task submission counted. A nil t stays nil.
func (m *Metrics) Tasks(t iri.Tasks) iri.Tasks {
	if t == nil || m == nil {
		return t
	}
	return &tasks{Tasks: t, m: m}
}

type tasks struct {
	iri.Tasks
	m *Metrics
}

func (t *tasks) Submit(ctx context.Context, p principal.Principal, resourceID string, op iri.FilesystemOp, request any) (string, error) {
	id, err := t.Tasks.Submit(ctx, p, resourceID, op, request)
	t.m.Task(op, err)
	return id, err
}

// Credentials returns c with the user tokens it mints counted as kind: a
// token handed out again from its cache is not counted again. Service
// tokens are not counted. A nil c stays nil.
func (m *Metrics) Credentials(c condor.Credentials, kind string) condor.Credentials {
	if c == nil || m == nil {
		return c
	}
	tc := &credentials{Credentials: c, m: m, kind: kind, last: map[string][32]byte{}}
	if mr, ok := c.(condor.MethodRestricter); ok {
		return &restrictedCredentials{credentials: tc, mr: mr}
	}
	return tc
}

type credentials struct {
	condor.Credentials
	m    *Metrics
	kind string

	mu   sync.Mutex
	last map[string][32]byte // user -> hash of the last token handed out
}

type restrictedCredentials struct {
	*credentials
	mr condor.MethodRestricter
}

func (c *restrictedCredentials) AuthMethods() []security.AuthMethod { return c.mr.AuthMethods() }

// maxTokenUsers bounds the users whose last token is remembered.
const maxTokenUsers = 65536

func (c *credentials) UserToken(ctx context.Context, localUser string) (string, error) {
	tok, err := c.Credentials.UserToken(ctx, localUser)
	if err != nil {
		c.m.TokenMinted(c.kind, err)
		return tok, err
	}
	h := sha256.Sum256([]byte(tok))
	c.mu.Lock()
	prev, seen := c.last[localUser]
	if !seen && len(c.last) >= maxTokenUsers {
		clear(c.last)
	}
	c.last[localUser] = h
	c.mu.Unlock()
	if !seen || prev != h {
		c.m.TokenMinted(c.kind, nil)
	}
	return tok, nil
}
