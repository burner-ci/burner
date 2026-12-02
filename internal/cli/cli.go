// Package cli is burner's command line.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/burner-ci/burner/internal/api"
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
	// Serve is burner run: the engine in the foreground until ctx ends.
	Serve func(ctx context.Context) error
	// Service is the running burner and what its commands say without one.
	Service Service
	// Host is the system's service manager, for up and down.
	Host Host
	// Tokens keeps burner's token; ReadSecret reads one, without echo.
	Tokens     Tokens
	ReadSecret func(prompt io.Writer) (string, error)
	// Ask asks the person at the terminal a question and returns the line
	// they typed; ok is false when there is nobody to ask (no terminal).
	Ask func(question string) (answer string, ok bool)
}

const usage = `burner: self-hosted CI runners that are used once.

  burner add [owner/name] [--env linux,linux-vm,macos] [--public] [--allow-local-network]
      serve a repository here (default: the checkout you're in, on linux);
      for a VM environment (linux-vm, macos) it says what a VM job can reach
      and asks for a yes, which --allow-local-network gives beforehand
  burner remove [owner/name | --id N]
      stop serving it (default: the checkout you're in; --id: the entry with that
      repository ID, as burner list shows it, without asking GitHub)
  burner list
      the repositories served here, and their environments
  burner up
      install burner as your service and start it (a LaunchAgent on macOS, a
      systemd user service on Linux); again, it restarts it on a new binary or
      config when no job is under way
  burner down [--wait]
      stop the service and remove it: the jobs under way end, or with --wait
      burner takes no new job and stops once they have ended
  burner run
      serve their jobs, in the foreground, until Ctrl-C
  burner status
      what burner does here: jobs under way, what needs you, the last jobs
  burner logs [-f] [-n N]
      burner's log; lines marked "job|" are a job's runner's
  burner env list | check
      the environments here, and whether each can take a job
  burner doctor
      checks burner's sign-in, gh, Docker, VMPal, its files and each repo served
  burner token set | remove
      keep a fine-grained GitHub token for burner, read from standard input
      (used before gh's; gh's is used when none is set)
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
	case "status":
		err = status(ctx, args[1:], d)
	case "logs":
		err = logs(ctx, args[1:], d)
	case "env":
		err = envCmd(ctx, args[1:], d)
	case "doctor":
		err = doctor(ctx, args[1:], d)
	case "token":
		err = tokenCmd(ctx, args[1:], d)
	case "up":
		err = up(ctx, args[1:], d)
	case "down":
		err = down(ctx, args[1:], d)
	case "run":
		if len(args) > 1 {
			err = &usageError{"run takes no arguments"}
		} else if d.Serve == nil {
			err = errors.New("run isn't available in this build")
		} else {
			err = d.Serve(ctx)
		}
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
	case errors.Is(err, errChecks):
		return 1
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
	named  bool // a repository argument was given, even an empty one
	envs   []string
	public bool
	id     int64
	// localNetwork is the yes to what a VM job can reach.
	localNetwork bool
}

// parse reads [owner/name] and the flags given, in any order. A flag is
// --name or --name=value, spelled exactly; anything else starting with "-" is
// an error.
func parse(args []string, allowed ...string) (parsed, error) {
	var p parsed
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			if p.named {
				return p, &usageError{"one repository at a time"}
			}
			if a == "" {
				return p, &usageError{"the repository named is empty"}
			}
			p.repo, p.named = a, true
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
		case "allow-local-network":
			if hasVal {
				return p, &usageError{"--allow-local-network takes no value"}
			}
			p.localNetwork = true
		case "id":
			if !hasVal {
				if i+1 >= len(args) {
					return p, &usageError{"--id needs a repository ID, as burner list shows it"}
				}
				i++
				val = args[i]
			}
			id, err := strconv.ParseInt(val, 10, 64)
			if err != nil || id <= 0 {
				return p, &usageError{fmt.Sprintf("--id %q is not a repository ID", val)}
			}
			if p.id != 0 {
				return p, &usageError{"one --id at a time"}
			}
			p.id = id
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
	p, err := parse(args, "env", "public", "allow-local-network")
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
	agreed := p.localNetwork
	if i := served.FindID("github", info.ID); i >= 0 {
		optIn = optIn || served.Repos[i].Public // an opt-in, once given, stays
		agreed = agreed || served.Repos[i].LocalNetwork
	}
	notes, err := policy.Admit(info, optIn)
	if err != nil {
		return err
	}
	// A VM job's network can't be kept to the internet (section 10): said,
	// and served only on an explicit yes, given here or once before.
	var vms []string
	for _, e := range p.envs {
		if config.IsVM(e) {
			vms = append(vms, e)
		}
	}
	if len(vms) > 0 && !agreed {
		fmt.Fprint(d.Stdout, vmNetwork(info.Repo.String(), vms))
		if d.Ask == nil {
			return errors.New("nothing was added: say yes to that with --allow-local-network")
		}
		answer, ok := d.Ask(fmt.Sprintf("Serve %s on %s so? Type yes: ", info.Repo, strings.Join(vms, " and ")))
		if !ok {
			return errors.New("nothing was added: there is nobody to ask here; say yes to that with --allow-local-network")
		}
		if strings.TrimSpace(answer) != "yes" {
			return errors.New("nothing was added: that wasn't a yes")
		}
		agreed = true
	}
	if len(vms) == 0 {
		agreed = false // nothing to agree to: a later add of a VM environment asks
	}
	var envs []string
	var oldName string
	added := false
	err = config.UpdateServed(d.FS, d.ConfigDir, func(s *config.Served) error {
		if err := nameTaken(s, info); err != nil {
			return err
		}
		i := s.FindID("github", info.ID)
		// Admitted again on what the file holds now, under its lock: an
		// opt-in read before may since have gone with its entry.
		optIn := p.public || (i >= 0 && s.Repos[i].Public)
		if _, err := policy.Admit(info, optIn); err != nil {
			return err
		}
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
		r.LocalNetwork = r.LocalNetwork || agreed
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
	if settings, err := config.LoadSettings(d.FS, d.ConfigDir); err == nil {
		for _, e := range vms {
			if settings.Templates.Name(e) == "" {
				fmt.Fprintf(d.Stdout, "Note: no %s template is named yet: its jobs wait until config.toml names the VM to clone ([templates] %s = \"…\"); "+
					"burner env check then checks it.\n", e, e)
			}
		}
	}
	if _, ok := otherService(d); ok {
		fmt.Fprintln(d.Stdout, "Its jobs run once this burner runs: burner run serves in the foreground (the service installed here is another state folder's).")
		return nil
	}
	fmt.Fprintln(d.Stdout, "Its jobs run once burner is up here: burner up installs the service, or restarts it on the new list; "+
		"a burner run in the foreground serves it once started again.")
	return nil
}

// vmNetwork says what a job in a VM can reach, before the yes that serves a
// repository on one. Found from inside real jobs in both kinds of VM
// (section 10).
func vmNetwork(repo string, envs []string) string {
	return fmt.Sprintf(`A %s job runs in a VM, and burner can't keep a VM job to the internet as it does a container job:
VMPal gives a VM the internet through this Mac, with no setting that refuses the rest.
From inside its VM, a job of %s reaches:
  - the internet;
  - this Mac's own services that listen on more than localhost (a dev server on all addresses, file or screen sharing);
  - every network this Mac is on: your local network (the router, the other machines on it), and a VPN or Tailscale's
    network the Mac is connected to, with the machines on it.
It doesn't reach this Mac's services that listen on localhost only, nor the other VMs (VMPal keeps them apart).
burner takes your shared folders, the clipboard and forwarded ports out of the clone; VMPal's own shares stay in it
(its folder for copying files into a VM, and on Linux its Rosetta files): they hold nothing of yours, but a job can
leave files in VMPal's folder for its VM on this Mac.
Whoever can push to %s, or have a pull request run there, can run such a job.
`, strings.Join(envs, " or "), repo, repo)
}

// nameTaken refuses a name served here for one repository that GitHub now gives
// to another: the one served was renamed or deleted, and another took the name.
func nameTaken(s *config.Served, info forge.RepoInfo) error {
	i := s.FindName("github", info.Repo)
	if i < 0 || s.Repos[i].ID == info.ID {
		return nil
	}
	return fmt.Errorf("%s is served here as repository %d, but GitHub now gives that name to repository %d: the one "+
		"served was renamed or deleted. If it was renamed, add it under its new name, which updates its entry; to drop "+
		"the entry, run 'burner remove --id %d'", s.Repos[i].Name, s.Repos[i].ID, info.ID, s.Repos[i].ID)
}

func remove(ctx context.Context, args []string, d Deps) error {
	p, err := parse(args, "id")
	if err != nil {
		return err
	}
	if p.id != 0 && p.named {
		return &usageError{"name a repository or give --id, not both"}
	}
	if _, err := load(d); err != nil {
		return err
	}
	if p.id != 0 {
		var removed config.Repo
		err := config.UpdateServed(d.FS, d.ConfigDir, func(s *config.Served) error {
			i := s.FindID("github", p.id)
			if i < 0 {
				return fmt.Errorf("no repository with ID %d is served here (burner list shows the IDs)", p.id)
			}
			removed = s.Repos[i]
			s.Repos = slices.Delete(s.Repos, i, i+1)
			return nil
		})
		if err != nil {
			return err
		}
		fmt.Fprintf(d.Stdout, "No longer serving %s (repository %d) here.\n", removed.Name, removed.ID)
		unregister(ctx, d, removed)
		return nil
	}
	repo, err := repoArg(ctx, p.repo, d)
	if err != nil {
		return err
	}
	// The entry is the repository with the ID GitHub gives the name now. Only
	// when GitHub has no repository of that name is the entry listed under it
	// taken; when GitHub can't be asked, nothing is removed.
	info, cerr := d.GitHub.Check(ctx, repo)
	if cerr != nil && !errors.Is(cerr, forge.ErrNoRepo) {
		return fmt.Errorf("%s: %w. Nothing was removed. Try again, or remove the entry by its ID, which doesn't ask "+
			"GitHub: burner remove --id N (burner list shows the IDs)", repo, cerr)
	}
	var removed config.Repo
	var how string
	err = config.UpdateServed(d.FS, d.ConfigDir, func(s *config.Served) error {
		var i int
		if cerr == nil {
			i = s.FindID("github", info.ID)
			if i < 0 {
				if j := s.FindName("github", repo); j >= 0 {
					return fmt.Errorf("%s isn't served here: GitHub gives that name to repository %d. The entry listed "+
						"as %s is repository %d, which GitHub calls by another name now, or no longer has: remove it with "+
						"'burner remove --id %d'", repo, info.ID, s.Repos[j].Name, s.Repos[j].ID, s.Repos[j].ID)
				}
				return fmt.Errorf("%s isn't served here (burner list shows what is)", repo)
			}
			if j := s.FindName("github", repo); j >= 0 && j != i {
				// The name is listed for one entry and GitHub gives it to another's
				// repository: which the user means is not for burner to guess.
				return fmt.Errorf("%s is listed here as repository %d, but GitHub now gives that name to repository %d, "+
					"listed here as %s. Nothing was removed: remove the one you mean with 'burner remove --id N'",
					repo, s.Repos[j].ID, info.ID, s.Repos[i].Name)
			}
			if !strings.EqualFold(s.Repos[i].Name, info.Repo.String()) {
				how = fmt.Sprintf(", listed as %s", s.Repos[i].Name)
			}
		} else {
			i = s.FindName("github", repo)
			if i < 0 {
				return fmt.Errorf("%s isn't served here (burner list shows what is)", repo)
			}
			how = ", the entry listed under that name: GitHub has no repository of that name now"
		}
		removed = s.Repos[i]
		s.Repos = slices.Delete(s.Repos, i, i+1)
		return nil
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(d.Stdout, "No longer serving %s (repository %d%s) here.\n", repo, removed.ID, how)
	unregister(ctx, d, removed)
	return nil
}

// unregister removes a removed repository's scale sets from GitHub, once no
// burner here serves it: a running burner keeps serving it, and would make a
// scale set deleted under it again, until it starts again without it.
func unregister(ctx context.Context, d Deps, removed config.Repo) {
	if d.Service.Client != nil {
		if s, err := d.Service.Client.Status(ctx); err == nil && s.Service == "" {
			fmt.Fprintf(d.Stdout, "The burner running here in the foreground (process %d) serves it until it stops: Ctrl-C "+
				"stops it; burner run again then removes its scale set from GitHub, or burner down does.\n", s.PID)
			return
		} else if err == nil {
			fmt.Fprintf(d.Stdout, "The burner running here (process %d) serves it until it starts again: burner up restarts "+
				"it without it (a job under way finishes first) and removes its scale set from GitHub. If it was the last "+
				"repository served, burner down does.\n", s.PID)
			return
		} else if !errors.Is(err, api.ErrNotRunning) {
			fmt.Fprintf(d.Stdout, "Its scale set stays on GitHub: %v. burner down removes it.\n", err)
			return
		}
	}
	if d.Host.Forget == nil {
		return
	}
	lines, err := d.Host.Forget(ctx, &removed)
	for _, l := range lines {
		fmt.Fprintln(d.Stdout, l)
	}
	if err != nil {
		fmt.Fprintf(d.Stdout, "Its scale set may stay on GitHub: %v. burner down tries again.\n", err)
	}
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
			extra = ", public allowed"
		}
		fmt.Fprintf(d.Stdout, "%-*s  %s  (id %d%s)\n", w, r.Name, strings.Join(r.Envs, ", "), r.ID, extra)
	}
	return nil
}
