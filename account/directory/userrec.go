package directory

import (
	"context"
	"fmt"
	"strings"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/message"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/tracehook"
)

// QueryUserRecords asks the schedd at address for its owner records
// (QUERY_USERREC_ADS), with the security configuration ctx carries. The
// schedd sends every matching record, then a Summary ad, in one message.
func QueryUserRecords(ctx context.Context, address string, o *htcondor.UserRecordQueryOptions) (records []htcondor.UserRecord, err error) {
	sec, err := htcondor.GetSecurityConfigOrDefault(ctx, nil, commands.QUERY_USERREC_ADS, "CLIENT", address)
	if err != nil {
		return nil, fmt.Errorf("security configuration: %w", err)
	}
	c, err := tracehook.ConnectAndAuthenticate(ctx, address, sec)
	if err != nil {
		return nil, fmt.Errorf("connecting to the schedd: %w", err)
	}
	defer func() {
		if cerr := c.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}()
	stream := c.GetStream()
	q := classad.New()
	q.InsertAttrString("TargetType", "Owner")
	if o != nil && o.Constraint != "" {
		expr, perr := classad.ParseExpr(o.Constraint)
		if perr != nil {
			return nil, fmt.Errorf("constraint %q: %w", o.Constraint, perr)
		}
		q.InsertExpr("Requirements", expr)
	}
	if o != nil && len(o.Projection) > 0 {
		q.InsertAttrString("Projection", strings.Join(o.Projection, ","))
	}
	if o != nil && o.Limit > 0 {
		q.InsertAttr("LimitResults", int64(o.Limit))
	}
	out := message.NewMessageForStream(stream)
	if err := out.PutClassAd(ctx, q); err != nil {
		return nil, err
	}
	if err := out.FinishMessage(ctx); err != nil {
		return nil, err
	}
	in := message.NewMessageFromStream(stream)
	for {
		ad, err := in.GetClassAd(ctx)
		if err != nil {
			return records, fmt.Errorf("reading a user record: %w", err)
		}
		if t, ok := ad.EvaluateAttrString("MyType"); ok && strings.EqualFold(t, "Summary") {
			return records, nil
		}
		records = append(records, recordOf(ad))
	}
}

// recordOf lifts User, Enabled (a boolean or 0/1) and DisableReason.
func recordOf(ad *classad.ClassAd) htcondor.UserRecord {
	r := htcondor.UserRecord{Ad: ad}
	if u, ok := ad.EvaluateAttrString("User"); ok {
		r.User = u
	} else if n, ok := ad.EvaluateAttrString("Name"); ok {
		r.User = n
	}
	if b, ok := ad.EvaluateAttrBool("Enabled"); ok {
		r.Enabled = &b
	} else if n, ok := ad.EvaluateAttrInt("Enabled"); ok {
		b := n != 0
		r.Enabled = &b
	}
	r.DisableReason, _ = ad.EvaluateAttrString("DisableReason")
	return r
}
