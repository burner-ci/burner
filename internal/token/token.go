// Package token is burner's GitHub token (section 2): the one the user gave
// burner, kept in the keychain on macOS and in a file only the user can read on
// Linux; when none was given, gh's, asked each time it is needed, so no copy is
// kept. Whoever set a token meant burner to use it, and it is usually the
// narrower one.
//
// The user gives burner a token with `burner token set`, which reads it from
// standard input, without echo on a terminal: it is on no command line and in
// no shell history. On macOS it reaches the keychain through `security -i`,
// the command on security's standard input, not its arguments.
package token

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/burner-ci/burner/internal/tools"
)

// Where a token came from.
const (
	FromGH       = "gh"
	FromKeychain = "keychain"
	FromFile     = "file"
)

// Service and Account name burner's item in the macOS keychain.
const (
	Service = "burner"
	Account = "github.com"
)

var tokenRE = regexp.MustCompile(`^[A-Za-z0-9_]{20,255}$`)

// ErrNone is a machine where burner has no token: gh isn't installed or
// signed in, and none was set.
var ErrNone = errors.New("burner has no GitHub token: sign gh in ('gh auth login'), or give burner a fine-grained " +
	"token with 'burner token set' (it reads the token from standard input)")

// Store is where burner looks for its token.
type Store struct {
	GOOS string
	// Dir holds the token file on Linux (the config directory).
	Dir string
	// Keychain is the keychain item's service name; empty is Service.
	Keychain string
	// GH finds gh; nil is tools.Find.
	GH func() (string, error)
	// Security is the macOS security command; empty is /usr/bin/security.
	Security string
}

// Default is the store of this machine.
func Default(configDir string) Store { return Store{GOOS: runtime.GOOS, Dir: configDir} }

func (s Store) service() string {
	if s.Keychain != "" {
		return s.Keychain
	}
	return Service
}

func (s Store) security() string {
	if s.Security != "" {
		return s.Security
	}
	return "/usr/bin/security"
}

func (s Store) file() string { return filepath.Join(s.Dir, "token") }

// Get returns the token and where it came from: the one burner keeps, if one
// was set; else gh's, if gh is installed and signed in. A kept token that
// can't be used is an error, not a reason to use gh's instead.
func (s Store) Get(ctx context.Context) (tok, from string, err error) {
	tok, from, err = s.kept(ctx)
	if !errors.Is(err, ErrNone) {
		return tok, from, err
	}
	find := s.GH
	if find == nil {
		find = func() (string, error) { return tools.Find("gh") }
	}
	gh, ferr := find()
	if ferr != nil {
		return "", "", ErrNone
	}
	tok, gerr := fromGH(ctx, gh)
	if gerr != nil {
		return "", "", fmt.Errorf("%w (gh: %v)", ErrNone, gerr)
	}
	return tok, FromGH, nil
}

// kept is the token burner keeps, if any.
func (s Store) kept(ctx context.Context) (string, string, error) {
	if s.GOOS == "darwin" {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, s.security(), "find-generic-password", "-s", s.service(), "-a", Account, "-w")
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + os.Getenv("HOME")}
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		if err := cmd.Run(); err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) && ee.ExitCode() == 44 { // errSecItemNotFound
				return "", "", ErrNone
			}
			return "", "", fmt.Errorf("reading burner's token from the keychain: %v: %s", err, strings.TrimSpace(errOut.String()))
		}
		tok := strings.TrimSpace(out.String())
		if !tokenRE.MatchString(tok) {
			return "", "", errors.New("the keychain's item for burner doesn't hold a token")
		}
		return tok, FromKeychain, nil
	}
	fi, err := os.Stat(s.file())
	if errors.Is(err, os.ErrNotExist) {
		return "", "", ErrNone
	}
	if err != nil {
		return "", "", err
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return "", "", fmt.Errorf("%s can be read by others (mode %o): burner won't use it; chmod 600 it", s.file(), fi.Mode().Perm())
	}
	b, err := os.ReadFile(s.file())
	if err != nil {
		return "", "", err
	}
	tok := strings.TrimSpace(string(b))
	if !tokenRE.MatchString(tok) {
		return "", "", fmt.Errorf("%s doesn't hold a token", s.file())
	}
	return tok, FromFile, nil
}

// Set keeps a token: in the keychain on macOS, in a file only the user can
// read elsewhere.
func (s Store) Set(ctx context.Context, tok string) error {
	tok = strings.TrimSpace(tok)
	if !tokenRE.MatchString(tok) {
		return errors.New("that doesn't look like a GitHub token (letters, digits and _, 20 to 255 of them)")
	}
	if s.GOOS == "darwin" {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		// The command, token included, goes on security's standard input:
		// on no command line.
		cmd := exec.CommandContext(ctx, s.security(), "-i")
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + os.Getenv("HOME")}
		cmd.Stdin = strings.NewReader(fmt.Sprintf("add-generic-password -U -s %s -a %s -l %s -w %s\n",
			s.service(), Account, s.service(), tok))
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("keeping the token in the keychain: %v: %s", err, strings.ReplaceAll(out.String(), tok, "…"))
		}
		if got, _, err := s.kept(ctx); err != nil {
			return fmt.Errorf("the keychain didn't keep the token: %v", err)
		} else if got != tok {
			return errors.New("the keychain still holds another token")
		}
		return nil
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	return writePrivate(s.file(), []byte(tok+"\n"))
}

// writePrivate writes a file only the user can read, atomically: through a
// temporary file of its own, made 0600 before anything is written to it, so
// the token is never in a file others can read, whatever lies about.
func writePrivate(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".token-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	if d, err := os.Open(filepath.Dir(path)); err == nil {
		d.Sync()
		d.Close()
	}
	return nil
}

// Remove forgets the token burner keeps. None kept is success.
func (s Store) Remove(ctx context.Context) error {
	if s.GOOS == "darwin" {
		cmd := exec.CommandContext(ctx, s.security(), "delete-generic-password", "-s", s.service(), "-a", Account)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + os.Getenv("HOME")}
		if err := cmd.Run(); err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) && ee.ExitCode() == 44 {
				return nil
			}
			return fmt.Errorf("removing the keychain's item: %w", err)
		}
		return nil
	}
	if err := os.Remove(s.file()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// fromGH asks gh for its token for github.com, with a short, explicit
// environment.
func fromGH(ctx context.Context, gh string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, gh, "auth", "token", "--hostname", "github.com")
	cmd.Env = ghEnv(os.Environ())
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errOut.String())
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return "", fmt.Errorf("gh has no token (run 'gh auth login'): %v: %s", err, msg)
	}
	tok := strings.TrimSpace(out.String())
	if !tokenRE.MatchString(tok) {
		return "", errors.New("gh's answer doesn't look like a token")
	}
	return tok, nil
}

// ghEnv keeps what gh needs to find its sign-in and nothing else.
func ghEnv(env []string) []string {
	keep := map[string]bool{"PATH": true, "HOME": true, "USER": true, "XDG_CONFIG_HOME": true,
		"GH_CONFIG_DIR": true, "GH_TOKEN": true, "GITHUB_TOKEN": true, "TMPDIR": true}
	var out []string
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if keep[k] {
			out = append(out, kv)
		}
	}
	return out
}

// ReadSecret reads one line from in, the token, without echo when in is a
// terminal (it prompts on prompt, then). Piped, it reads it as it comes. Echo
// is back on when it returns, ctx's end included (Ctrl-C).
func ReadSecret(ctx context.Context, in *os.File, prompt io.Writer) (string, error) {
	restore, err := noEcho(in)
	if err == nil {
		fmt.Fprint(prompt, "GitHub token (it isn't shown): ")
		defer func() {
			restore()
			fmt.Fprintln(prompt)
		}()
	}
	type result struct {
		s   string
		err error
	}
	done := make(chan result, 1)
	go func() {
		s, err := readLine(in)
		done <- result{s, err}
	}()
	select {
	case r := <-done:
		return r.s, r.err
	case <-ctx.Done():
		return "", ctx.Err() // echo is put back by the deferred restore
	}
}

func readLine(in io.Reader) (string, error) {
	var b []byte
	buf := make([]byte, 1)
	for len(b) < 4096 {
		n, err := in.Read(buf)
		if n == 1 {
			if buf[0] == '\n' {
				break
			}
			b = append(b, buf[0])
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
	}
	return strings.TrimSpace(string(b)), nil
}
