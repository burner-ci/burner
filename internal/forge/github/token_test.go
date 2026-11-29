package github

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeGH puts a gh on the PATH that runs script, and returns where it writes
// the environment it was given.
func fakeGH(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	envFile := filepath.Join(dir, "env")
	body := "#!/bin/sh\nenv > '" + envFile + "'\n" + script + "\n"
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	return envFile
}

func TestTokenFromGH(t *testing.T) {
	envFile := fakeGH(t, `[ "$*" = "auth token --hostname github.com" ] || exit 9; echo gho_0123456789abcdefghijABCDEFGHIJ012345`)
	t.Setenv("AWS_SECRET_ACCESS_KEY", "do-not-pass")
	t.Setenv("BURNER_SOMETHING", "do-not-pass")
	tok, err := TokenFromGH(context.Background())
	if err != nil || tok != "gho_0123456789abcdefghijABCDEFGHIJ012345" {
		t.Fatalf("%q %v", tok, err)
	}
	env, _ := os.ReadFile(envFile)
	if strings.Contains(string(env), "do-not-pass") {
		t.Fatalf("gh was given more than it needs:\n%s", env)
	}
}

func TestTokenFromGHRefusals(t *testing.T) {
	for name, script := range map[string]string{
		"not signed in": `echo "no oauth token found for github.com" >&2; exit 1`,
		"html":          `echo "<html>sign in</html>"`,
		"empty":         `true`,
		"two lines":     "echo gho_0123456789abcdefghij; echo gho_0123456789abcdefghij",
		"short":         `echo abc`,
	} {
		fakeGH(t, script)
		if tok, err := TokenFromGH(context.Background()); err == nil {
			t.Errorf("%s: took %q", name, tok)
		}
	}
	t.Setenv("PATH", t.TempDir())
	if _, err := TokenFromGH(context.Background()); !errors.Is(err, ErrNoGH) {
		t.Errorf("no gh: %v", err)
	}
}
