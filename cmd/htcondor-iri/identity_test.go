package main

import (
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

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
