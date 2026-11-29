//go:build github

// The one real run of the repo check, against a private test repository the
// person running it administers:
//
//	BURNER_TEST_REPO=owner/name go test -tags github -run TestRealCheck ./internal/forge/github
package github

import (
	"context"
	"os"
	"testing"

	"github.com/burner-ci/burner/internal/forge"
	"github.com/burner-ci/burner/internal/policy"
)

func TestRealCheck(t *testing.T) {
	name := os.Getenv("BURNER_TEST_REPO")
	if name == "" {
		t.Skip("set BURNER_TEST_REPO to a private repository you administer")
	}
	repo, err := forge.ParseRepo(name)
	if err != nil {
		t.Fatal(err)
	}
	info, err := New().Check(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%+v", info)
	if !info.Repo.Equal(repo) || info.Visibility != forge.Private || !info.Admin || info.ApprovalSetting != "" {
		t.Fatalf("unexpected: %+v", info)
	}
	if _, err := policy.Admit(info, false); err != nil {
		t.Fatal(err)
	}
	if _, err := policy.Admit(info, true); err != nil {
		t.Fatal(err)
	}
	// Not there: the same answer as a repo the token can't see.
	if _, err := New().Check(context.Background(), forge.Repo{Owner: repo.Owner, Name: repo.Name + "-no-such-repo"}); err == nil {
		t.Fatal("a missing repo checked out")
	}
}
