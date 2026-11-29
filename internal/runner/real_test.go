//go:build github

package runner

import (
	"context"
	"strings"
	"testing"

	"github.com/burner-ci/burner/internal/forge/github"
)

// The newest release and its image, from GitHub itself.
func TestRealLatest(t *testing.T) {
	rel, err := Latest(context.Background(), github.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("runner %s, %d tarballs", rel.Version, len(rel.Tarballs))
	ref, err := Images{Base: Registry}.Image(context.Background(), rel.Version)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(ref, "ghcr.io/actions/actions-runner:"+rel.Version+"@sha256:") {
		t.Fatal(ref)
	}
	t.Log(ref)
}
