package serve

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/burner-ci/burner/internal/api"
	"github.com/burner-ci/burner/internal/attention"
	"github.com/burner-ci/burner/internal/awake"
	"github.com/burner-ci/burner/internal/config"
	"github.com/burner-ci/burner/internal/engine"
	"github.com/burner-ci/burner/internal/env/docker"
	"github.com/burner-ci/burner/internal/env/vmpal"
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
	ident     Identity
	cancel    context.CancelFunc // ends burner run while it starts
	stopped   bool               // a stop was asked while it started
}

// serving hands the API over to the running burner, unless a stop was asked
// while it started: then false, and burner ends instead of serving. Under the
// same lock as Stop, so a stop is either the start's or the engine's.
func (f *frontDesk) serving(s *service) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stopped {
		return false
	}
	f.svc = s
	return true
}

// stopAsked is whether a stop was asked while burner started.
func (f *frontDesk) stopAsked() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stopped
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
	st := api.Status{Format: api.Format, Starting: true, PID: os.Getpid(), Started: f.started, Machine: f.machine}
	f.ident.put(&st)
	return st
}

func (id Identity) put(st *api.Status) {
	st.Version, st.Binary, st.BinarySum, st.ConfigSum, st.Service = id.Version, id.Binary, id.BinarySum, id.ConfigSum, id.Service
	st.Token = github.TokenFrom()
	st.TokenExpires, _ = github.TokenExpires()
}

// Stop while burner starts: no job can be under way, and none is taken; what
// recovery hasn't settled stays owed for the next start.
func (f *frontDesk) Stop(mode string) error {
	f.mu.Lock()
	s := f.svc
	if s == nil {
		f.stopped = true
		f.cancel()
	}
	f.mu.Unlock()
	if s != nil {
		return s.Stop(mode)
	}
	f.book.Printf("stopping while starting, as asked (%s)", mode)
	return nil
}

func (f *frontDesk) Logs(n int) []string             { return f.book.Last(n) }
func (f *frontDesk) Follow() (<-chan string, func()) { return f.book.Follow() }
func (f *frontDesk) Envs() []api.Env                 { return Envs(f.settings, f.served) }

func (f *frontDesk) EnvCheck(ctx context.Context) []api.Check {
	if s := f.get(); s != nil {
		return s.EnvCheck(ctx)
	}
	// While burner starts, its ledger is being recovered: no clone is made.
	return append([]api.Check{{Name: "burner run", OK: true, Detail: "starting"}},
		EnvCheck(ctx, CheckWith{Docker: docker.New(docker.Options{}), Template: LastRunner(f.stateDir), Settings: f.settings,
			Served: f.served, VMPal: VMCLI(), Runners: LastTarballs(f.stateDir)})...)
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
	ident     Identity
	vcli      vmpal.CLI
	settlers  ledger.Settlers
	// run ends when burner stops; checks counts the env checks under way,
	// which burner waits for before it goes: each has a clone to delete.
	run    context.Context
	checks sync.WaitGroup
}

func (s *service) Stop(mode string) error {
	return s.eng.Drain(mode == api.StopIdle)
}

func (s *service) Status() api.Status {
	// The token's item follows what GitHub said last, now: a token set since
	// the hourly check is seen at once.
	at, known := github.TokenExpires()
	tokenItem(s.att, at, known, github.TokenFrom(), time.Now())
	st := api.Status{Format: api.Format, PID: os.Getpid(), Started: s.started, Machine: s.machine,
		Runner: s.runners.status(), Targets: s.eng.Snapshot(), Attention: s.att.Items(), Draining: s.eng.Draining()}
	s.ident.put(&st)
	st.Awake, _ = s.keeper.Held()
	st.Attempts, _ = s.l.Attempts()
	st.History, _, _ = s.l.History(10)
	st.Pools = pools(s.settings, s.served, s.l.PoolUsage)
	if s.d != nil && s.eng.Template(config.EnvLinux) != "" {
		st.ContainerCPUs, st.ContainerMemory = s.d.KnownLimits()
	}
	return st
}

func (s *service) Logs(n int) []string             { return s.book.Last(n) }
func (s *service) Follow() (<-chan string, func()) { return s.book.Follow() }
func (s *service) Envs() []api.Env                 { return Envs(s.settings, s.served) }

func (s *service) EnvCheck(ctx context.Context) []api.Check {
	// Cut short when burner stops, and waited for: its clone is deleted
	// before burner goes, not left to the next start.
	s.checks.Add(1)
	defer s.checks.Done()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if s.run != nil {
		defer context.AfterFunc(s.run, cancel)()
	}
	return EnvCheck(ctx, CheckWith{Docker: s.d, Template: cmpOr(s.eng.Template(config.EnvLinux), LastRunner(s.stateDir)),
		Settings: s.settings, Served: s.served, VMPal: s.vcli, Runners: s.runners, Ledger: s.l, Settlers: s.settlers})
}

func (s *service) Doctor(ctx context.Context) []api.Check {
	checks := Doctor(ctx, s.configDir, s.stateDir)
	// What the sign-in check just learnt of the token's end shows below.
	at, known := github.TokenExpires()
	tokenItem(s.att, at, known, github.TokenFrom(), time.Now())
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
	out := []api.Env{{Name: config.EnvLinux, Backend: "docker", Pool: "containers", Size: settings.Pools.Size(config.EnvLinux),
		Built: true, Here: true, Repos: repos(config.EnvLinux)}}
	for _, k := range VMKinds {
		out = append(out, api.Env{Name: k, Backend: vmpal.Backend, Pool: config.PoolOf(k), Size: settings.Pools.Size(k), Built: true,
			Here: runtime.GOOS == "darwin", Template: settings.Templates.Name(k), Repos: repos(k)})
	}
	return out
}

// pools are the pools status shows: the containers', and each VM kind's that
// is served or holds something.
func pools(settings *config.Settings, served *config.Served, usage func(string) (int, error)) []api.Pool {
	var out []api.Pool
	for _, e := range config.Envs {
		used, _ := usage(config.PoolOf(e))
		inUse := used > 0
		for _, r := range served.Repos {
			inUse = inUse || slices.Contains(r.Envs, e)
		}
		if inUse {
			out = append(out, api.Pool{Name: config.PoolOf(e), Size: settings.Pools.Size(e), Used: used})
		}
	}
	return out
}

// CheckWith is what env check looks with.
type CheckWith struct {
	Docker   *docker.Docker
	Template string // the runner image; empty: none is known
	Settings *config.Settings
	Served   *config.Served
	VMPal    vmpal.CLI // nil: no vmpal command here
	// Runners gives the runner to copy into a clone; nil: none is known.
	Runners Tarballs
	// Ledger and Settlers are for the checks made in a clone, which is an
	// attempt like a job's; with a nil Ledger no clone is made.
	Ledger   *ledger.Ledger
	Settlers ledger.Settlers
}

// EnvCheck says whether each environment can take a job now: for linux,
// Docker answering and the runner image there (template; empty: asked of
// GitHub and the registry now).
func EnvCheck(ctx context.Context, w CheckWith) []api.Check {
	out := linuxCheck(ctx, w.Docker, w.Template)
	for _, k := range VMKinds {
		served := false
		for _, r := range w.Served.Repos {
			served = served || slices.Contains(r.Envs, k)
		}
		out = append(out, vmChecks(ctx, k, w.Settings, w.VMPal, w.Runners, w.Ledger, w.Settlers, served)...)
	}
	return out
}

func linuxCheck(ctx context.Context, d *docker.Docker, template string) []api.Check {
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
		cpus, mem := d.Limits(ctx)
		out = append(out, api.Check{Name: "linux", OK: true, Detail: fmt.Sprintf("ready: Docker answers (%s), the runner image %s is here, "+
			"so is the network rule's holder, and Docker's disk has room; each job's container gets %s CPUs and %s of memory", p, template, cpus, mem)})
	}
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
		add("gh", true, "not installed: burner uses the token set with 'burner token set'")
	}
	if runtime.GOOS == "darwin" {
		const sec = "/usr/bin/security"
		if fi, err := os.Stat(sec); err == nil && fi.Mode()&0o111 != 0 {
			add("security", true, "found at %s (the keychain, for the token set with 'burner token set')", sec)
		} else {
			add("security", false, "%s: %v", sec, err)
		}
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
			add("sign-in", false, "%s, which GitHub refuses: %v", tokenWords(from), err)
		} else {
			words := ""
			if at, ok := github.TokenExpires(); ok {
				words = "; it " + api.ExpiryWords(at, time.Now())
			}
			// The token works: ok. One that ends soon is an item of the
			// attention list, which doctor's attention line shows.
			add("sign-in", true, "%s, which GitHub takes (%d of %d calls left this hour)%s", tokenWords(from),
				rl.Resources.Core.Remaining, rl.Resources.Core.Limit, words)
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
	if runtime.GOOS == "darwin" {
		// VMPal, for VM jobs: where its command is, and whether it answers.
		// It lists the VMs to find burner's templates by name; no other VM
		// is named here or touched.
		p, err := tools.Find("vmpal")
		switch {
		case err != nil:
			add("vmpal", true, "not installed: VM jobs (linux-vm, macos) need VMPal and its vmpal command")
		default:
			v := vmpal.New(vmpal.Options{CLI: vmpal.Command{Path: p}})
			vctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			if err := v.Answers(vctx); err != nil {
				add("vmpal", false, "found at %s, and VMPal doesn't answer: %v", p, err)
			} else {
				add("vmpal", true, "found at %s, and VMPal answers", p)
			}
			cancel()
		}
	}
	add("awake", true, "while a job runs, burner holds off %s", awake.Holds())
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
	words := fmt.Sprintf("%d repos served; pools: containers %d", len(served.Repos), settings.Pools.Size(config.EnvLinux))
	for _, k := range VMKinds {
		if t := settings.Templates.Name(k); t != "" {
			words += fmt.Sprintf(", %s %d (template %q)", k, settings.Pools.Size(k), t)
		}
	}
	add("config", true, "%s", words)
	for _, r := range served.Repos {
		for _, e := range r.Envs {
			switch {
			case config.IsVM(e) && settings.Templates.Name(e) == "":
				add("repo "+r.Name+" "+e, false, "served on %s, and no %s template is named in config.toml ([templates] %s = \"…\"): its jobs wait", e, e, e)
			case config.IsVM(e) && !r.LocalNetwork:
				add("repo "+r.Name+" "+e, false, "its %s jobs aren't served: what a VM job can reach wasn't agreed to (burner add %s --env %s asks)", e, r.Name, e)
			}
		}
	}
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

// tokenWords says which token burner uses, never its value.
func tokenWords(from string) string {
	if from == token.FromGH {
		return "gh's token (none set with burner token set)"
	}
	return "the token set with burner token set, from the " + from
}
