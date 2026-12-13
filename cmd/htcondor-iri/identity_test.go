package main

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bbockelm/htcondor-iri/account/directory"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/store"
)

// TestLinkStoreNeedsHTCondorDB: without htcondordb, a server whose
// providers take links refuses to start unless IRI_IDENTITY_STORE =
// memory; one with no use for links keeps them in memory.
func TestLinkStoreNeedsHTCondorDB(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	conn := &conditionalConn{err: errors.New("no schedd in this test")}
	cfg := &config.Config{AuthProviders: []config.AuthProvider{{Name: "cilogon", Links: true}}, Links: config.Links{Store: config.IdentityStoreHTCondorDB}}
	if _, err := linkDB(cfg, conn, quiet); err == nil || !strings.Contains(err.Error(), "IRI_IDENTITY_STORE") {
		t.Errorf("links without htcondordb: %v", err)
	}
	cfg.Links.Store = config.IdentityStoreMemory
	if db, err := linkDB(cfg, conn, quiet); err != nil {
		t.Errorf("IRI_IDENTITY_STORE = memory: %v", err)
	} else if _, ok := db.(*store.Memory); !ok {
		t.Errorf("IRI_IDENTITY_STORE = memory: %T", db)
	}
	cfg = &config.Config{Links: config.Links{Store: config.IdentityStoreHTCondorDB}}
	if db, err := linkDB(cfg, conn, quiet); err != nil {
		t.Errorf("no links used: %v", err)
	} else if _, ok := db.(*store.Memory); !ok {
		t.Errorf("no links used: %T", db)
	}
	cfg.SCIM.Enable = true
	if _, err := linkDB(cfg, conn, quiet); err == nil {
		t.Error("SCIM without htcondordb was accepted")
	}
}

// TestDirectoryBackendSCIM: in scim mode the SCIM directory reads the
// schedd's records for the accounts it does not have, with the fallback
// and without it.
func TestDirectoryBackendSCIM(t *testing.T) {
	tok := filepath.Join(t.TempDir(), "scim.token")
	if err := os.WriteFile(tok, []byte("key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := 0
	for _, fallback := range []string{config.DirectorySchedd, config.FallbackNone} {
		cfg := &config.Config{Directory: config.Directory{Kind: config.DirectorySCIM, URL: "https://ap.example.org/scim/v2", TokenFile: tok, Fallback: fallback}}
		b, err := directoryBackend(cfg, nil, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatalf("fallback %s: %v", fallback, err)
		}
		sc, ok := b.(*directory.SCIM)
		if f, isFallback := b.(*directory.Fallback); isFallback {
			if fallback == config.FallbackNone {
				t.Errorf("fallback none built %T", b)
			}
			sc, ok = f.Primary.(*directory.SCIM)
		}
		if !ok {
			t.Fatalf("fallback %s: backend %T", fallback, b)
		}
		if _, isSchedd := sc.Schedd.(*directory.Schedd); !isSchedd {
			t.Errorf("fallback %s: SCIM reads absent accounts from %T", fallback, sc.Schedd)
		}
		cases++
	}
	if cases != 2 {
		t.Fatalf("%d cases", cases)
	}
}
