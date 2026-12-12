package directory

import (
	"context"
	"fmt"
	"strings"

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
	for i := range rows {
		user, ok := s.local(rows[i].User)
		if !ok || !disabled(&rows[i]) {
			continue
		}
		out[user] = rows[i].DisableReason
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
