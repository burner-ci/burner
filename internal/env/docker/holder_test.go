package docker

import (
	"strings"
	"testing"
)

// The holder's recipe starts from Alpine by its digest, and labels the image
// as burner's holder, which the holder check asks of the image it runs.
func TestHolderDockerfile(t *testing.T) {
	if !strings.Contains(holderDockerfile, "\nFROM "+AlpineRef+"\n") {
		t.Fatalf("holder.Dockerfile isn't FROM %s", AlpineRef)
	}
	if !strings.Contains(holderDockerfile, "\nLABEL "+LabelImage+"=holder\n") {
		t.Fatal("holder.Dockerfile doesn't label the image as the holder")
	}
	if HolderRef != "" && !strings.HasPrefix(HolderRef, "ghcr.io/burner-ci/burner-holder@sha256:") {
		t.Fatalf("HolderRef %q isn't the project's image by digest", HolderRef)
	}
}
