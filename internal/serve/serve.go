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
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/burner-ci/burner/internal/config"
	"github.com/burner-ci/burner/internal/disk"
	"github.com/burner-ci/burner/internal/engine"
	"github.com/burner-ci/burner/internal/env/docker"
	"github.com/burner-ci/burner/internal/env/vmpal"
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
	// VMPal runs the vmpal command for the VM environments; nil is the one
	// found on this machine.
	VMPal vmpal.CLI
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
var Tools = []string{"docker", "gh", "vmpal"}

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

// Targets is one scale set per served repo and environment: containers
// anywhere, VMs on a Mac (VMPal runs there), and only for a repo whose owner
// said yes to what a VM job can reach (section 10). What isn't served is
// said, and left.
func Targets(served *config.Served, machine, goos, goarch string, out io.Writer) []engine.Target {
	arch := map[string]string{"arm64": "ARM64", "amd64": "X64"}[goarch]
	var ts []engine.Target
	for _, r := range served.Repos {
		repo, err := forge.ParseRepo(r.Name)
		if err != nil {
			continue
		}
		for _, e := range r.Envs {
			t := engine.Target{Repo: repo, RepoID: r.ID, Public: r.Public, Pool: config.PoolOf(e), HandlePrefix: "burner-" + e, Kind: e}
			switch {
			case e == config.EnvLinux:
				t.Queue, t.Labels = "burner-linux-"+machine, []string{"burner-linux", "self-hosted", "Linux", arch}
			case goos != "darwin" || (e == config.EnvMacOS && goarch != "arm64"):
				fmt.Fprintf(out, "%s: %s jobs need a Mac with VMPal: not served on this machine\n", r.Name, e)
				continue
			case !r.LocalNetwork:
				fmt.Fprintf(out, "%s: its %s jobs aren't served: a VM job can reach this Mac's own services and your local network, "+
					"and that wasn't agreed to for this repository (burner add %s --env %s says what, and asks)\n", r.Name, e, r.Name, e)
				continue
			case e == config.EnvMacOS:
				t.Queue, t.Labels = "burner-macos-"+machine, []string{"burner-macos", "self-hosted", "macOS", "ARM64"}
			case e == config.EnvLinuxVM:
				// "linuxvm" in the scale set's name: "burner-linux-vm-x" is also
				// the linux scale set of a machine named "vm-x".
				t.Queue, t.Labels = "burner-linuxvm-"+machine, []string{"burner-linux-vm", "self-hosted", "Linux", arch}
			default:
				continue
			}
			ts = append(ts, t)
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
		if t.Err != nil && t.Name == "vmpal" && runtime.GOOS != "darwin" {
			continue // a Mac's tool
		}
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
		d = docker.New(ContainerOptions(settings))
	}
	vcli := o.VMPal
	if vcli == nil {
		vcli = VMCLI()
	}
	handles := &vmpal.Handles{}
	settlers := Settlers(d, VMSettler(vcli, handles), f)
	// What a burner that ended left is settled first, whatever is needed to
	// start new jobs: no repo served any more, GitHub or the registry out of
	// reach, Docker without the runner image.
	if rep, err := l.Recover(ctx, ledger.Processes{}, settlers); err != nil {
		return fmt.Errorf("recovering the ledger: %w", err)
	} else if rep.Adopted > 0 || len(rep.Owed) > 0 {
		book.Printf("recovery: %d attempts of an ended burner taken over, %d settled, %d still owed",
			rep.Adopted, rep.Finished, len(rep.Owed))
	}
	targets := Targets(served, machine, runtime.GOOS, runtime.GOARCH, book)
	if o.Targets != nil {
		targets = o.Targets(machine, targets)
	}
	// The scale sets of a repository or an environment served no more are
	// removed, and the ones about to be made are written down first.
	if err := settleRegistered(ctx, f, o.StateDir, RegistrationsOf(targets), book); err != nil {
		return fmt.Errorf("the list of scale sets made here: %w", err)
	}
	if len(targets) == 0 {
		return errors.New("no repository is served here: burner add one first")
	}
	// What the targets need: the runner image for containers, the runner's
	// files for each kind of VM.
	needs := map[string]bool{}
	for _, t := range targets {
		needs[cmpOr(t.Kind, config.EnvLinux)] = true
	}
	var platforms []string
	for _, k := range VMKinds {
		if needs[k] {
			platforms = append(platforms, vmpal.Platform(k))
		}
	}
	stop := StopBudget(ident.Service)
	att := attention.New(settings.Attention.Command, book.Printf)
	defer att.Wait(stop.Attention)
	keeper := awake.New(book.Printf)
	runners := &runnerWatch{state: filepath.Join(o.StateDir, "runner.json"), gh: f.API, att: att, log: book.Printf,
		now: time.Now, ready: d.Have, noImage: !needs[config.EnvLinux], platforms: platforms, dir: RunnersDir(o.StateDir)}
	// The newest runner, by its image's digest and its files' (section 7);
	// the one used last when GitHub or the registry can't be asked now.
	template, err := runners.check(ctx)
	if err != nil {
		return err
	}
	book.Printf("burner: machine %s, runner %s (%s)", machine, runners.status().Version, cmpOr(template, "for VMs"))
	kinds := map[string]engine.Kind{}
	if needs[config.EnvLinux] {
		cpus, mem := d.Limits(ctx)
		book.Printf("burner: each job's container gets %s CPUs and %s of memory", cpus, mem)
		// A linux environment that isn't ready is an item of the attention
		// list, as a VM's is: the other kinds go on.
		kinds[config.EnvLinux] = engine.Kind{Env: d, Backend: "docker", Template: template}
	}
	vms := map[string]*vmpal.VMPal{}
	for _, k := range VMKinds {
		if !needs[k] {
			continue
		}
		vms[k] = newVM(k, settings, vcli, runners, book.Printf, handles)
		kinds[k] = engine.Kind{Env: vms[k], Backend: vmpal.Backend, Template: settings.Templates.Name(k)}
	}
	c := engine.Config{
		Targets:  targets,
		PoolSize: func(pool string) int { return poolSize(settings, pool) },
		Forge:    f, Kinds: kinds,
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
	svc := &service{started: front.started, machine: machine, eng: eng, l: l, book: book, att: att, keeper: keeper,
		runners: runners, settings: settings, served: served, d: d, f: f, configDir: o.ConfigDir, stateDir: o.StateDir,
		ident: ident, vcli: vcli, settlers: settlers, run: ctx}
	if !front.serving(svc) {
		return nil
	}
	// Every hour, the token's end, when GitHub tells of one.
	go watchToken(ctx, func(c context.Context) error { return f.API.Get(c, "/rate_limit", nil) }, github.TokenExpires, github.TokenFrom,
		att, time.Now, time.Hour)
	// Once a day, a newer runner: the next job uses it.
	go runners.loop(ctx, func(img string) {
		if img != "" {
			eng.SetTemplate(config.EnvLinux, img)
		}
	})
	err = eng.Run(ctx)
	// An env check under way has a clone of its own: it was cut short as
	// burner stopped, and is given the cleanup's time to delete it. What it
	// doesn't delete stays in the ledger.
	checked := make(chan struct{})
	go func() { svc.checks.Wait(); close(checked) }()
	select {
	case <-checked:
	case <-time.After(stop.Grace):
		// Cut short with the engine, it had the engine's time already.
		book.Printf("stopping: an env check's cleanup is still under way: what isn't done stays owed in the ledger")
	}
	return err
}

// Settlers settle with Docker, VMPal (v; nil where there is none) and
// GitHub, and with nothing else: an attempt of another backend or forge stays
// owed, and says why. They go by the attempt's own backend, whatever is
// served now: a repo or an environment taken out of the config is still
// settled.
func Settlers(d, v ledger.Instances, f *github.Forge) ledger.Settlers {
	return ledger.Settlers{
		Instances: func(b string) (ledger.Instances, error) {
			switch {
			case b == "docker":
				return d, nil
			case b == vmpal.Backend && v != nil:
				return v, nil
			}
			return nil, fmt.Errorf("no backend %q here", b)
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

// Kept says what burner down leaves on this machine as a cache, each with its
// size and the command that removes it: the runner image and the network
// rule's holder image in Docker, and the runner's files for VMs.
func Kept(ctx context.Context, stateDir string) []string {
	var out []string
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if p, err := tools.Find("docker"); err == nil {
		dockerCmd := func(args ...string) (string, error) {
			cmd := exec.CommandContext(ctx, p, args...)
			cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/local/bin:/opt/homebrew/bin", "HOME=" + os.Getenv("HOME")}
			b, err := cmd.Output()
			return strings.TrimSpace(string(b)), err
		}
		// The size on the disk, as docker image ls gives it: inspect's is
		// the size compressed, a quarter of it (seen on 2026-11-30).
		sizes := map[string]string{}
		if out, err := dockerCmd("image", "ls", "--no-trunc", "--format", "{{.ID}}\t{{.Size}}"); err == nil {
			for _, l := range strings.Split(out, "\n") {
				if id, size, ok := strings.Cut(l, "\t"); ok {
					sizes[id] = size
				}
			}
		}
		size := func(ref string) (string, bool) {
			id, err := dockerCmd("image", "inspect", "--format", "{{.Id}}", ref)
			s, ok := sizes[id]
			return s, err == nil && ok
		}
		if img := LastRunner(stateDir); img != "" {
			if n, ok := size(img); ok {
				out = append(out, fmt.Sprintf("the runner image, %s: docker image rm %s", n, img))
			}
		}
		if n, ok := size(docker.HolderImage()); ok {
			out = append(out, fmt.Sprintf("the network rule's holder image, %s: docker image rm %s", n, docker.HolderImage()))
		}
	}
	dir := RunnersDir(stateDir)
	var total int64
	files := 0
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if fi, err := e.Info(); err == nil && fi.Mode().IsRegular() {
				total += fi.Size()
				files++
			}
		}
	}
	if files > 0 {
		out = append(out, fmt.Sprintf("the runner's files for VMs, %s: rm -r -- %s", disk.Words(uint64(total)), shellQuote(dir)))
	}
	return out
}

// shellQuote is a path as one word of a command to paste into a shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ContainerOptions are the linux environment's settings: the room a job's
// container needs, and what it may use: from config.toml, or else burner's
// share of Docker's CPUs, which Docker is asked for only when a container is
// to be made.
func ContainerOptions(settings *config.Settings) docker.Options {
	o := docker.Options{MinFree: uint64(settings.Disk.MinFree(config.EnvLinux)) * disk.GB, Memory: settings.Container.Memory,
		Places: settings.Pools.Size(config.EnvLinux)}
	if c := settings.Container.CPUs; c != nil {
		o.CPUs = strconv.FormatFloat(*c, 'f', -1, 64)
	}
	return o
}
