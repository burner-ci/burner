// Package serve is burner run: the engine for the repos in repos.toml, in the
// foreground, with the real adapters.
package serve

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"errors"
	"fmt"
	"github.com/burner-ci/burner/internal/api"
	"github.com/burner-ci/burner/internal/attention"
	"github.com/burner-ci/burner/internal/awake"
	"github.com/burner-ci/burner/internal/logbook"
	"github.com/burner-ci/burner/internal/token"
	"github.com/burner-ci/burner/internal/tools"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/burner-ci/burner/internal/config"
	"github.com/burner-ci/burner/internal/engine"
	"github.com/burner-ci/burner/internal/env/docker"
	"github.com/burner-ci/burner/internal/forge"
	"github.com/burner-ci/burner/internal/forge/github"
	"github.com/burner-ci/burner/internal/fsys"
	"github.com/burner-ci/burner/internal/ledger"
)

// Options are what a run is made of. Zero values take the real ones.
type Options struct {
	ConfigDir string
	StateDir  string
	Out       io.Writer
	Forge     *github.Forge
	Docker    *docker.Docker
	// Targets, when set, replaces the targets made from repos.toml (the real
	// tests use it for two scale sets on one repo).
	Targets func(machine string, defaults []engine.Target) []engine.Target
	// Engine adjusts the engine's settings before it runs.
	Engine func(*engine.Config)
	// Version is the binary's, for status.
	Version string
}

// ServiceEnv names the service manager burner runs under, set in the
// LaunchAgent's or the unit's environment ("launchd", "systemd"); absent in
// the foreground.
const ServiceEnv = "BURNER_SERVICE"

// Tools are the programs burner runs, found without a login shell's PATH.
var Tools = []string{"docker", "gh"}

// StateDir is where the ledger, the lock and this machine's name are:
// $XDG_STATE_HOME/burner, or ~/.local/state/burner.
func StateDir() (string, error) {
	if d := os.Getenv("XDG_STATE_HOME"); d != "" && filepath.IsAbs(d) {
		return filepath.Join(d, "burner"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "state", "burner"), nil
}

// ErrRunning is a second burner run while one is going.
var ErrRunning = errors.New("burner run is already running on this machine")

// Lock holds the state directory for this process: a second run is refused.
// The lock goes with the process, however it ends.
func Lock(dir string) (release func(), err error) {
	f, err := os.OpenFile(filepath.Join(dir, "run.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		b, _ := os.ReadFile(f.Name())
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%w (process %s)", ErrRunning, strings.TrimSpace(string(b)))
		}
		return nil, err
	}
	f.Truncate(0)
	f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
	return func() { f.Close() }, nil
}

var machineRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,18}[a-z0-9])?$`)

// Machine is this machine's name in scale sets and runners, fixed once (a
// Mac's hostname changes with the network) and checked for characters
// (section 9).
func Machine(dir string) (string, error) {
	path := filepath.Join(dir, "machine")
	if b, err := os.ReadFile(path); err == nil {
		m := strings.TrimSpace(string(b))
		if !machineRE.MatchString(m) {
			return "", fmt.Errorf("%s holds %q, which isn't a machine name (a to z, 0 to 9, hyphens; up to 20)", path, m)
		}
		return m, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	// The hostname, cut short, and a random part: two machines of one name
	// (two "ubuntu") don't share a scale set.
	h, _ := os.Hostname()
	h = strings.ToLower(strings.SplitN(h, ".", 2)[0])
	h = regexp.MustCompile(`[^a-z0-9-]+`).ReplaceAllString(h, "-")
	h = strings.Trim(h, "-")
	if len(h) > 15 {
		h = strings.Trim(h[:15], "-")
	}
	if h == "" {
		h = "machine"
	}
	b := make([]byte, 2)
	rand.Read(b)
	h = fmt.Sprintf("%s-%x", h, b)
	if !machineRE.MatchString(h) {
		return "", fmt.Errorf("can't make a machine name of the hostname (%q)", h)
	}
	if err := fsys.WriteFileAtomic(fsys.OS{}, path, []byte(h+"\n")); err != nil {
		return "", err
	}
	return h, nil
}

// Targets is one scale set per served repo on Linux: the environment built so
// far. Others are named, and left.
func Targets(served *config.Served, machine, goarch string, out io.Writer) []engine.Target {
	arch := map[string]string{"arm64": "ARM64", "amd64": "X64"}[goarch]
	var ts []engine.Target
	for _, r := range served.Repos {
		repo, err := forge.ParseRepo(r.Name)
		if err != nil {
			continue
		}
		for _, e := range r.Envs {
			if e != config.EnvLinux {
				fmt.Fprintf(out, "%s: the %s environment isn't built yet: its jobs aren't served\n", r.Name, e)
				continue
			}
			ts = append(ts, engine.Target{Repo: repo, RepoID: r.ID, Public: r.Public,
				Queue:  "burner-linux-" + machine,
				Labels: []string{"burner-linux", "self-hosted", "Linux", arch},
				Pool:   "containers", HandlePrefix: "burner-linux"})
		}
	}
	return ts
}

// LogFile is burner's log in a state directory.
func LogFile(stateDir string) string { return filepath.Join(stateDir, "burner.log") }

// Run serves until ctx ends, or until a stop asked through the API (Drain)
// finds no job under way.
func Run(ctx context.Context, o Options) (err error) {
	if o.Out == nil {
		o.Out = os.Stdout
	}
	if err := os.MkdirAll(o.StateDir, 0o700); err != nil {
		return err
	}
	release, err := Lock(o.StateDir)
	if err != nil {
		return err
	}
	defer release()
	book, err := logbook.Open(LogFile(o.StateDir), logbook.Options{Echo: o.Out})
	if err != nil {
		return err
	}
	defer book.Close()
	var front *frontDesk
	// Why burner stopped is in its log: under a service, nobody sees its
	// standard error. A stop asked while it started is a stop as asked, not
	// an error: exit 0, which the system doesn't restart.
	defer func() {
		if front != nil && front.stopAsked() {
			err = nil
		}
		if err != nil {
			book.Printf("burner stopped: %v", err)
		}
	}()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for _, t := range tools.ExtendPath(Tools...) {
		if t.Err != nil {
			book.Printf("burner: %s: %v", t.Name, t.Err)
		} else {
			book.Printf("burner: %s found at %s", t.Name, t.Path)
		}
	}
	settings, err := config.LoadSettings(fsys.OS{}, o.ConfigDir)
	if err != nil {
		return err
	}
	served, err := config.LoadServed(fsys.OS{}, o.ConfigDir)
	if err != nil {
		return err
	}
	ident := identity(o)
	machine, err := Machine(o.StateDir)
	if err != nil {
		return err
	}
	// The local API, at once: while burner starts, status says so.
	ln, err := api.Listen(o.StateDir)
	if err != nil {
		return fmt.Errorf("the local API's socket: %w", err)
	}
	front = &frontDesk{started: time.Now(), machine: machine, book: book, settings: settings, served: served,
		configDir: o.ConfigDir, stateDir: o.StateDir, ident: ident, cancel: cancel}
	apiCtx, stopAPI := context.WithCancel(context.Background())
	apiDone := make(chan struct{})
	go func() { api.Serve(apiCtx, ln, front); close(apiDone) }()
	defer func() { stopAPI(); <-apiDone }()
	self, err := ledger.Self()
	if err != nil {
		return err
	}
	l, err := ledger.Init(o.StateDir, ledger.Options{Self: self})
	if err != nil {
		return err
	}
	f := o.Forge
	if f == nil {
		f = github.NewForge()
	}
	d := o.Docker
	if d == nil {
		d = docker.New(docker.Options{})
	}
	settlers := Settlers(d, f)
	// What a burner that ended left is settled first, whatever is needed to
	// start new jobs: no repo served any more, GitHub or the registry out of
	// reach, Docker without the runner image.
	if rep, err := l.Recover(ctx, ledger.Processes{}, settlers); err != nil {
		return fmt.Errorf("recovering the ledger: %w", err)
	} else if rep.Adopted > 0 || len(rep.Owed) > 0 {
		book.Printf("recovery: %d attempts of an ended burner taken over, %d settled, %d still owed",
			rep.Adopted, rep.Finished, len(rep.Owed))
	}
	targets := Targets(served, machine, runtime.GOARCH, book)
	if o.Targets != nil {
		targets = o.Targets(machine, targets)
	}
	if len(targets) == 0 {
		return errors.New("no repository is served on linux here: burner add one first")
	}
	stop := StopBudget(ident.Service)
	att := attention.New(settings.Attention.Command, book.Printf)
	defer att.Wait(stop.Attention)
	keeper := awake.New(book.Printf)
	runners := &runnerWatch{state: filepath.Join(o.StateDir, "runner.json"), gh: f.API, att: att, log: book.Printf,
		now: time.Now, ready: d.Ready}
	// The newest runner, by its image's digest (section 7); the one used last
	// when GitHub or the registry can't be asked now.
	template, err := runners.check(ctx)
	if err != nil {
		return err
	}
	book.Printf("burner: machine %s, runner %s (%s)", machine, runners.status().Version, template)
	if err := d.Ready(ctx, template); err != nil {
		return fmt.Errorf("the linux environment isn't ready: %w", err)
	}
	c := engine.Config{
		Targets:  targets,
		PoolSize: func(string) int { return settings.Pools.Size(config.EnvLinux) },
		Forge:    f, Env: d, Backend: "docker", Template: template,
		Ledger:    l,
		Settlers:  settlers,
		Owner:     machine,
		Logf:      book.Printf,
		JobLog:    book.Job,
		Attention: att,
		Awake:     keeper,
		SignIn: func(err error) bool {
			return errors.Is(err, github.ErrToken) || errors.Is(err, github.ErrNoToken) || errors.Is(err, token.ErrNone)
		},
		StopWait:  stop.Cleanup,
		StopGrace: stop.Grace,
	}
	if o.Engine != nil {
		o.Engine(&c)
	}
	eng := engine.New(c)
	// From now on the API serves the running burner; or, if a stop was asked
	// while it started, nothing is served and burner ends.
	if !front.serving(&service{started: front.started, machine: machine, eng: eng, l: l, book: book, att: att, keeper: keeper,
		runners: runners, settings: settings, served: served, d: d, f: f, configDir: o.ConfigDir, stateDir: o.StateDir,
		ident: ident}) {
		return nil
	}
	// Once a day, a newer runner: the next job uses it.
	go runners.loop(ctx, eng.SetTemplate)
	return eng.Run(ctx)
}

// Settlers settle with Docker and GitHub, and with nothing else: an attempt of
// another backend or forge stays owed, and says why.
func Settlers(d ledger.Instances, f *github.Forge) ledger.Settlers {
	return ledger.Settlers{
		Instances: func(b string) (ledger.Instances, error) {
			if b != "docker" {
				return nil, fmt.Errorf("no backend %q here", b)
			}
			return d, nil
		},
		Runners: func(name string) (ledger.Runners, error) {
			if name != engine.ForgeName {
				return nil, fmt.Errorf("no forge %q here", name)
			}
			return f.LedgerRunners(), nil
		},
	}
}

// Identity is what status says of the running binary and how it runs.
type Identity struct {
	Version, Binary, BinarySum, ConfigSum, Service string
}

func identity(o Options) Identity {
	id := Identity{Version: o.Version, Service: os.Getenv(ServiceEnv), ConfigSum: ConfigSum(o.ConfigDir)}
	if p, err := os.Executable(); err == nil {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			p = r
		}
		id.Binary = p
		id.BinarySum, _ = FileSum(p)
	}
	return id
}

// FileSum is a file's SHA-256, in hex.
func FileSum(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ConfigSum is the SHA-256 of config.toml and repos.toml together (a missing
// one counts as empty): a changed config has another.
func ConfigSum(configDir string) string {
	h := sha256.New()
	for _, name := range []string{"config.toml", "repos.toml"} {
		b, _ := os.ReadFile(filepath.Join(configDir, name))
		fmt.Fprintf(h, "%s %d\n", name, len(b))
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Stop is how long burner's stop waits, at most: for the jobs' cleanup, for
// the goroutines after it, and for the attention command's last run.
type Stop struct{ Cleanup, Grace, Attention time.Duration }

// Total is the longest burner takes to stop, with a few seconds for the API's
// own shutdown.
func (s Stop) Total() time.Duration { return s.Cleanup + s.Grace + s.Attention + 3*time.Second }

// StopBudget is burner's stop wait under a service manager (section 6). launchd
// kills an agent at most 60 seconds after its SIGTERM (an ExitTimeOut above 60
// is read as 60, and 0 is a kill at once), so under launchd burner's stop fits
// in 50; elsewhere, 90 seconds of cleanup and 45 more. What isn't done stays
// owed in the ledger, for the next start.
func StopBudget(serviceName string) Stop {
	if serviceName == "launchd" {
		return Stop{Cleanup: 30 * time.Second, Grace: 10 * time.Second, Attention: 5 * time.Second}
	}
	return Stop{Cleanup: 90 * time.Second, Grace: 45 * time.Second, Attention: 10 * time.Second}
}
