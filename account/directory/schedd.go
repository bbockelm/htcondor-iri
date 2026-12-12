package directory

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/PelicanPlatform/classad/classad"
	htcondor "github.com/htcondor/golang-htcondor"
)

// UserRecords reads the schedd's user records (QUERY_USERREC_ADS);
// *htcondor.Schedd implements it.
type UserRecords interface {
	QueryUserRecords(ctx context.Context, opts *htcondor.UserRecordQueryOptions) ([]htcondor.UserRecord, error)
}

// Schedd is the schedd directory: the schedd's user records, read as the
// server's own account. An absent record, or one with no Enabled, is an
// active account.
type Schedd struct {
	// Records returns the schedd and the context to query it with (one
	// carrying the service account's credentials).
	Records func(ctx context.Context) (UserRecords, context.Context, error)
	// UIDDomain is the schedd's UID_DOMAIN: records are "<user>@<domain>".
	// Empty: records of any domain are read by their local part.
	UIDDomain string
	// Logger warns, once, about disabled records of another domain.
	Logger *slog.Logger

	warned sync.Once
}

var recordProjection = []string{"MyType", "User", "Enabled", "DisableReason"}

// Name implements Backend.
func (s *Schedd) Name() string { return "schedd" }

// Bulk implements Backend: one query lists every disabled record.
func (s *Schedd) Bulk() bool { return true }

// Disabled implements Backend.
func (s *Schedd) Disabled(ctx context.Context) (map[string]string, error) {
	recs, qctx, err := s.Records(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := recs.QueryUserRecords(qctx, &htcondor.UserRecordQueryOptions{
		Constraint: "Enabled =?= false || Enabled =?= 0",
		Projection: recordProjection,
	})
	if err != nil {
		return nil, fmt.Errorf("schedd user records: %w", err)
	}
	out := map[string]string{}
	var foreign []string
	for i := range rows {
		if !disabled(&rows[i]) {
			continue
		}
		user, ok := s.local(rows[i].User)
		if !ok {
			foreign = append(foreign, rows[i].User)
			continue
		}
		out[user] = rows[i].DisableReason
	}
	if len(foreign) > 0 && s.Logger != nil {
		s.warned.Do(func() {
			s.Logger.Warn("account directory: disabled user records of another UID_DOMAIN are not applied; set the server's UID_DOMAIN to the schedd's",
				"uid_domain", s.UIDDomain, "records", foreign)
		})
	}
	return out, nil
}

// Lookup implements Backend.
func (s *Schedd) Lookup(ctx context.Context, user string) (Record, error) {
	recs, qctx, err := s.Records(ctx)
	if err != nil {
		return Record{}, err
	}
	constraint := "User =?= " + classad.Quote(user+"@"+s.UIDDomain)
	if s.UIDDomain == "" {
		constraint = fmt.Sprintf("substr(User, 0, %d) =?= %s", len(user)+1, classad.Quote(user+"@"))
	}
	rows, err := recs.QueryUserRecords(qctx, &htcondor.UserRecordQueryOptions{Constraint: constraint, Projection: recordProjection})
	if err != nil {
		return Record{}, fmt.Errorf("schedd user records: %w", err)
	}
	for i := range rows {
		if u, ok := s.local(rows[i].User); ok && u == user {
			return Record{Present: true, Disabled: disabled(&rows[i]), Reason: rows[i].DisableReason}, nil
		}
	}
	return Record{}, nil
}

// local is a record's account: its User without the UID_DOMAIN.
func (s *Schedd) local(full string) (string, bool) {
	local, domain, ok := strings.Cut(full, "@")
	if !ok || local == "" {
		return "", false
	}
	if s.UIDDomain != "" && !strings.EqualFold(domain, s.UIDDomain) {
		return "", false
	}
	return local, true
}

// disabled reads Enabled: false, or 0.
func disabled(r *htcondor.UserRecord) bool {
	if r.IsDisabled() {
		return true
	}
	if r.Ad != nil {
		if n, ok := r.Ad.EvaluateAttrInt("Enabled"); ok && n == 0 {
			return true
		}
	}
	return false
}

// ConfigVal returns the schedd's own value of a configuration knob.
type ConfigVal func(ctx context.Context, name string) (value string, ok bool, err error)

// ScheddConfig compares the schedd's own settings with the server's: its
// UID_DOMAIN, which its user records carry and which the server must
// share for the schedd directory to recognise them (empty when they
// match), and the accounts of its QUEUE_SUPER_USERS the server does not
// reserve (reserved reports whether it does).
func ScheddConfig(ctx context.Context, val ConfigVal, uidDomain string, reserved func(string) bool) (domainProblem string, supers []string, err error) {
	d, ok, err := val(ctx, "UID_DOMAIN")
	if err != nil {
		return "", nil, err
	}
	if ok && !strings.EqualFold(strings.TrimSpace(d), uidDomain) {
		domainProblem = fmt.Sprintf("the schedd's UID_DOMAIN is %q and the server's is %q: the schedd's user records are not recognised, and no account is ever seen suspended",
			strings.TrimSpace(d), uidDomain)
	}
	su, ok, err := val(ctx, "QUEUE_SUPER_USERS")
	if err != nil || !ok {
		return domainProblem, nil, err
	}
	for _, u := range strings.FieldsFunc(su, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
		local, _, _ := strings.Cut(u, "@")
		if local != "" && !reserved(local) {
			supers = append(supers, local)
		}
	}
	return domainProblem, supers, nil
}
