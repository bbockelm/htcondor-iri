//go:build tools

// Package tools pins the binaries CI builds. Nothing imports it; the build
// tag keeps it out of ordinary builds while the imports stay real
// requirements that go.sum records and verifies.
package tools

import (
	// golangci-lint, built with the job's own Go: a prebuilt release binary
	// cannot read the export data of a newer Go patch release. go.mod holds
	// golang.org/x/tools at v0.52.0 or later for the same reason (v0.49
	// reads export data v4 only and Go 1.27.2 writes v5). golangci-lint
	// v2.16.0 needs github.com/gobwas/glob v1, which drops the package
	// nfpm's fileglob imports from v0.2.3, so it cannot share this module
	// with nfpm.
	_ "github.com/golangci/golangci-lint/v2/cmd/golangci-lint"

	// nfpm builds the RPM and deb packages.
	_ "github.com/goreleaser/nfpm/v2/cmd/nfpm"

	// goimports, for CI's formatting check.
	_ "golang.org/x/tools/cmd/goimports"
)
