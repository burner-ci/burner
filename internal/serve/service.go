package serve

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/burner-ci/burner/internal/api"
	"github.com/burner-ci/burner/internal/attention"
	"github.com/burner-ci/burner/internal/awake"
	"github.com/burner-ci/burner/internal/config"
	"github.com/burner-ci/burner/internal/engine"
	"github.com/burner-ci/burner/internal/env/docker"
	"github.com/burner-ci/burner/internal/forge"
	"github.com/burner-ci/burner/internal/forge/github"
	"github.com/burner-ci/burner/internal/fsys"
	"github.com/burner-ci/burner/internal/ledger"
	"github.com/burner-ci/burner/internal/logbook"
	"github.com/burner-ci/burner/internal/policy"
	"github.com/burner-ci/burner/internal/token"
	"github.com/burner-ci/burner/internal/tools"
)

// frontDesk answers the API from the moment burner runs: while it starts, from
// what it has; then from the service.
type frontDesk struct {
	mu        sync.Mutex
	svc       *service
	started   time.Time
	machine   string
	book      *logbook.Book
	settings  *config.Settings
	served    *config.Served
	configDir string
	stateDir  string
}

func (f *frontDesk) serving(s *service) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.svc = s
}

func (f *frontDesk) get() *service {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.svc
}

func (f *frontDesk) Status() api.Status {
	if s := f.get(); s != nil {
		return s.Status()
	}
	return api.Status{Format: api.Format, Starting: true, PID: os.Getpid(), Started: f.started, Machine: f.machine}
}

func (f *frontDesk) Logs(n int) []string             { return f.book.Last(n) }
func (f *frontDesk) Follow() (<-chan string, func()) { return f.book.Follow() }
func (f *frontDesk) Envs() []api.Env                 { return Envs(f.settings, f.served) }

func (f *frontDesk) EnvCheck(ctx context.Context) []api.Check {
	if s := f.get(); s != nil {
		return s.EnvCheck(ctx)
	}
	return append([]api.Check{{Name: "burner run", OK: true, Detail: "starting"}},
		EnvCheck(ctx, docker.New(docker.Options{}), LastRunner(f.stateDir))...)
}

func (f *frontDesk) Doctor(ctx context.Context) []api.Check {
	if s := f.get(); s != nil {
		return s.Doctor(ctx)
	}
	return append(Doctor(ctx, f.configDir, f.stateDir), api.Check{Name: "burner run", OK: true,
		Detail: fmt.Sprintf("starting (process %d)", os.Getpid())})
}

// service is what the local API serves: a running burner.
type service struct {
	started   time.Time
	machine   string
	eng       *engine.Engine
	l         *ledger.Ledger
	book      *logbook.Book
	att       *attention.List
	keeper    *awake.Keeper
	runners   *runnerWatch
	settings  *config.Settings
	served    *config.Served
	d         *docker.Docker
	f         *github.Forge
	configDir string
	stateDir  string
}

func (s *service) Status() api.Status {
	st := api.Status{Format: api.Format, PID: os.Getpid(), Started: s.started, Machine: s.machine,
		Runner: s.runners.status(), Targets: s.eng.Snapshot(), Attention: s.att.Items()}
	st.Awake, _ = s.keeper.Held()
	st.Attempts, _ = s.l.Attempts()
	st.History, _, _ = s.l.History(10)
	used, _ := s.l.PoolUsage("containers")
	st.Pools = []api.Pool{{Name: "containers", Size: s.settings.Pools.Size(config.EnvLinux), Used: used}}
	return st
}

func (s *service) Logs(n int) []string             { return s.book.Last(n) }
func (s *service) Follow() (<-chan string, func()) { return s.book.Follow() }
func (s *service) Envs() []api.Env                 { return Envs(s.settings, s.served) }

func (s *service) EnvCheck(ctx context.Context) []api.Check {
	return EnvCheck(ctx, s.d, s.eng.Template())
}

func (s *service) Doctor(ctx context.Context) []api.Check {
	checks := Doctor(ctx, s.configDir, s.stateDir)
	checks = append(checks, api.Check{Name: "burner run", OK: true,
		Detail: fmt.Sprintf("running here (process %d, since %s)", os.Getpid(), s.started.Format(time.DateTime))})
	if items := s.att.Items(); len(items) > 0 {
		var w []string
		for _, it := range items {
			w = append(w, it.Key+": "+it.Cause)
		}
		checks = append(checks, api.Check{Name: "attention", Detail: strings.Join(w, "; ")})
	} else {
		checks = append(checks, api.Check{Name: "attention", OK: true, Detail: "nothing needs you"})
	}
	return checks
}

// Envs are the environments of section 4 on this machine.
func Envs(settings *config.Settings, served *config.Served) []api.Env {
	repos := func(env string) []string {
		var out []string
		for _, r := range served.Repos {
			for _, e := range r.Envs {
				if e == env {
					out = append(out, r.Name)
				}
			}
		}
		return out
	}
	return []api.Env{
		{Name: config.EnvLinux, Backend: "docker", Pool: "containers", Size: settings.Pools.Size(config.EnvLinux), Built: true, Repos: repos(config.EnvLinux)},
		{Name: "linux-vm", Backend: "vmpal", Pool: "linux-vm", Size: settings.Pools.Size("linux-vm"), Repos: repos("linux-vm")},
		{Name: config.EnvMacOS, Backend: "vmpal", Pool: "macos", Size: settings.Pools.Size(config.EnvMacOS), Repos: repos(config.EnvMacOS)},
	}
}

// EnvCheck says whether each environment can take a job now: for linux,
// Docker answering and the runner image there (template; empty: asked of
// GitHub and the registry now).
func EnvCheck(ctx context.Context, d *docker.Docker, template string) []api.Check {
	var out []api.Check
	p, err := tools.Find("docker")
	if err != nil {
		return append(out, api.Check{Name: "linux", Detail: "docker: " + err.Error() + " (install Docker Desktop, or docker on Linux)"})
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if template == "" {
		// No runner to check with: Docker answering, at least.
		cmd := exec.CommandContext(ctx, p, "version", "--format", "{{.Server.Version}}")
		cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/local/bin:/opt/homebrew/bin", "HOME=" + os.Getenv("HOME")}
		if v, err := cmd.Output(); err != nil {
			out = append(out, api.Check{Name: "linux", Detail: fmt.Sprintf("Docker doesn't answer (docker at %s): %v", p, err)})
		} else {
			out = append(out, api.Check{Name: "linux", Detail: fmt.Sprintf("Docker %s answers (%s), but no runner image is known "+
				"to check with: burner run finds the newest", strings.TrimSpace(string(v)), p)})
		}
	} else if err := d.Ready(ctx, template); err != nil {
		out = append(out, api.Check{Name: "linux", Detail: fmt.Sprintf("can't take a job: %v (docker at %s)", err, p)})
	} else {
		out = append(out, api.Check{Name: "linux", OK: true, Detail: fmt.Sprintf("ready: Docker answers (%s), the runner image %s is here, "+
			"and so is the network rule's holder", p, template)})
	}
	// Not built: said, not counted as wrong.
	out = append(out, api.Check{Name: "linux-vm", OK: true, Detail: "not built yet"}, api.Check{Name: "macos", OK: true, Detail: "not built yet"})
	return out
}

// Doctor looks at what burner needs, running or not: its sign-in, gh, Docker,
// its files, and each repo served.
func Doctor(ctx context.Context, configDir, stateDir string) []api.Check {
	var out []api.Check
	add := func(name string, ok bool, format string, args ...any) {
		out = append(out, api.Check{Name: name, OK: ok, Detail: fmt.Sprintf(format, args...)})
	}
	if p, err := tools.Find("gh"); err == nil {
		add("gh", true, "found at %s", p)
	} else {
		add("gh", true, "not installed: burner uses the token it keeps ('burner token set')")
	}
	tok, from, err := token.Default(configDir).Get(ctx)
	switch {
	case err != nil:
		add("sign-in", false, "%v", err)
	default:
		var rl struct {
			Resources struct {
				Core struct{ Remaining, Limit int } `json:"core"`
			} `json:"resources"`
		}
		c := github.New()
		c.Token = func(context.Context) (string, error) { return tok, nil }
		if err := c.Get(ctx, "/rate_limit", &rl); err != nil {
			add("sign-in", false, "a token from %s, which GitHub refuses: %v", from, err)
		} else {
			add("sign-in", true, "a token from %s, which GitHub takes (%d of %d calls left this hour)", from,
				rl.Resources.Core.Remaining, rl.Resources.Core.Limit)
		}
	}
	if p, err := tools.Find("docker"); err != nil {
		add("docker", false, "%v", err)
	} else {
		cmd := exec.CommandContext(ctx, p, "version", "--format", "{{.Server.Version}}")
		cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/local/bin:/opt/homebrew/bin", "HOME=" + os.Getenv("HOME")}
		if v, err := cmd.Output(); err != nil {
			add("docker", false, "found at %s, and the daemon doesn't answer: %v", p, err)
		} else {
			add("docker", true, "found at %s, server %s", p, strings.TrimSpace(string(v)))
		}
	}
	if _, err := os.Stat(filepath.Join(stateDir, "ledger.json")); errors.Is(err, os.ErrNotExist) {
		add("state", true, "%s: no ledger yet (burner run makes it)", stateDir)
	} else if fi, err := os.Stat(stateDir); err == nil && fi.Mode().Perm()&0o077 != 0 {
		add("state", false, "%s can be read by others (mode %o): chmod 700 it", stateDir, fi.Mode().Perm())
	} else if l, err := ledger.Open(stateDir, ledger.Options{Self: ledger.ProcessOwner(1, "doctor")}); errors.Is(err, ledger.ErrNoLedger) {
		add("state", true, "%s: no ledger yet (burner run makes it)", stateDir)
	} else if err != nil {
		add("state", false, "the ledger can't be read: %v", err)
	} else {
		all, err := l.Attempts()
		if err != nil {
			add("state", false, "the ledger can't be read: %v", err)
		} else {
			add("state", true, "%s: %d attempts in the ledger", stateDir, len(all))
		}
	}
	settings, err := config.LoadSettings(fsys.OS{}, configDir)
	if err != nil {
		add("config", false, "%v", err)
		return out
	}
	served, err := config.LoadServed(fsys.OS{}, configDir)
	if err != nil {
		add("config", false, "%v", err)
		return out
	}
	add("config", true, "%d repos served; pools: containers %d", len(served.Repos), settings.Pools.Size(config.EnvLinux))
	if tok == "" {
		return out
	}
	gh := github.New()
	gh.Token = func(context.Context) (string, error) { return tok, nil }
	for _, r := range served.Repos {
		repo, err := forge.ParseRepo(r.Name)
		if err != nil {
			continue
		}
		info, err := gh.Check(ctx, repo)
		if err == nil {
			_, err = policy.AdmitServed(info, r.ID, r.Public)
		}
		if err != nil {
			add("repo "+r.Name, false, "%v", err)
		} else {
			add("repo "+r.Name, true, "admitted")
		}
	}
	return out
}
