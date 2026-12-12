//go:build tools

// Package deps pins the programs the Docker test images build from source.
// Nothing imports it; the build tag keeps it out of ordinary builds while the
// imports stay real requirements, so go mod tidy keeps them and go.sum
// verifies them.
package deps

import (
	// htcondordb, built into the test/env images (test/env/ap/env.sh and
	// test/env/ce-common/prepare.sh take its source at this version's tag).
	_ "github.com/htcondor/htcondordb/cmd/htcondordb"
)
