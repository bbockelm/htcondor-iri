package apcompute

import (
	"context"

	"github.com/PelicanPlatform/classad/classad"
)

// locatorMirror has the Newest method webui.NewestMirror asks for, so the
// web interface's activity reads keep htcondordb's newest rows.
var _ interface {
	Newest(ctx context.Context, table, constraint string, attrs []string, orderAttr string, k int) ([]*classad.ClassAd, error)
} = (*locatorMirror)(nil)
