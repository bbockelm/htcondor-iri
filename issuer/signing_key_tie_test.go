package issuer

import (
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/store/keystore"
)

// TestReview_SigningKeyAfterRotateNowInTheSameSecond: keystore times have
// one-second resolution. A `rotate -now` in the same second as the
// previous key's start gives both keys the same ActiveFrom and Created,
// and SigningKey then keeps whichever comes first in the list (the
// keystore orders ties by kid, which is random) — often the key that
// rotate just scheduled for retirement. cmd/htcondor-iri's TestIssuerCLI
// fails intermittently for this reason. Expected: on a tie the key that is
// not retiring signs, whatever the order.
func TestReview_SigningKeyAfterRotateNowInTheSameSecond(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	old := keystore.Key{ID: "old", Algorithm: keystore.RS256, ActiveFrom: t0, Created: t0, RetireAt: t0.Add(time.Hour)}
	fresh := keystore.Key{ID: "new", Algorithm: keystore.RS256, ActiveFrom: t0, Created: t0}
	for _, keys := range [][]keystore.Key{{old, fresh}, {fresh, old}} {
		k, err := SigningKey(keys, t0, keystore.RS256)
		if err != nil {
			t.Fatal(err)
		}
		if k.ID != "new" {
			t.Errorf("order %s,%s: signing key %q, want the key rotate added", keys[0].ID, keys[1].ID, k.ID)
		}
	}
}
