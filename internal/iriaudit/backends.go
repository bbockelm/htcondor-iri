package iriaudit

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/htcondor/cedar/security"
	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
)

// Compute returns c with every submit, update and cancel recorded. Reads
// pass through. A nil c stays nil.
func (r *Recorder) Compute(c iri.Compute) iri.Compute {
	if c == nil {
		return nil
	}
	return &compute{Compute: c, r: r}
}

type compute struct {
	iri.Compute
	r *Recorder
}

func (c *compute) Submit(ctx context.Context, p principal.Principal, resourceID string, spec api.JobSpec, key string) (iri.JobResult, error) {
	res, err := c.Compute.Submit(ctx, p, resourceID, spec, key)
	c.r.Record(ctx, jobEvent(ctx, JobSubmit, p, resourceID, res.Job.Id, key, res, err))
	return res, err
}

func (c *compute) Update(ctx context.Context, p principal.Principal, resourceID, jobID string, spec api.JobSpec, key string) (iri.JobResult, error) {
	res, err := c.Compute.Update(ctx, p, resourceID, jobID, spec, key)
	c.r.Record(ctx, jobEvent(ctx, JobUpdate, p, resourceID, jobID, key, res, err))
	return res, err
}

func (c *compute) Cancel(ctx context.Context, p principal.Principal, resourceID, jobID string) error {
	err := c.Compute.Cancel(ctx, p, resourceID, jobID)
	c.r.Record(ctx, jobEvent(ctx, JobCancel, p, resourceID, jobID, "", iri.JobResult{}, err))
	return err
}

func jobEvent(ctx context.Context, typ string, p principal.Principal, resourceID, jobID, key string, res iri.JobResult, err error) audit.AppEvent {
	e := principalEvent(ctx, typ, p, resourceID)
	e.Subject = jobID
	if key != "" {
		// Whether a key was sent, and whether it was a replay; not the key.
		e.Details["IdempotencyKey"] = true
	}
	if res.IdempotencyReply != "" {
		e.Details["Idempotency"] = res.IdempotencyReply
	}
	setOutcome(&e, err)
	if err == nil && res.IdempotencyReply == "hit" {
		e.Reason = ReasonReplay
	}
	return e
}

// Tasks returns t with every task submit and delete recorded. A nil t
// stays nil.
func (r *Recorder) Tasks(t iri.Tasks) iri.Tasks {
	if t == nil {
		return nil
	}
	return &tasks{Tasks: t, r: r}
}

type tasks struct {
	iri.Tasks
	r *Recorder
}

func (t *tasks) Submit(ctx context.Context, p principal.Principal, resourceID string, op iri.FilesystemOp, request any) (string, error) {
	id, err := t.Tasks.Submit(ctx, p, resourceID, op, request)
	e := principalEvent(ctx, TaskSubmit, p, resourceID)
	e.Subject = id
	e.Details["Operation"] = string(op)
	setOutcome(&e, err)
	t.r.Record(ctx, e)
	return id, err
}

func (t *tasks) Delete(ctx context.Context, p principal.Principal, taskID string) (string, error) {
	msg, err := t.Tasks.Delete(ctx, p, taskID)
	e := principalEvent(ctx, TaskDelete, p, "")
	e.Subject = taskID
	setOutcome(&e, err)
	t.r.Record(ctx, e)
	return msg, err
}

// Credentials returns c with every token it mints for a user recorded as
// app.token.issued (Details.Kind "iri_scitoken"), once per token: a token
// the issuer hands out again from its cache is not recorded again. The
// event carries the token's jti and expiry, never the token. Service
// tokens (the server's own reads) are not recorded.
func (r *Recorder) Credentials(c condor.Credentials, issuerURL string) condor.Credentials {
	return r.CredentialsOf(c, KindSciToken, issuerURL)
}

// Token kinds TokenIssued names.
const (
	// KindSciToken: a token of the off-host SciTokens issuer.
	KindSciToken = "iri_scitoken"
	// KindHTCondorAPIIDToken: a user's IDTOKEN from their htcondor-api
	// grant.
	KindHTCondorAPIIDToken = "htcondor_api_idtoken"
)

// CredentialsOf is Credentials for tokens of kind from issuerURL.
func (r *Recorder) CredentialsOf(c condor.Credentials, kind, issuerURL string) condor.Credentials {
	if c == nil {
		return nil
	}
	tc := &tokenCredentials{Credentials: c, r: r, kind: kind, iss: issuerURL, last: map[string][32]byte{}}
	if mr, ok := c.(condor.MethodRestricter); ok {
		return &restrictedCredentials{tokenCredentials: tc, mr: mr}
	}
	return tc
}

type tokenCredentials struct {
	condor.Credentials
	r    *Recorder
	kind string
	iss  string

	mu   sync.Mutex
	last map[string][32]byte // user -> hash of the last token handed out
}

type restrictedCredentials struct {
	*tokenCredentials
	mr condor.MethodRestricter
}

func (c *restrictedCredentials) AuthMethods() []security.AuthMethod { return c.mr.AuthMethods() }

// maxTrackedUsers bounds the users whose last token is remembered.
const maxTrackedUsers = 65536

func (c *tokenCredentials) UserToken(ctx context.Context, localUser string) (string, error) {
	tok, err := c.Credentials.UserToken(ctx, localUser)
	if err != nil {
		e := audit.AppEvent{Type: TokenIssued, Actor: localUser, Target: localUser, Outcome: audit.OutcomeFailure,
			Reason: "mint_failed", Error: clip(err.Error()),
			Details: map[string]any{"Kind": c.kind, "Issuer": c.iss, "RequestID": iri.RequestID(ctx)}}
		c.r.Record(ctx, e)
		return tok, err
	}
	h := sha256.Sum256([]byte(tok))
	c.mu.Lock()
	prev, seen := c.last[localUser]
	if !seen && len(c.last) >= maxTrackedUsers {
		clear(c.last)
	}
	c.last[localUser] = h
	c.mu.Unlock()
	if seen && prev == h {
		return tok, nil
	}
	d := map[string]any{"Kind": c.kind, "Issuer": c.iss, "RequestID": iri.RequestID(ctx)}
	if jti, exp, ok := tokenIDAndExpiry(tok); ok {
		d["Jti"] = jti
		d["Expires"] = exp
	}
	c.r.Record(ctx, audit.AppEvent{Type: TokenIssued, Actor: localUser, Target: localUser,
		Outcome: audit.OutcomeSuccess, Details: d})
	return tok, nil
}

// tokenIDAndExpiry reads the jti and exp claims of a JWT without
// verifying it (the token was just minted here).
func tokenIDAndExpiry(tok string) (string, int64, bool) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return "", 0, false
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", 0, false
	}
	var c struct {
		Jti string `json:"jti"`
		Exp int64  `json:"exp"`
	}
	if json.Unmarshal(b, &c) != nil {
		return "", 0, false
	}
	return c.Jti, c.Exp, true
}

// KeyGenerated records an issuer key made by the server (action
// "generated") or by the issuer command ("rotated", "init"); kid and
// algorithm name it. actor is who made it.
func (r *Recorder) KeyGenerated(ctx context.Context, actor, action, kid, algorithm string, notBefore time.Time) {
	d := map[string]any{"Action": action, "Algorithm": algorithm}
	if !notBefore.IsZero() {
		d["SignsFrom"] = notBefore.Unix()
	}
	r.Record(ctx, audit.AppEvent{Type: IssuerKey, Actor: actor, Subject: kid, Outcome: audit.OutcomeSuccess, Details: d})
}

// PrivilegesDropped records the permanent drop from root to user.
func (r *Recorder) PrivilegesDropped(ctx context.Context, user string, uid, gid int) {
	r.Record(ctx, audit.AppEvent{Type: PrivilegesDropped, Actor: "root", OnBehalfOf: user, Outcome: audit.OutcomeSuccess,
		Details: map[string]any{"UID": int64(uid), "GID": int64(gid)}})
}
