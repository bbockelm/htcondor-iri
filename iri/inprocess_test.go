package iri

import (
	"context"
	"testing"

	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
	"github.com/bbockelm/htcondor-iri/principal"
)

// TestInProcessRequestNotCharged: the call runs inside a request already
// charged, so the API handler's Admit charges it nothing.
func TestInProcessRequestNotCharged(t *testing.T) {
	in := ratelimit.NewIncoming(ratelimit.IncomingConfig{Client: ratelimit.Rate{PerSecond: 0.001, Burst: 1}})
	r, ref := in.Begin("192.0.2.1", false, ratelimit.Session)
	if ref != nil {
		t.Fatal(ref)
	}
	ctx := ratelimit.WithRequest(context.Background(), r)
	if ref := ratelimit.Admit(ctx, "alice"); ref != nil {
		t.Fatalf("the page's request: %+v", ref)
	}
	for range 3 {
		req, err := NewInProcessRequest(ctx, "GET", "http://x/api/v2/account/whoami", nil, principal.Principal{LocalUser: "alice"})
		if err != nil {
			t.Fatal(err)
		}
		if ref := ratelimit.Admit(req.Context(), "alice"); ref != nil {
			t.Fatalf("an in-process call was charged: %+v", ref)
		}
	}
	if ref := ratelimit.Admit(ctx, "alice"); ref == nil {
		t.Fatal("alice's bucket was not empty, so the test proves nothing")
	}
}
