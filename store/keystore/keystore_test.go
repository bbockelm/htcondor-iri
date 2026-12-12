package keystore

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/collections/crypt"
	"github.com/htcondor/golang-htcondor/config"
)

func kek(t *testing.T, id string) crypt.KEK {
	t.Helper()
	m := make([]byte, 48)
	if _, err := rand.Read(m); err != nil {
		t.Fatal(err)
	}
	return crypt.KEK{ID: id, Material: m}
}

func open(t *testing.T, path string, now func() time.Time, keks ...crypt.KEK) *Store {
	t.Helper()
	s, err := Open(context.Background(), path, Options{KEKs: keks, Now: now})
	if err != nil {
		t.Fatalf("Open(%v): %v", ids(keks), err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func ids(keks []crypt.KEK) []string {
	var out []string
	for _, k := range keks {
		out = append(out, k.ID)
	}
	return out
}

func keyIDs(t *testing.T, s *Store) []string {
	t.Helper()
	keys, err := s.Keys(context.Background())
	if err != nil {
		t.Fatalf("Keys: %v", err)
	}
	var out []string
	for _, k := range keys {
		out = append(out, k.ID)
	}
	return out
}

func TestNoSigningKeysRefused(t *testing.T) {
	_, err := Open(context.Background(), filepath.Join(t.TempDir(), FileName), Options{})
	if !errors.Is(err, ErrNoSigningKeys) {
		t.Fatalf("err = %v, want ErrNoSigningKeys", err)
	}
}

// The master opens with any one of the signing keys it is wrapped under,
// and the issuer keys sealed under it come back intact.
func TestSealUnsealWithEachWrappingKey(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state", FileName)
	a, b := kek(t, "POOL"), kek(t, "SECOND")

	s := open(t, path, nil, a, b)
	if created, err := s.Ensure(ctx); err != nil || !created {
		t.Fatalf("Ensure = %v, %v", created, err)
	}
	if _, err := s.Add(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	want := keyIDs(t, s)
	if len(want) != 2 {
		t.Fatalf("keys = %v", want)
	}
	w, err := s.Wrappings(ctx)
	if err != nil || !slices.Equal(w, []string{"POOL", "SECOND"}) {
		t.Fatalf("wrappings = %v, %v", w, err)
	}
	_ = s.Close()

	for _, k := range []crypt.KEK{a, b} {
		s := open(t, path, nil, k)
		if got := keyIDs(t, s); !slices.Equal(got, want) {
			t.Errorf("with %s: keys = %v, want %v", k.ID, got, want)
		}
		if created, err := s.Ensure(ctx); err != nil || created {
			t.Errorf("with %s: Ensure on a populated store = %v, %v", k.ID, created, err)
		}
		_ = s.Close()
	}

	// The file is private, and holds no private key in the clear.
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", fi.Mode().Perm())
	}
	s = open(t, path, nil, a)
	keys, _ := s.Keys(ctx)
	raw := readAll(t, filepath.Dir(path))
	for _, k := range keys {
		der, err := x509.MarshalPKCS8PrivateKey(k.Signer)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, der) || bytes.Contains(raw, []byte(base64.StdEncoding.EncodeToString(der))) {
			t.Errorf("key %s is stored in the clear", k.ID)
		}
	}
	// Nothing but the keystore, its lock and no leftover temporary file.
	ents, _ := os.ReadDir(filepath.Dir(path))
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{FileName, FileName + ".lock"}) {
		t.Errorf("state directory holds %v", names)
	}
}

// readAll concatenates every file in dir.
func readAll(t *testing.T, dir string) []byte {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []byte
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, b...)
	}
	if len(out) == 0 {
		t.Fatal("no keystore bytes read")
	}
	return out
}

// A signing key added later gets its own wrapping, and then opens the
// store on its own.
func TestAddedSigningKeyGetsAWrapping(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), FileName)
	a, c := kek(t, "POOL"), kek(t, "NEW")
	s := open(t, path, nil, a)
	if _, err := s.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	want := keyIDs(t, s)
	_ = s.Close()

	s = open(t, path, nil, a, c)
	if w, _ := s.Wrappings(ctx); !slices.Equal(w, []string{"NEW", "POOL"}) {
		t.Fatalf("wrappings = %v", w)
	}
	_ = s.Close()

	s = open(t, path, nil, c)
	if got := keyIDs(t, s); !slices.Equal(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
}

// Without any key that wrapped the master, Open fails and the master is
// never replaced: the original key still opens everything afterwards.
func TestUnopenableMasterIsNeverReplaced(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), FileName)
	a := kek(t, "POOL")
	s := open(t, path, nil, a)
	if _, err := s.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	want := keyIDs(t, s)
	_ = s.Close()

	stranger := kek(t, "POOL") // same name, different material
	other := kek(t, "OTHER")
	for _, k := range [][]crypt.KEK{{stranger}, {other}} {
		_, err := Open(ctx, path, Options{KEKs: k})
		if !errors.Is(err, ErrMasterUnopenable) {
			t.Fatalf("Open(%v) err = %v, want ErrMasterUnopenable", ids(k), err)
		}
	}
	s = open(t, path, nil, a)
	if w, _ := s.Wrappings(ctx); !slices.Equal(w, []string{"POOL"}) {
		t.Errorf("wrappings = %v: a failed open must add nothing", w)
	}
	if got := keyIDs(t, s); !slices.Equal(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
}

// Two processes opening a fresh file together end up with one master.
func TestConcurrentFirstOpen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), FileName)
	a := kek(t, "POOL")
	const n = 4
	stores := make([]*Store, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { stores[i], errs[i] = Open(ctx, path, Options{KEKs: []crypt.KEK{a}}) })
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
		defer func() { _ = stores[i].Close() }()
	}
	if _, err := stores[0].Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	want := keyIDs(t, stores[0])
	for i := 1; i < n; i++ {
		if got := keyIDs(t, stores[i]); !slices.Equal(got, want) {
			t.Errorf("store %d keys = %v, want %v", i, got, want)
		}
	}
}

func TestRotation(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_800_000_000, 0)
	clock := func() time.Time { return now }
	s := open(t, filepath.Join(t.TempDir(), FileName), clock, kek(t, "POOL"))

	if _, err := s.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	keys, _ := s.Keys(ctx)
	k1 := keys[0]
	if k1.State(now) != "active" || !k1.Signing(now) || !k1.ActiveFrom.Equal(now) {
		t.Fatalf("first key %+v state %s", k1, k1.State(now))
	}

	lead, retain := 15*time.Minute, 25*time.Minute
	k2, err := s.Rotate(ctx, lead, retain)
	if err != nil {
		t.Fatal(err)
	}
	keys, _ = s.Keys(ctx)
	if len(keys) != 2 {
		t.Fatalf("keys = %d", len(keys))
	}
	byID := map[string]Key{}
	for _, k := range keys {
		byID[k.ID] = k
	}
	k1, k2 = byID[k1.ID], byID[k2.ID]
	if k2.State(now) != "pending" || k2.Signing(now) || !k2.Published(now) {
		t.Errorf("new key state %s", k2.State(now))
	}
	if k1.State(now) != "retiring" || !k1.Signing(now) {
		t.Errorf("old key state %s", k1.State(now))
	}
	switchAt := now.Add(lead)
	if !k2.Signing(switchAt) {
		t.Errorf("new key does not sign at %v", switchAt)
	}
	if !k1.RetireAt.Equal(switchAt.Add(retain)) {
		t.Errorf("old key retires %v, want %v", k1.RetireAt, switchAt.Add(retain))
	}
	if !k1.Published(switchAt.Add(retain-time.Second)) || k1.Published(switchAt.Add(retain)) {
		t.Errorf("old key publication window wrong")
	}
	if k1.State(switchAt.Add(retain)) != "retired" {
		t.Errorf("old key state after retirement %s", k1.State(switchAt.Add(retain)))
	}

	// A rotation after the old key's retirement deletes it, and leaves
	// k2 retiring and k3 pending.
	now = switchAt.Add(retain)
	k3, err := s.Rotate(ctx, lead, retain)
	if err != nil {
		t.Fatal(err)
	}
	got := keyIDs(t, s)
	if !slices.Equal(got, []string{k2.ID, k3.ID}) {
		t.Errorf("keys after second rotation = %v, want [%s %s]", got, k2.ID, k3.ID)
	}
	if k3.Algorithm != RS256 {
		t.Errorf("k3 alg %s", k3.Algorithm)
	}
}

// An entry whose sealed key belongs to another entry is refused, not
// published under the wrong id.
func TestSwappedEntryRefused(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), FileName)
	s := open(t, path, nil, kek(t, "POOL"))
	if _, err := s.Add(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	edit(t, path, func(d *document) {
		d.IssuerKeys[0].Nonce, d.IssuerKeys[0].Sealed = d.IssuerKeys[1].Nonce, d.IssuerKeys[1].Sealed
	})
	_, err := s.Keys(ctx)
	if err == nil || !strings.Contains(err.Error(), "does not match its id") {
		t.Fatalf("Keys err = %v", err)
	}
}

// A stored key that is not RSA, such as a P-256 key sealed correctly under
// its own thumbprint, is refused.
func TestNonRSAKeyRefused(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), FileName)
	s := open(t, path, nil, kek(t, "POOL"))
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	kid, err := thumbprint(ec)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(ec)
	if err != nil {
		t.Fatal(err)
	}
	nonce, sealed, err := s.aead.Seal(der)
	if err != nil {
		t.Fatal(err)
	}
	for _, alg := range []string{"ES256", RS256} {
		edit(t, path, func(d *document) {
			d.IssuerKeys = []issuerKey{{KID: kid, Alg: alg, Nonce: nonce, Sealed: sealed, Created: seconds(time.Now()), ActiveFrom: seconds(time.Now())}}
		})
		if _, err := s.Keys(ctx); err == nil || !strings.Contains(err.Error(), "is not an RS256 key") {
			t.Errorf("alg %s: Keys err = %v", alg, err)
		}
	}
}

// New keys are RSABits-bit RSA.
func TestGenerateIsRSA(t *testing.T) {
	k, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	r, ok := k.(*rsa.PrivateKey)
	if !ok || r.N.BitLen() != RSABits {
		t.Fatalf("Generate = %T", k)
	}
}

// A file that does not parse, or has another format version, stops Open
// and is left as it was.
func TestUnreadableFileRefusedAndKept(t *testing.T) {
	ctx := context.Background()
	for name, content := range map[string]string{
		"garbage":     "not json",
		"truncated":   `{"version": 1, "master_keys": [`,
		"new version": `{"version": 2, "master_keys": [], "issuer_keys": []}`,
	} {
		path := filepath.Join(t.TempDir(), FileName)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(ctx, path, Options{KEKs: []crypt.KEK{kek(t, "POOL")}}); err == nil {
			t.Errorf("%s: Open succeeded", name)
		}
		if got, _ := os.ReadFile(path); string(got) != content {
			t.Errorf("%s: file changed to %q", name, got)
		}
	}
}

// edit rewrites the keystore file through fn.
func edit(t *testing.T, path string, fn func(*document)) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var d document
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	fn(&d)
	raw, err = json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// SigningKEKs reads every key in SEC_PASSWORD_DIRECTORY.
func TestSigningKEKs(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"POOL", "OTHER"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("secret-"+name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.NewFromReader(strings.NewReader("SEC_PASSWORD_DIRECTORY = " + dir + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	keks, err := SigningKEKs(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids(keks), []string{"OTHER", "POOL"}) {
		t.Fatalf("keks = %v", ids(keks))
	}
	for _, k := range keks {
		if len(k.Material) == 0 {
			t.Errorf("%s has no material", k.ID)
		}
	}
	none, err := SigningKEKs(config.NewEmpty())
	if err != nil || len(none) != 0 {
		t.Errorf("no directory: %v, %v", ids(none), err)
	}
}
