// Command burner serves CI jobs in containers and VMs that are used once.
package main

import (
	"bufio"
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
	"sync"
	"syscall"
	"time"

	"github.com/burner-ci/burner/internal/api"
	"github.com/burner-ci/burner/internal/cli"
	"github.com/burner-ci/burner/internal/config"
	"github.com/burner-ci/burner/internal/disk"
	"github.com/burner-ci/burner/internal/env/docker"
	"github.com/burner-ci/burner/internal/forge/github"
	"github.com/burner-ci/burner/internal/fsys"
	"github.com/burner-ci/burner/internal/ledger"
	"github.com/burner-ci/burner/internal/runner"
	"github.com/burner-ci/burner/internal/serve"
	"github.com/burner-ci/burner/internal/service"
	"github.com/burner-ci/burner/internal/token"
)

var version = "dev"

func main() {
	// A closed terminal ends a command as Ctrl-C does: what it had under way
	// (env check's clone) is cleaned up, not left.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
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
			return serve.Run(ctx, serve.Options{ConfigDir: dir, StateDir: state, Out: os.Stdout, Version: version})
		},
		Service:    local(dir, state),
		Host:       host(dir, state),
		Tokens:     token.Default(dir),
		ReadSecret: func(prompt io.Writer) (string, error) { return token.ReadSecret(ctx, os.Stdin, prompt) },
		Ask:        ask,
	}))
}

// ask asks the person at the terminal, and reads the line they type. With no
// terminal on standard input there is nobody to ask: a script's input, or
// none, is never taken for an answer.
func ask(question string) (string, bool) {
	fi, err := os.Stdin.Stat()
	if err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		return "", false
	}
	fmt.Fprint(os.Stdout, question)
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		fmt.Fprintln(os.Stdout)
		return "", false
	}
	return line, true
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
			settings, err := config.LoadSettings(fsys.OS{}, configDir)
			if err != nil {
				return []api.Check{{Name: "config", Detail: err.Error()}}
			}
			served, err := config.LoadServed(fsys.OS{}, configDir)
			if err != nil {
				return []api.Check{{Name: "config", Detail: err.Error()}}
			}
			w := serve.CheckWith{Settings: settings, Served: served, VMPal: serve.VMCLI(), Runners: serve.LastTarballs(stateDir),
				Docker: docker.New(docker.Options{MinFree: uint64(settings.Disk.MinFree(config.EnvLinux)) * disk.GB})}
			rel, err := runner.Latest(ctx, github.New())
			if err == nil {
				// The runner's files for the VM kinds that have a template,
				// as burner run would have them.
				var kinds []string
				for _, k := range serve.VMKinds {
					if settings.Templates.Name(k) != "" {
						kinds = append(kinds, k)
					}
				}
				w.Runners = serve.FetchTarballs(ctx, rel, stateDir, kinds)
				w.Template, err = runner.Images{Base: runner.Registry}.Image(ctx, rel.Version)
			}
			if err != nil {
				detail := "the newest runner can't be asked for: " + err.Error()
				if img := serve.LastRunner(stateDir); img != "" {
					w.Template, detail = img, detail+"; checked with the one burner used last"
				}
				out = append(out, api.Check{Name: "runner", Detail: detail})
			}
			// A template is checked in a clone, which is an attempt of the
			// ledger like a job's: what a check cut short leaves, burner's
			// next start settles.
			if self, err := ledger.Self(); err == nil {
				if l, err := ledger.Init(stateDir, ledger.Options{Self: self}); err == nil {
					w.Ledger, w.Settlers = l, serve.Settlers(w.Docker, serve.VMSettler(w.VMPal, nil), github.NewForge())
				}
			}
			return append(out, serve.EnvCheck(ctx, w)...)
		},
		Doctor: func(ctx context.Context) []api.Check { return serve.Doctor(ctx, configDir, stateDir) },
	}
}

// host is the system's service manager, and what up checks first.
func host(configDir, stateDir string) cli.Host {
	m := service.Default(stateDir)
	h := cli.Host{
		Manager:   m,
		ConfigSum: func() string { return serve.ConfigSum(configDir) },
		StopTotal: func(name string) time.Duration { return serve.StopBudget(name).Total() },
		Kept:      func(ctx context.Context) []string { return serve.Kept(ctx, stateDir) },
		Forget: func(ctx context.Context) ([]string, error) {
			b, err := os.ReadFile(filepath.Join(stateDir, "machine"))
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil // burner never ran here: nothing registered
			} else if err != nil {
				return nil, err
			}
			served, err := config.LoadServed(fsys.OS{}, configDir)
			if err != nil {
				return nil, err
			}
			machine := strings.TrimSpace(string(b))
			f := github.NewForge()
			var gone []string
			var errs []error
			for _, t := range serve.Targets(served, machine, runtime.GOOS, runtime.GOARCH, io.Discard) {
				found, err := f.RemoveQueue(ctx, t.Repo, t.Queue)
				switch {
				case err != nil:
					errs = append(errs, err)
				case found:
					gone = append(gone, fmt.Sprintf("the scale set %s of %s", t.Queue, t.Repo))
				}
			}
			return gone, errors.Join(errs...)
		},
		Self: sync.OnceValue(func() string {
			p, err := self()
			if err != nil {
				return ""
			}
			sum, _ := serve.FileSum(p)
			return sum
		}),
		Ready: func(ctx context.Context) error {
			served, err := config.LoadServed(fsys.OS{}, configDir)
			if err != nil {
				return err
			}
			if _, err := config.LoadSettings(fsys.OS{}, configDir); err != nil {
				return err
			}
			if len(serve.Targets(served, "m", runtime.GOOS, runtime.GOARCH, io.Discard)) == 0 {
				return errors.New("no repository is served here: burner add one first")
			}
			if _, _, err := token.Default(configDir).Get(ctx); err != nil {
				return err
			}
			return nil
		},
	}
	if runtime.GOOS == "darwin" {
		h.ErrFile = filepath.Join(stateDir, "service.err")
	}
	h.Spec = func() (service.Spec, error) {
		p, err := self()
		if err != nil {
			return service.Spec{}, err
		}
		if strings.Contains(p, string(filepath.Separator)+"go-build") {
			return service.Spec{}, fmt.Errorf("this burner (%s) is a go run build, which goes away: install it (go install, "+
				"or a release) and run burner up with that one", p)
		}
		env := map[string]string{serve.ServiceEnv: m.Name()}
		// The folders burner uses here, if this shell moved them.
		for _, k := range []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME"} {
			if v := os.Getenv(k); v != "" && filepath.IsAbs(v) {
				env[k] = v
			}
		}
		return service.Spec{Binary: p, Env: env, StateDir: stateDir}, nil
	}
	return h
}

// self is this binary's path, its links resolved.
func self() (string, error) {
	p, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(p)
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
