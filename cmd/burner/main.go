// Command burner serves CI jobs in containers and VMs that are used once.
package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"syscall"

	"github.com/burner-ci/burner/internal/cli"
	"github.com/burner-ci/burner/internal/config"
	"github.com/burner-ci/burner/internal/forge/github"
	"github.com/burner-ci/burner/internal/fsys"
	"github.com/burner-ci/burner/internal/serve"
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
			state, err := serve.StateDir()
			if err != nil {
				return err
			}
			return serve.Run(ctx, serve.Options{ConfigDir: dir, StateDir: state, Out: os.Stdout})
		},
	}))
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
