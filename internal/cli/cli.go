// Package cli is burner's command line.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/burner-ci/burner/internal/config"
	"github.com/burner-ci/burner/internal/forge"
	"github.com/burner-ci/burner/internal/fsys"
	"github.com/burner-ci/burner/internal/policy"
)

// Checker is the forge's repo check.
type Checker interface {
	Check(ctx context.Context, r forge.Repo) (forge.RepoInfo, error)
}

// Deps are what the commands touch, so tests can give fakes.
type Deps struct {
	ConfigPath string
	FS         fsys.FS
	GitHub     Checker
	// Remote returns the URL of the origin remote of the checkout we're in.
	Remote         func(ctx context.Context) (string, error)
	GOOS, GOARCH   string
	Stdout, Stderr io.Writer
	Version        string
}

const usage = `burner: self-hosted CI runners that are used once.

  burner add [owner/name] [--env linux,linux-vm,macos] [--public]
      serve a repository here (default: the checkout you're in, on linux)
  burner remove [owner/name]
      stop serving it (default: the checkout you're in)
  burner list
      the repositories served here, and their environments
  burner version
`

// Run runs one command and returns its exit code.
func Run(ctx context.Context, args []string, d Deps) int {
	if len(args) == 0 {
		fmt.Fprint(d.Stderr, usage)
		return 2
	}
	var err error
	switch args[0] {
	case "add":
		err = add(ctx, args[1:], d)
	case "remove":
		err = remove(ctx, args[1:], d)
	case "list":
		err = list(args[1:], d)
	case "version":
		fmt.Fprintln(d.Stdout, "burner", d.Version)
	case "help", "-h", "--help":
		fmt.Fprint(d.Stdout, usage)
	default:
		fmt.Fprintf(d.Stderr, "burner: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
	var ue *usageError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ue):
		fmt.Fprintf(d.Stderr, "burner: %v\n\n%s", err, usage)
		return 2
	default:
		fmt.Fprintf(d.Stderr, "burner: %v\n", err)
		return 1
	}
}

type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

type parsed struct {
	repo   string
	envs   []string
	public bool
}

// parse reads [owner/name] and the flags given, in any order.
func parse(args []string, allowed ...string) (parsed, error) {
	var p parsed
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, val, hasVal := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if !strings.HasPrefix(a, "-") {
			if p.repo != "" {
				return p, &usageError{"one repository at a time"}
			}
			p.repo = a
			continue
		}
		if !slices.Contains(allowed, name) {
			return p, &usageError{fmt.Sprintf("unknown flag %s", a)}
		}
		switch name {
		case "public":
			if hasVal {
				return p, &usageError{"--public takes no value"}
			}
			p.public = true
		case "env":
			if !hasVal {
				if i+1 >= len(args) {
					return p, &usageError{"--env needs a value, such as --env linux,macos"}
				}
				i++
				val = args[i]
			}
			for _, e := range strings.Split(val, ",") {
				if e = strings.TrimSpace(e); e != "" && !slices.Contains(p.envs, e) {
					p.envs = append(p.envs, e)
				}
			}
		}
	}
	return p, nil
}

// repoArg is the repository named, or the checkout's.
func repoArg(ctx context.Context, name string, d Deps) (forge.Repo, error) {
	if name != "" {
		return forge.ParseRepo(name)
	}
	remote, err := d.Remote(ctx)
	if err != nil {
		return forge.Repo{}, fmt.Errorf("no repository named, and the checkout here has no origin to take it from: %w", err)
	}
	r, err := forge.ParseGitHubRemote(remote)
	if err != nil {
		return forge.Repo{}, fmt.Errorf("no repository named, and the checkout's origin isn't usable: %w", err)
	}
	return r, nil
}

// hostSupports says whether this machine can run an environment.
func hostSupports(env, goos, goarch string) error {
	switch {
	case goos != "darwin" && goos != "linux":
		return fmt.Errorf("burner runs on macOS and Linux, not %s", goos)
	case env == config.EnvLinuxVM && goos != "darwin":
		return errors.New("linux-vm needs a Mac for now: Linux VMs on a Linux host are not supported yet")
	case env == config.EnvMacOS && (goos != "darwin" || goarch != "arm64"):
		return errors.New("macos needs an Apple Silicon Mac")
	}
	return nil
}

// labels are what a workflow's runs-on can say to reach an environment here.
func labels(env, goos, goarch string) string {
	osName := map[string]string{"darwin": "macOS", "linux": "Linux"}[goos]
	if env != config.EnvMacOS {
		osName = "Linux"
	}
	arch := map[string]string{"arm64": "ARM64", "amd64": "X64"}[goarch]
	return fmt.Sprintf("burner-%s, or [self-hosted, %s, %s, burner-%s]", env, osName, arch, env)
}

func add(ctx context.Context, args []string, d Deps) error {
	p, err := parse(args, "env", "public")
	if err != nil {
		return err
	}
	if len(p.envs) == 0 {
		p.envs = []string{config.EnvLinux}
	}
	for _, e := range p.envs {
		if !slices.Contains(config.Envs, e) {
			return &usageError{fmt.Sprintf("unknown environment %q (the environments are %s)", e, strings.Join(config.Envs, ", "))}
		}
		if err := hostSupports(e, d.GOOS, d.GOARCH); err != nil {
			return err
		}
	}
	repo, err := repoArg(ctx, p.repo, d)
	if err != nil {
		return err
	}
	// The config first: if it can't be read, nothing else is asked.
	if _, err := config.Load(d.FS, d.ConfigPath); err != nil {
		return err
	}
	info, err := d.GitHub.Check(ctx, repo)
	if err != nil {
		if errors.Is(err, forge.ErrNoRepo) {
			return fmt.Errorf("%s: no such repository on GitHub, or burner's sign-in can't see it", repo)
		}
		return err
	}
	notes, err := policy.Admit(info, p.public)
	if err != nil {
		return err
	}
	var envs []string
	var added bool
	err = config.Update(d.FS, d.ConfigPath, func(c *config.Config) error {
		i := c.Find("github", info.Repo)
		if i < 0 {
			c.Repos = append(c.Repos, config.Repo{Name: info.Repo.String(), Forge: "github"})
			i, added = len(c.Repos)-1, true
		}
		r := &c.Repos[i]
		r.Name = info.Repo.String() // as GitHub spells it now
		for _, e := range p.envs {
			if !slices.Contains(r.Envs, e) {
				r.Envs = append(r.Envs, e)
			}
		}
		slices.SortFunc(r.Envs, func(a, b string) int { return slices.Index(config.Envs, a) - slices.Index(config.Envs, b) })
		r.Public = r.Public || p.public
		envs = r.Envs
		return nil
	})
	if err != nil {
		return err
	}
	verb := "Serving"
	if !added {
		verb = "Already served; now serving"
	}
	fmt.Fprintf(d.Stdout, "%s %s here on %s.\n", verb, info.Repo, strings.Join(envs, ", "))
	for _, e := range envs {
		fmt.Fprintf(d.Stdout, "  runs-on for %s: %s\n", e, labels(e, d.GOOS, d.GOARCH))
	}
	for _, n := range notes {
		fmt.Fprintf(d.Stdout, "Note: %s\n", n)
	}
	fmt.Fprintln(d.Stdout, "No job runs until burner's service is up, which this version doesn't have yet.")
	return nil
}

func remove(ctx context.Context, args []string, d Deps) error {
	p, err := parse(args)
	if err != nil {
		return err
	}
	repo, err := repoArg(ctx, p.repo, d)
	if err != nil {
		return err
	}
	var name string
	err = config.Update(d.FS, d.ConfigPath, func(c *config.Config) error {
		i := c.Find("github", repo)
		if i < 0 {
			return fmt.Errorf("%s isn't served here (burner list shows what is)", repo)
		}
		name = c.Repos[i].Name
		c.Repos = slices.Delete(c.Repos, i, i+1)
		return nil
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(d.Stdout, "No longer serving %s here. A job under way finishes; the runners and instances burner "+
		"made for it are removed by its service, from its ledger.\n", name)
	return nil
}

func list(args []string, d Deps) error {
	if len(args) > 0 {
		return &usageError{"list takes no arguments"}
	}
	c, err := config.Load(d.FS, d.ConfigPath)
	if err != nil {
		return err
	}
	if len(c.Repos) == 0 {
		fmt.Fprintln(d.Stdout, "No repository is served here. Add one with: burner add [owner/name]")
		return nil
	}
	w := 0
	for _, r := range c.Repos {
		w = max(w, len(r.Name))
	}
	for _, r := range c.Repos {
		extra := ""
		if r.Public {
			extra = "  (public allowed)"
		}
		fmt.Fprintf(d.Stdout, "%-*s  %s%s\n", w, r.Name, strings.Join(r.Envs, ", "), extra)
	}
	return nil
}
