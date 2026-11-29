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
	ConfigDir string // holds config.toml and repos.toml
	FS        fsys.FS
	GitHub    Checker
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

// parse reads [owner/name] and the flags given, in any order. A flag is
// --name or --name=value, spelled exactly; anything else starting with "-" is
// an error.
func parse(args []string, allowed ...string) (parsed, error) {
	var p parsed
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			if p.repo != "" {
				return p, &usageError{"one repository at a time"}
			}
			p.repo = a
			continue
		}
		name, val, hasVal := strings.Cut(strings.TrimPrefix(a, "--"), "=")
		if !strings.HasPrefix(a, "--") || strings.HasPrefix(a, "---") || !slices.Contains(allowed, name) {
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
				if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
					return p, &usageError{"--env needs a value, such as --env linux,macos"}
				}
				i++
				val = args[i]
			}
			if strings.TrimSpace(val) == "" {
				return p, &usageError{"--env needs a value, such as --env linux,macos"}
			}
			for _, e := range strings.Split(val, ",") {
				e = strings.TrimSpace(e)
				if e == "" {
					return p, &usageError{fmt.Sprintf("--env %q has an empty name", val)}
				}
				if !slices.Contains(p.envs, e) {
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

// load reads both files: neither is acted on unless both can be used.
func load(d Deps) (*config.Served, error) {
	if _, err := config.LoadSettings(d.FS, d.ConfigDir); err != nil {
		return nil, err
	}
	return config.LoadServed(d.FS, d.ConfigDir)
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
	// The files first: if either can't be used, nothing else is asked.
	served, err := load(d)
	if err != nil {
		return err
	}
	info, err := d.GitHub.Check(ctx, repo)
	if err != nil {
		if errors.Is(err, forge.ErrNoRepo) {
			return fmt.Errorf("%s: no such repository on GitHub, or burner's sign-in can't see it", repo)
		}
		return err
	}
	if err := nameTaken(served, info); err != nil {
		return err
	}
	optIn := p.public
	if i := served.FindID("github", info.ID); i >= 0 {
		optIn = optIn || served.Repos[i].Public // an opt-in, once given, stays
	}
	notes, err := policy.Admit(info, optIn)
	if err != nil {
		return err
	}
	var envs []string
	var oldName string
	added := false
	err = config.UpdateServed(d.FS, d.ConfigDir, func(s *config.Served) error {
		if err := nameTaken(s, info); err != nil {
			return err
		}
		i := s.FindID("github", info.ID)
		if i < 0 {
			s.Repos = append(s.Repos, config.Repo{Name: info.Repo.String(), ID: info.ID, Forge: "github"})
			i, added = len(s.Repos)-1, true
		}
		r := &s.Repos[i]
		if r.Name != info.Repo.String() {
			oldName = r.Name
		}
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
	if oldName != "" && !strings.EqualFold(oldName, info.Repo.String()) {
		fmt.Fprintf(d.Stdout, "GitHub renamed %s to %s: it is the same repository (ID %d), now kept under its new name.\n",
			oldName, info.Repo, info.ID)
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

// nameTaken refuses a name served here for one repository that GitHub now gives
// to another: the one served was renamed or deleted, and another took the name.
func nameTaken(s *config.Served, info forge.RepoInfo) error {
	i := s.FindName("github", info.Repo)
	if i < 0 || s.Repos[i].ID == info.ID {
		return nil
	}
	return fmt.Errorf("%s is served here as repository %d, but GitHub now gives that name to repository %d: the one "+
		"served was renamed or deleted. Add the one served under its new name, or run 'burner remove %s' first to "+
		"serve the new one", s.Repos[i].Name, s.Repos[i].ID, info.ID, s.Repos[i].Name)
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
	if _, err := load(d); err != nil {
		return err
	}
	// Match on the ID GitHub gives the name now. Where GitHub has no such repo,
	// or can't be asked, the entry last seen under the name goes: removing serves
	// less, never more.
	info, cerr := d.GitHub.Check(ctx, repo)
	var removed config.Repo
	var how string
	err = config.UpdateServed(d.FS, d.ConfigDir, func(s *config.Served) error {
		i := -1
		if cerr == nil {
			i = s.FindID("github", info.ID)
		}
		if i < 0 {
			i = s.FindName("github", repo)
			switch {
			case i < 0:
				return fmt.Errorf("%s isn't served here (burner list shows what is)", repo)
			case cerr == nil:
				how = fmt.Sprintf(" (the entry last seen under that name, repository %d; GitHub now gives the name to repository %d)",
					s.Repos[i].ID, info.ID)
			case errors.Is(cerr, forge.ErrNoRepo):
				how = " (GitHub has no repository of that name now, or can't show it: the entry last seen under it)"
			default:
				how = " (GitHub couldn't be asked: the entry last seen under that name). " + cerr.Error()
			}
		}
		removed = s.Repos[i]
		s.Repos = slices.Delete(s.Repos, i, i+1)
		return nil
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(d.Stdout, "No longer serving %s here%s. A job under way finishes; the runners and instances burner "+
		"made for it are removed by its service, from its ledger.\n", removed.Name, how)
	return nil
}

func list(args []string, d Deps) error {
	if len(args) > 0 {
		return &usageError{"list takes no arguments"}
	}
	s, err := load(d)
	if err != nil {
		return err
	}
	if len(s.Repos) == 0 {
		fmt.Fprintln(d.Stdout, "No repository is served here. Add one with: burner add [owner/name]")
		return nil
	}
	w := 0
	for _, r := range s.Repos {
		w = max(w, len(r.Name))
	}
	for _, r := range s.Repos {
		extra := ""
		if r.Public {
			extra = "  (public allowed)"
		}
		fmt.Fprintf(d.Stdout, "%-*s  %s%s\n", w, r.Name, strings.Join(r.Envs, ", "), extra)
	}
	return nil
}
