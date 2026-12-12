package daemoncmd

import (
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/golang-htcondor/audit"
)

func TestEventAdRoundTrip(t *testing.T) {
	AllowReport("app.test.reportable")
	in := Event{Type: "app.test.reportable", Outcome: audit.OutcomeFailure, Reason: "invalid", Error: "name: is required", Subject: "id-1", ClaimedUser: "root",
		Details: map[string]any{"Action": "open", "Events": int64(2), "Flag": true}}
	ad, err := in.ad()
	if err != nil {
		t.Fatal(err)
	}
	out, err := eventFromAd(ad)
	if err != nil {
		t.Fatal(err)
	}
	if out.Type != in.Type || out.Subject != "id-1" || out.ClaimedUser != "root" || out.Details["Action"] != "open" || out.Error != in.Error || out.Reason != "invalid" ||
		out.Details["Events"] != int64(2) || out.Details["Flag"] != true || len(out.Details) != 3 {
		t.Errorf("round trip: %+v", out)
	}

	long := strings.Repeat("x", 2*maxValueLen)
	in.Details = map[string]any{"Long": long}
	ad, _ = in.ad()
	if out, err = eventFromAd(ad); err != nil || len(out.Details["Long"].(string)) != maxValueLen {
		t.Errorf("long value: %v", err)
	}
}

func TestEventAdRefused(t *testing.T) {
	AllowReport("app.test.reportable")
	many := map[string]any{}
	for i := range maxDetails + 1 {
		many[strings.Repeat("k", i+1)] = "v"
	}
	for name, e := range map[string]Event{
		"type not reportable": {Type: "app.iri.job.submit", Outcome: audit.OutcomeSuccess},
		"bad outcome":         {Type: "app.test.reportable", Outcome: "maybe"},
		"too many details":    {Type: "app.test.reportable", Outcome: audit.OutcomeSuccess, Details: many},
		"nested detail":       {Type: "app.test.reportable", Outcome: audit.OutcomeSuccess, Details: map[string]any{"N": map[string]any{"a": 1}}},
	} {
		ad, err := e.ad()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eventFromAd(ad); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestReplyError(t *testing.T) {
	ok := classad.New()
	ok.InsertAttrString("Error", "")
	if err := replyError(ok); err != nil {
		t.Errorf("empty error: %v", err)
	}
	bad := classad.New()
	bad.InsertAttrString("Error", "no")
	if err := replyError(bad); err == nil || !strings.Contains(err.Error(), "no") {
		t.Errorf("refusal: %v", err)
	}
}
