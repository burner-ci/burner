package token

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const tok = "gho_0123456789abcdefghijABCDEFGHIJ012345"

// fakeGH is a gh that runs script, and where it writes the environment it got.
func fakeGH(t *testing.T, script string) (func() (string, error), string) {
	t.Helper()
	dir := t.TempDir()
	envFile := filepath.Join(dir, "env")
	body := "#!/bin/sh\nenv > '" + envFile + "'\n" + script + "\n"
	path := filepath.Join(dir, "gh")
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return func() (string, error) { return path, nil }, envFile
}

func noGH() (string, error) { return "", errors.New("no gh") }

func TestFromGH(t *testing.T) {
	gh, envFile := fakeGH(t, `[ "$*" = "auth token --hostname github.com" ] || exit 9; echo `+tok)
	t.Setenv("AWS_SECRET_ACCESS_KEY", "do-not-pass")
	t.Setenv("BURNER_SOMETHING", "do-not-pass")
	s := Store{GOOS: "linux", Dir: t.TempDir(), GH: gh}
	got, from, err := s.Get(context.Background())
	if err != nil || got != tok || from != FromGH {
		t.Fatalf("%q %q %v", got, from, err)
	}
	env, _ := os.ReadFile(envFile)
	if strings.Contains(string(env), "do-not-pass") {
		t.Fatalf("gh was given more than it needs:\n%s", env)
	}
}

func TestGHRefusals(t *testing.T) {
	for name, script := range map[string]string{
		"not signed in": `echo "no oauth token found for github.com" >&2; exit 1`,
		"html":          `echo "<html>sign in</html>"`,
		"empty":         `true`,
		"two lines":     "echo gho_0123456789abcdefghij; echo gho_0123456789abcdefghij",
		"short":         `echo abc`,
	} {
		gh, _ := fakeGH(t, script)
		s := Store{GOOS: "linux", Dir: t.TempDir(), GH: gh}
		if got, _, err := s.Get(context.Background()); !errors.Is(err, ErrNone) {
			t.Errorf("%s: %q %v", name, got, err)
		}
	}
}

// Without gh, or with gh not signed in, the kept token; on Linux, in a file
// only the user can read.
func TestKeptToken(t *testing.T) {
	dir := t.TempDir()
	s := Store{GOOS: "linux", Dir: dir, GH: noGH}
	if _, _, err := s.Get(context.Background()); !errors.Is(err, ErrNone) {
		t.Fatalf("none kept: %v", err)
	}
	if err := s.Set(context.Background(), "not a token!"); err == nil {
		t.Fatal("a malformed token kept")
	}
	if err := s.Set(context.Background(), " "+tok+"\n"); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(filepath.Join(dir, "token"))
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %o", fi.Mode().Perm())
	}
	if got, from, err := s.Get(context.Background()); err != nil || got != tok || from != FromFile {
		t.Fatalf("%q %q %v", got, from, err)
	}
	gh, _ := fakeGH(t, `exit 1`)
	s.GH = gh
	if got, from, _ := s.Get(context.Background()); got != tok || from != FromFile {
		t.Fatalf("gh not signed in: %q %q", got, from)
	}
	os.Chmod(filepath.Join(dir, "token"), 0o644)
	if _, _, err := s.Get(context.Background()); err == nil || !strings.Contains(err.Error(), "read by others") {
		t.Fatalf("a token others can read used: %v", err)
	}
	if err := s.Remove(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove(context.Background()); err != nil {
		t.Fatalf("removing none: %v", err)
	}
}

// The keychain is reached with the token on security's standard input, never
// its arguments.
func TestKeychainTokenOffTheCommandLine(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	store := filepath.Join(dir, "item")
	sec := filepath.Join(dir, "security")
	os.WriteFile(sec, []byte(`#!/bin/sh
echo "ARGS: $*" >> '`+log+`'
case "$1" in
-i) read line; echo "$line" | sed 's/.* -w //' > '`+store+`' ;;
find-generic-password) [ -f '`+store+`' ] || exit 44; cat '`+store+`' ;;
delete-generic-password) rm -f '`+store+`' ;;
esac
`), 0o755)
	s := Store{GOOS: "darwin", Security: sec, Keychain: "burner-test", GH: noGH}
	if err := s.Set(context.Background(), tok); err != nil {
		t.Fatal(err)
	}
	if got, from, err := s.Get(context.Background()); err != nil || got != tok || from != FromKeychain {
		t.Fatalf("%q %q %v", got, from, err)
	}
	calls, _ := os.ReadFile(log)
	if strings.Contains(string(calls), tok) {
		t.Fatalf("the token on security's command line:\n%s", calls)
	}
	s.Remove(context.Background())
	if _, _, err := s.Get(context.Background()); !errors.Is(err, ErrNone) {
		t.Fatalf("after remove: %v", err)
	}
}

func TestGHEnv(t *testing.T) {
	got := ghEnv([]string{"PATH=/bin", "HOME=/h", "AWS_SECRET=x", "GH_CONFIG_DIR=/c", "BURNER_TOKEN=y", "SSH_AUTH_SOCK=/s"})
	if strings.Join(got, " ") != "PATH=/bin HOME=/h GH_CONFIG_DIR=/c" {
		t.Fatal(got)
	}
}

// The token is never in a file others can read, whatever temporary file lies
// about in the directory.
func TestKeptFileNeverReadable(t *testing.T) {
	dir := t.TempDir()
	os.Chmod(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "token.tmp"), nil, 0o644)
	os.WriteFile(filepath.Join(dir, ".token-x"), nil, 0o644)
	s := Store{GOOS: "linux", Dir: dir, GH: noGH}
	if err := s.Set(context.Background(), tok); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(filepath.Join(dir, "token"))
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %o", fi.Mode().Perm())
	}
}

// The token set comes first, though gh has one; gh's when none is set.
func TestKeptFirst(t *testing.T) {
	gh, _ := fakeGH(t, `echo gho_fromgh0123456789abcdefghijklmnop`)
	s := Store{GOOS: "linux", Dir: t.TempDir(), GH: gh}
	if got, from, _ := s.Get(context.Background()); got != "gho_fromgh0123456789abcdefghijklmnop" || from != FromGH {
		t.Fatalf("none set: %q from %q", got, from)
	}
	if err := s.Set(context.Background(), tok); err != nil {
		t.Fatal(err)
	}
	if got, from, _ := s.Get(context.Background()); got != tok || from != FromFile {
		t.Fatalf("set: %q from %q", got, from)
	}
}

// A kept token that can't be used is an error: gh's isn't used instead.
func TestKeptUnusableNoFallback(t *testing.T) {
	gh, _ := fakeGH(t, `echo gho_fromgh0123456789abcdefghijklmnop`)
	dir := t.TempDir()
	s := Store{GOOS: "linux", Dir: dir, GH: gh}
	s.Set(context.Background(), tok)
	os.Chmod(filepath.Join(dir, "token"), 0o644)
	if got, from, err := s.Get(context.Background()); err == nil || got != "" {
		t.Fatalf("%q from %q", got, from)
	}
}

// A keychain that fails and says what it was given: the token isn't in the
// error.
func TestKeychainErrorHidesTheToken(t *testing.T) {
	sec := filepath.Join(t.TempDir(), "security")
	os.WriteFile(sec, []byte("#!/bin/sh\ncat; exit 1\n"), 0o755)
	s := Store{GOOS: "darwin", Security: sec, GH: noGH}
	err := s.Set(context.Background(), tok)
	if err == nil || strings.Contains(err.Error(), tok) {
		t.Fatalf("%v", err)
	}
}

// Reading the secret ends with its context, without leaving input taken.
func TestReadSecretCancelled(t *testing.T) {
	r, w, _ := os.Pipe()
	defer w.Close()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	if _, err := ReadSecret(ctx, r, io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

// A file the group can read is refused as well.
func TestGroupReadableRefused(t *testing.T) {
	dir := t.TempDir()
	s := Store{GOOS: "linux", Dir: dir, GH: noGH}
	s.Set(context.Background(), tok)
	os.Chmod(filepath.Join(dir, "token"), 0o640)
	if _, _, err := s.Get(context.Background()); err == nil {
		t.Fatal("a group-readable token used")
	}
}
