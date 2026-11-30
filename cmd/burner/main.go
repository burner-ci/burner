// Command burner serves CI jobs in containers and VMs that are used once.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/burner-ci/burner/internal/api"
	"github.com/burner-ci/burner/internal/cli"
	"github.com/burner-ci/burner/internal/config"
	"github.com/burner-ci/burner/internal/env/docker"
	"github.com/burner-ci/burner/internal/forge/github"
	"github.com/burner-ci/burner/internal/fsys"
	"github.com/burner-ci/burner/internal/ledger"
	"github.com/burner-ci/burner/internal/runner"
	"github.com/burner-ci/burner/internal/serve"
	"github.com/burner-ci/burner/internal/token"
)

var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// A second Ctrl-C stops burner at once: the ledger has what is owed.
	go func() {
		<-ctx.Done()
		stop()
	}()
	dir, err := config.DefaultDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "burner: finding the config:", err)
		os.Exit(1)
	}
	state, err := serve.StateDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "burner: finding the state directory:", err)
		os.Exit(1)
	}
	os.Exit(cli.Run(ctx, os.Args[1:], cli.Deps{
		ConfigDir: dir,
		FS:        fsys.OS{},
		GitHub:    github.New(),
		Remote:    originRemote,
		GOOS:      runtime.GOOS,
		GOARCH:    runtime.GOARCH,
		Stdout:    os.Stdout,
		Stderr:    os.Stderr,
		Version:   version,
		Serve: func(ctx context.Context) error {
			return serve.Run(ctx, serve.Options{ConfigDir: dir, StateDir: state, Out: os.Stdout})
		},
		Service:    local(dir, state),
		Tokens:     token.Default(dir),
		ReadSecret: func(prompt io.Writer) (string, error) { return token.ReadSecret(ctx, os.Stdin, prompt) },
	}))
}

// local is the service commands' client of the running burner, and what they
// say without one.
func local(configDir, stateDir string) cli.Service {
	return cli.Service{
		Client:  api.Dial(stateDir),
		LogFile: serve.LogFile(stateDir),
		Ledger: func() ([]ledger.Attempt, []ledger.Entry, error) {
			if _, err := os.Stat(filepath.Join(stateDir, "ledger.json")); errors.Is(err, os.ErrNotExist) {
				return nil, nil, nil // burner hasn't run here
			}
			l, err := ledger.Open(stateDir, ledger.Options{Self: ledger.ProcessOwner(1, "reader")})
			if errors.Is(err, ledger.ErrNoLedger) {
				return nil, nil, nil
			}
			if err != nil {
				return nil, nil, err
			}
			all, err := l.Attempts()
			if err != nil {
				return nil, nil, err
			}
			h, _, err := l.History(10)
			return all, h, err
		},
		Envs: func() ([]api.Env, error) {
			settings, err := config.LoadSettings(fsys.OS{}, configDir)
			if err != nil {
				return nil, err
			}
			served, err := config.LoadServed(fsys.OS{}, configDir)
			if err != nil {
				return nil, err
			}
			return serve.Envs(settings, served), nil
		},
		EnvCheck: func(ctx context.Context) []api.Check {
			// The newest runner; or, when GitHub or the registry can't be
			// asked, the one burner used last.
			var out []api.Check
			template := ""
			rel, err := runner.Latest(ctx, github.New())
			if err == nil {
				template, err = runner.Images{Base: runner.Registry}.Image(ctx, rel.Version)
			}
			if err != nil {
				detail := "the newest runner can't be asked for: " + err.Error()
				if img := serve.LastRunner(stateDir); img != "" {
					template, detail = img, detail+"; checked with the one burner used last"
				}
				out = append(out, api.Check{Name: "runner", Detail: detail})
			}
			return append(out, serve.EnvCheck(ctx, docker.New(docker.Options{}), template)...)
		},
		Doctor: func(ctx context.Context) []api.Check { return serve.Doctor(ctx, configDir, stateDir) },
	}
}

// originRemote asks git for the origin of the checkout we're in.
func originRemote(ctx context.Context) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "remote", "get-url", "origin")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%v: %s", err, strings.TrimSpace(errOut.String()))
	}
	return strings.TrimSpace(out.String()), nil
}
