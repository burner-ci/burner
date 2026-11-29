package forge

import (
	"errors"
	"testing"
)

func TestParseRepo(t *testing.T) {
	good := map[string]Repo{
		"octo/demo":        {"octo", "demo"},
		"Octo-Org/my.repo": {"Octo-Org", "my.repo"},
		"a/b_c-d":          {"a", "b_c-d"},
		"octo_acme/demo":   {"octo_acme", "demo"}, // an Enterprise Managed User
	}
	for s, want := range good {
		if got, err := ParseRepo(s); err != nil || got != want {
			t.Errorf("%q: %v %v", s, got, err)
		}
	}
	for _, s := range []string{"", "octo", "octo/", "/demo", "octo/demo/x", "-octo/demo", "octo/..", "octo/de mo",
		"_octo/demo", "octo_/demo", "octo/demo\n"} {
		if _, err := ParseRepo(s); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
	if !(Repo{"Octo", "Demo"}).Equal(Repo{"octo", "demo"}) {
		t.Error("names differ only in case")
	}
}

func TestParseGitHubRemote(t *testing.T) {
	want := Repo{"octo", "demo"}
	for _, s := range []string{
		"https://github.com/octo/demo.git", "https://github.com/octo/demo", "https://github.com/octo/demo/",
		"git@github.com:octo/demo.git", "ssh://git@github.com/octo/demo.git", "https://user@GitHub.com/octo/demo.git",
		" git@github.com:octo/demo\n",
	} {
		if got, err := ParseGitHubRemote(s); err != nil || got != want {
			t.Errorf("%q: %v %v", s, got, err)
		}
	}
	for _, s := range []string{"https://gitlab.com/octo/demo.git", "git@example.com:octo/demo.git"} {
		if _, err := ParseGitHubRemote(s); !errors.Is(err, ErrNotGitHub) {
			t.Errorf("%q: %v", s, err)
		}
	}
	for _, s := range []string{"", "demo", "/local/path/repo", "https://github.com/octo", "git@github.com"} {
		if _, err := ParseGitHubRemote(s); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}
