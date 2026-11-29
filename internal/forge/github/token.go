package github

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// ErrNoGH is a machine without gh, where burner has no token yet. (A token in
// the system keychain is for a later step.)
var ErrNoGH = errors.New("gh is not installed, and it is where burner gets its GitHub token: install gh and run " +
	"'gh auth login'")

var tokenRE = regexp.MustCompile(`^[A-Za-z0-9_]{20,255}$`)

// TokenFromGH asks gh for its token for github.com, each time it is needed. gh
// runs with a short, explicit environment.
func TokenFromGH(ctx context.Context) (string, error) {
	path, err := exec.LookPath("gh")
	if err != nil {
		return "", ErrNoGH
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "auth", "token", "--hostname", "github.com")
	cmd.Env = ghEnv(os.Environ())
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errOut.String())
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return "", fmt.Errorf("asking gh for its token (run 'gh auth login' if it isn't signed in): %v: %s", err, msg)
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
