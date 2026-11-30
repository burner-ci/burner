// Package vmpal is the macos and linux-vm environments: a job runs in a fresh
// clone of a template VM that VMPal keeps, and the clone is deleted when the
// job ends.
//
// An instance is one VM: the clone, named by its handle. burner acts only on
// the VM whose whole ID the ledger recorded, or, while that ID isn't known
// yet, on the one VM whose name is exactly the handle; it deletes by the
// whole ID and by nothing else, since VMPal's delete also takes a name or the
// start of an ID. The template is cloned, and nothing more: never started,
// never changed.
package vmpal

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/burner-ci/burner/internal/disk"
	"github.com/burner-ci/burner/internal/env"
	"github.com/burner-ci/burner/internal/proc"
)

// The kinds of VM, as the environments are named.
const (
	MacOS = "macos"
	Linux = "linux-vm"
)

// Backend is the environment's name in the ledger.
const Backend = "vmpal"

// RunnerDir is where the runner is copied in a clone, under the account's
// home: burner's own folder, whatever the template holds.
const RunnerDir = "burner-runner"

// MaxMacOS is how many macOS VMs a Mac runs at a time, paused ones included.
const MaxMacOS = 2

// Tarball is the runner release to copy into a clone: a file on this machine
// and the SHA-256 GitHub's release API gives for it.
type Tarball struct {
	Path, SHA256, Version string
}

// Options are the environment's settings.
type Options struct {
	// Kind is MacOS or Linux.
	Kind string
	// MinFree is the room a clone needs on the disk the template is on, in
	// bytes; 0 doesn't ask.
	MinFree uint64
	// Tarball is the runner to copy into each clone.
	Tarball func(ctx context.Context) (Tarball, error)
	// CLI runs vmpal; nil is the real one.
	CLI CLI
	// Free is the room left on a path's disk; nil is the real one.
	Free func(path string) (uint64, error)
	// StartTimeout bounds a clone's start, until it can run commands (10 m).
	StartTimeout time.Duration
	// StopGrace is how long the runner has to end its job and tell GitHub
	// when it is asked to stop, before its clone is deleted (10 s).
	StopGrace time.Duration
	// Logf takes what the environment measured.
	Logf func(format string, args ...any)
	// EndCommands ends the vmpal commands this machine still runs for a
	// clone, by its whole ID; nil is the real one.
	EndCommands func(id string)
	// Handles is where the clones' IDs are remembered by handle. Given to
	// several environments (a kind's, and the one the ledger settles with),
	// what one destroys the others forget; nil is this environment's own.
	Handles *Handles
}

// Handles remembers each clone's whole ID by its handle, as Create got it.
type Handles struct {
	mu  sync.Mutex
	ids map[string]string
}

func (h *Handles) get(handle string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.ids[handle]
}

func (h *Handles) put(handle, id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ids == nil {
		h.ids = map[string]string{}
	}
	h.ids[handle] = id
}

func (h *Handles) forget(handle string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.ids, handle)
}

// CLI runs the vmpal command. exit is its exit status when it ran; err is why
// it couldn't be run, or the context's error.
type CLI interface {
	Run(ctx context.Context, args []string, env []string, stdin io.Reader, stdout, stderr io.Writer) (exit int, err error)
}

// Command is the vmpal command at a path, run with a short, explicit
// environment.
type Command struct{ Path string }

func (c Command) Run(ctx context.Context, args []string, extraEnv []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	path := c.Path
	if path == "" {
		path = "vmpal"
	}
	cmd := exec.CommandContext(ctx, path, args...)
	for _, k := range []string{"PATH", "HOME", "USER", "TMPDIR"} {
		if v, ok := os.LookupEnv(k); ok {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	cmd.Env = append(cmd.Env, extraEnv...)
	cmd.Stdin = stdin
	cmd.Stdout, cmd.Stderr = stdout, stderr
	// TERM, not KILL: vmpal then stops the command in the VM too.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0, nil
	case ctx.Err() != nil:
		return -1, ctx.Err()
	case errors.As(err, &ee) && ee.ExitCode() >= 0:
		return ee.ExitCode(), nil
	}
	return -1, err
}

// VMPal is the environment for one kind.
type VMPal struct {
	o Options
}

var _ env.Environment = (*VMPal)(nil)

// New is a VMPal environment.
func New(o Options) *VMPal {
	if o.CLI == nil {
		o.CLI = Command{}
	}
	if o.Free == nil {
		o.Free = disk.Free
	}
	if o.StartTimeout <= 0 {
		o.StartTimeout = 10 * time.Minute
	}
	if o.StopGrace <= 0 {
		o.StopGrace = 10 * time.Second
	}
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
	if o.EndCommands == nil {
		o.EndCommands = endCommands
	}
	if o.Handles == nil {
		o.Handles = &Handles{}
	}
	return &VMPal{o: o}
}

// Kind is the environment's kind.
func (v *VMPal) Kind() string { return v.o.Kind }

func (v *VMPal) guest() string {
	if v.o.Kind == MacOS {
		return "macOS"
	}
	return "linux"
}

// Platform is the runner tarball's platform for a kind: osx-arm64,
// linux-arm64, linux-x64.
func Platform(kind string) string {
	arch := map[string]string{"arm64": "arm64", "amd64": "x64"}[runtime.GOARCH]
	if kind == MacOS {
		return "osx-arm64"
	}
	return "linux-" + arch
}

func (v *VMPal) Profile(template string) (env.Profile, error) {
	switch v.o.Kind {
	case MacOS:
		// A login shell: jobs get the PATH a user gets (Homebrew's).
		return env.Profile{OS: "macOS", Arch: "ARM64", Pool: MacOS, RunnerDir: RunnerDir, Shell: []string{"/bin/zsh", "-lc"}}, nil
	case Linux:
		arch := map[string]string{"arm64": "ARM64", "amd64": "X64"}[runtime.GOARCH]
		return env.Profile{OS: "Linux", Arch: arch, Pool: Linux, RunnerDir: RunnerDir, Shell: []string{"/bin/bash", "-lc"}}, nil
	}
	return env.Profile{}, fmt.Errorf("vmpal has no environment %q", v.o.Kind)
}

// A handle is burner's own: "burner-", the ledger's words for the kind, and a
// random part of ten characters. Nothing else is taken for one: while a
// clone's ID isn't known it is found, started and deleted by this name, and a
// name of any other shape could be a template's or a VM of the user's. It is
// never a whole ID, nor the start of one.
var (
	handleRE = regexp.MustCompile(`^burner-([a-z0-9]+-)+[a-z0-9]{10}$`)
	idRE     = regexp.MustCompile(`^[0-9A-F]{8}-[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{12}$`)
)

func validHandle(h string) bool { return len(h) <= 63 && handleRE.MatchString(h) }

// vm is one VM as vmpal list --json gives it.
type vm struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	State        string  `json:"state"`
	Guest        string  `json:"guest"`
	Location     string  `json:"location"`
	AgentControl bool    `json:"agentControl"`
	DiskUsedGB   float64 `json:"diskUsedGB"`
}

// off is a VM that takes none of the Mac's places for running VMs.
func (m vm) off() bool { return m.State == "stopped" || m.State == "suspended" }

// info is what vmpal info --json adds.
type info struct {
	vm
	Tools struct {
		Version   *string `json:"version"`
		Latest    *string `json:"latest"`
		Connected bool    `json:"connected"`
	} `json:"tools"`
	Problem  *string `json:"problem"`
	Settings struct {
		SharedFolders  []json.RawMessage `json:"sharedFolders"`
		ForwardedPorts []json.RawMessage `json:"forwardedPorts"`
		VsockForwards  []json.RawMessage `json:"vsockForwards"`
		LocalNetwork   string            `json:"localNetwork"`
		Clipboard      bool              `json:"clipboard"`
		DragAndDrop    bool              `json:"dragAndDrop"`
		NetworkMode    string            `json:"networkModeInEffect"`
	} `json:"settings"`
}

const maxAnswer = 4 << 20

type capped struct {
	b   bytes.Buffer
	max int
}

var errTooLong = errors.New("vmpal's answer is too long")

func (c *capped) Write(p []byte) (int, error) {
	if c.b.Len()+len(p) > c.max {
		return 0, errTooLong
	}
	return c.b.Write(p)
}

type tail struct {
	mu  sync.Mutex
	b   []byte
	max int
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = append(t.b[:0], t.b[len(t.b)-t.max:]...)
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.b)
}

// cliError is a vmpal command that failed: its exit status and what it said.
type cliError struct {
	args   []string
	exit   int
	stderr string
	err    error
}

func (e *cliError) Error() string {
	msg := printable(e.stderr)
	if len(msg) > 400 {
		msg = msg[:400]
	}
	what := "vmpal " + strings.Join(e.args[:min(1, len(e.args))], " ")
	if e.err != nil {
		return fmt.Sprintf("%s: %v: %s", what, e.err, msg)
	}
	return fmt.Sprintf("%s: exit %d: %s", what, e.exit, msg)
}

func (e *cliError) Unwrap() error { return e.err }

// run is a vmpal command whose answer is taken whole.
func (v *VMPal) run(ctx context.Context, args ...string) (string, error) {
	out := &capped{max: maxAnswer}
	errOut := &tail{max: 4096}
	exit, err := v.o.CLI.Run(ctx, args, nil, nil, out, errOut)
	if err != nil || exit != 0 {
		return "", &cliError{args: args, exit: exit, stderr: strings.TrimSpace(errOut.String()), err: err}
	}
	return strings.TrimSpace(out.b.String()), nil
}

// list is every VM VMPal has. burner reads the list to find its template and
// its clones by exact name or whole ID; it touches no other VM.
func (v *VMPal) list(ctx context.Context) ([]vm, error) {
	out, err := v.run(ctx, "list", "--json")
	if err != nil {
		return nil, err
	}
	var l struct {
		VMs []vm `json:"vms"`
	}
	if err := json.Unmarshal([]byte(out), &l); err != nil {
		return nil, fmt.Errorf("vmpal list: an answer burner can't read: %w", err)
	}
	return l.VMs, nil
}

func (v *VMPal) info(ctx context.Context, id string) (info, error) {
	var in info
	if !idRE.MatchString(id) {
		return in, fmt.Errorf("%q isn't a VM's whole ID", id)
	}
	out, err := v.run(ctx, "info", id, "--json")
	if err != nil {
		return in, err
	}
	if err := json.Unmarshal([]byte(out), &in); err != nil {
		return in, fmt.Errorf("vmpal info: an answer burner can't read: %w", err)
	}
	if in.ID != id {
		return in, fmt.Errorf("vmpal info: asked for %s, got %q", id, in.ID)
	}
	return in, nil
}

func named(vms []vm, name string) []vm {
	var out []vm
	for _, m := range vms {
		if m.Name == name {
			out = append(out, m)
		}
	}
	return out
}

// Ready says why template can't be cloned for a job now (section 9): it must
// exist, once, be of this kind and shut down, its VMPal Tools not behind
// VMPal's, and its disk must have room for a clone.
func (v *VMPal) Ready(ctx context.Context, template string) error {
	kind := v.o.Kind
	if template == "" {
		return &env.NotReady{Key: "template", Cause: "no " + kind + " template is named",
			Remedy: "name the VM to clone in config.toml: [templates] " + kind + ` = "…"`}
	}
	vms, err := v.list(ctx)
	if err != nil {
		return &env.NotReady{Key: "vmpal", Cause: "VMPal doesn't answer: " + err.Error(),
			Remedy: "open VMPal, and see that its vmpal command is installed (burner doctor says where it found it)"}
	}
	ts := named(vms, template)
	switch {
	case len(ts) == 0:
		return &env.NotReady{Key: "template", Cause: fmt.Sprintf("VMPal has no VM named %q, the %s template", template, kind),
			Remedy: "make it, or name the right VM in config.toml ([templates] " + kind + "); vmpal list lists them"}
	case len(ts) > 1:
		return &env.NotReady{Key: "template", Cause: fmt.Sprintf("%d VMs are named %q: burner clones the one of that name", len(ts), template),
			Remedy: "rename all but the template (vmpal set <ID> --name …)"}
	}
	t := ts[0]
	if !idRE.MatchString(t.ID) {
		return fmt.Errorf("VMPal gives the template %q the ID %q, which isn't one", template, t.ID)
	}
	if !strings.EqualFold(t.Guest, v.guest()) {
		return &env.NotReady{Key: "template", Cause: fmt.Sprintf("the VM %q runs %s, and the %s environment needs %s", template, t.Guest, kind, v.guest()),
			Remedy: "name a " + v.guest() + " VM in config.toml ([templates] " + kind + ")"}
	}
	if t.State != "stopped" {
		return &env.NotReady{Key: "template", Cause: fmt.Sprintf("the template %q is %s: VMPal clones a VM that is shut down", template, t.State),
			Remedy: "shut it down: vmpal stop " + template}
	}
	in, err := v.info(ctx, t.ID)
	if err != nil {
		return &env.NotReady{Key: "vmpal", Cause: "VMPal doesn't say how the template is: " + err.Error(), Remedy: "vmpal info " + template + " says more"}
	}
	if !in.AgentControl {
		return &env.NotReady{Key: "template", Cause: fmt.Sprintf("agent control is off in the template %q: burner runs the runner in a clone through it", template),
			Remedy: "vmpal set " + template + " --agent-control on"}
	}
	renew := fmt.Sprintf("start it, give them a minute to update, shut it down: vmpal start %[1]s --wait; vmpal info %[1]s (until it says so); vmpal stop %[1]s", template)
	switch {
	case in.Tools.Version == nil || *in.Tools.Version == "":
		return &env.NotReady{Key: "tools", Cause: fmt.Sprintf("the template %q has no VMPal Tools: burner runs the runner through them", template),
			Remedy: "start it and install them (vmpal reinstall-tools " + template + "), then shut it down"}
	case in.Tools.Latest != nil && behind(*in.Tools.Version, *in.Tools.Latest):
		// A clone would update them about 40 seconds after it starts, which
		// ends the running command, and the job with it (section 9).
		return &env.NotReady{Key: "tools", Cause: fmt.Sprintf("the VMPal Tools in the template %q (%s) are behind VMPal's (%s): a clone would update "+
			"them soon after it starts, which ends its job", template, *in.Tools.Version, *in.Tools.Latest), Remedy: renew}
	}
	if v.o.MinFree > 0 {
		free, err := v.o.Free(t.Location)
		if err != nil {
			return &env.NotReady{Key: "disk", Cause: err.Error(), Remedy: "see that the disk VMPal keeps its VMs on is there"}
		}
		if free < v.o.MinFree {
			return &env.NotReady{Key: "disk", Cause: fmt.Sprintf("the disk the %s clones go on (%s) has %s left, and a clone needs %s",
				kind, t.Location, disk.Words(free), disk.Words(v.o.MinFree)),
				Remedy: "free some room on it (or lower disk." + kind + " in config.toml); its jobs wait meanwhile"}
		}
	}
	if v.o.Tarball != nil {
		// The file itself, not only its name: a clone isn't made and started
		// for a runner that is gone from the disk, or isn't GitHub's.
		tb, err := v.o.Tarball(ctx)
		if err == nil {
			var sum string
			if sum, err = fileSum(tb.Path); err == nil && sum != tb.SHA256 {
				err = fmt.Errorf("the file %s has SHA-256 %s, not GitHub's %s", tb.Path, sum, tb.SHA256)
			}
		}
		if err != nil {
			return &env.NotReady{Key: "runner", Cause: "the runner to copy into a " + kind + " clone can't be had: " + err.Error(),
				Remedy: "burner fetches it again within the hour, or when it starts (burner up); burner doctor checks GitHub"}
		}
	}
	// Last: the one reason that isn't the template's, and passes by itself.
	if kind == MacOS {
		if n := macOSRunning(vms, ""); n >= MaxMacOS {
			return fmt.Errorf("%w: this Mac runs %d macOS VMs already, as many as macOS allows", env.ErrNoRoom, n)
		}
	}
	return nil
}

// behind says whether a Tools version is older than VMPal's own: compared as
// numbers, part by part; versions that don't read as numbers are behind when
// they differ.
func behind(have, latest string) bool {
	h, l := strings.Split(have, "."), strings.Split(latest, ".")
	for i := 0; i < max(len(h), len(l)); i++ {
		var a, b int
		var ea, eb error
		if i < len(h) {
			a, ea = strconv.Atoi(h[i])
		}
		if i < len(l) {
			b, eb = strconv.Atoi(l[i])
		}
		if ea != nil || eb != nil {
			return have != latest
		}
		if a != b {
			return a < b
		}
	}
	return false
}

// macOSRunning counts the macOS VMs that take one of the Mac's two places,
// but the one with ID except.
func macOSRunning(vms []vm, except string) int {
	n := 0
	for _, m := range vms {
		if strings.EqualFold(m.Guest, "macOS") && !m.off() && m.ID != except {
			n++
		}
	}
	return n
}

// Create clones the template under handle and returns the clone's whole ID,
// at once: the clone is made in a moment, and the ledger has its ID before
// the long part, its start.
func (v *VMPal) Create(ctx context.Context, template, handle string) (string, error) {
	if !validHandle(handle) {
		return "", fmt.Errorf("invalid handle %q", handle)
	}
	vms, err := v.list(ctx)
	if err != nil {
		return "", fmt.Errorf("%w: %w", env.ErrNothingMade, err)
	}
	if len(named(vms, handle)) > 0 {
		// Not ours, and nothing of ours was made: said so, or the ledger
		// would settle the attempt by its handle, which is that VM's name.
		return "", fmt.Errorf("%w: a VM named %s exists already, which burner didn't make", env.ErrNothingMade, handle)
	}
	ts := named(vms, template)
	if len(ts) != 1 || !idRE.MatchString(ts[0].ID) {
		return "", fmt.Errorf("%w: VMPal has %d VMs named %q", env.ErrNothingMade, len(ts), template)
	}
	// By the template's whole ID: a name can also be the start of another
	// VM's ID.
	out, err := v.run(ctx, "clone", ts[0].ID, "--name", handle, "--json")
	if err != nil {
		// Asked, and what became of it isn't known: a clone that failed, or
		// one VMPal still makes after its answer was lost. A list that shows
		// none now says nothing of a moment later, so nothing is claimed:
		// the ledger asks for the handle until a create could no longer be
		// under way.
		return "", err
	}
	var made vm
	if jerr := json.Unmarshal([]byte(out), &made); jerr != nil || !idRE.MatchString(made.ID) || made.Name != handle {
		return "", fmt.Errorf("vmpal clone: an answer burner can't read (the clone is found by its name, %s)", handle)
	}
	if made.ID == ts[0].ID {
		return "", fmt.Errorf("vmpal clone answered with the template's own ID")
	}
	v.o.Handles.put(handle, made.ID)
	return made.ID, nil
}

// Answers says whether VMPal answers its command: it is asked for its list,
// and nothing is done with it.
func (v *VMPal) Answers(ctx context.Context) error {
	_, err := v.list(ctx)
	return err
}

// Find says whether a VM is named exactly handle.
func (v *VMPal) Find(ctx context.Context, handle string) (bool, error) {
	if !validHandle(handle) {
		return false, fmt.Errorf("invalid handle %q", handle)
	}
	vms, err := v.list(ctx)
	if err != nil {
		return false, err
	}
	return len(named(vms, handle)) > 0, nil
}

// id is the clone's whole ID: the one Create got, else the ID of the one VM
// named exactly handle.
func (v *VMPal) id(ctx context.Context, handle string) (string, error) {
	if !validHandle(handle) {
		return "", fmt.Errorf("invalid handle %q", handle)
	}
	if id := v.o.Handles.get(handle); id != "" {
		return id, nil
	}
	vms, err := v.list(ctx)
	if err != nil {
		return "", err
	}
	ms := named(vms, handle)
	if len(ms) != 1 || !idRE.MatchString(ms[0].ID) {
		return "", fmt.Errorf("VMPal has %d VMs named %s", len(ms), handle)
	}
	return ms[0].ID, nil
}

// twoMacOS is VMPal's own word for a start refused because the Mac's two
// places for macOS VMs are taken.
const twoMacOS = "Two macOS VMs are running already"

// Start starts the clone and copies the runner in. Nothing of this Mac's is
// left in the clone first: shared folders, forwarded ports, the clipboard,
// the local VMs network. A start refused because two macOS VMs run already is
// env.ErrNoRoom.
func (v *VMPal) Start(ctx context.Context, handle string) error {
	id, err := v.id(ctx, handle)
	if err != nil {
		return err
	}
	began := time.Now()
	if err := v.isolate(ctx, id); err != nil {
		return fmt.Errorf("taking this Mac's things out of the clone's settings: %w", err)
	}
	if _, err := v.run(ctx, "start", id, "--wait", "--background", "--timeout", fmt.Sprintf("%ds", int(v.o.StartTimeout/time.Second))); err != nil {
		var ce *cliError
		if v.o.Kind == MacOS && errors.As(err, &ce) {
			if strings.Contains(ce.stderr, twoMacOS) {
				return fmt.Errorf("%w: this Mac runs two macOS VMs already", env.ErrNoRoom)
			}
			// Other apps' VMs count too, and VMPal doesn't list them: asked
			// of the list, for what it does show.
			if vms, lerr := v.list(context.WithoutCancel(ctx)); lerr == nil && macOSRunning(vms, id) >= MaxMacOS {
				return fmt.Errorf("%w: this Mac runs two macOS VMs already", env.ErrNoRoom)
			}
		}
		return fmt.Errorf("starting the clone: %w", err)
	}
	started := time.Now()
	if v.o.Kind == MacOS {
		// The screen saver's setting is kept per machine, by its hardware
		// ID, and a clone has another than its template: what the template
		// was given doesn't hold in a clone, where the screen saver would
		// start after its default, and lock the screen under a long job
		// (seen on 2026-11-30, by the checks run in a clone). So it is set in
		// each clone: burner's own, not the template.
		var out bytes.Buffer
		if code, err := v.Exec(ctx, handle, env.Command{Args: []string{"/usr/bin/defaults", "-currentHost", "write",
			"com.apple.screensaver", "idleTime", "-int", "0"}}, &out); err != nil || code != 0 {
			v.o.Logf("%s: the screen saver couldn't be turned off in the clone (exit %d, %v): a long job may find the screen locked",
				handle, code, err)
		}
	}
	if v.o.Tarball == nil {
		return nil
	}
	tb, err := v.o.Tarball(ctx)
	if err != nil {
		return fmt.Errorf("the runner to copy in: %w", err)
	}
	// The file is checked again here: it was when it was downloaded, and it
	// sat on the disk since.
	if sum, err := fileSum(tb.Path); err != nil {
		return fmt.Errorf("the runner to copy in: %w", err)
	} else if sum != tb.SHA256 {
		return fmt.Errorf("the runner's file %s has SHA-256 %s, not GitHub's %s: not copied", tb.Path, sum, tb.SHA256)
	}
	const file = "burner-runner.tgz"
	if _, err := v.run(ctx, "cp", "--timeout", "10m", tb.Path, id+":"+file); err != nil {
		return fmt.Errorf("copying the runner into the clone: %w", err)
	}
	copied := time.Now()
	// Checked again in the clone, against the same digest, then unpacked
	// into burner's own folder.
	var out bytes.Buffer
	code, err := v.Exec(ctx, handle, env.Command{Args: []string{"/bin/sh", "-c", unpackScript, "burner-unpack", file, tb.SHA256, RunnerDir}}, &out)
	if err != nil || code != 0 {
		return fmt.Errorf("checking and unpacking the runner in the clone: exit %d, %v: %s", code, err, printable(lastBytes(out.String(), 400)))
	}
	v.o.Logf("%s: the clone started in %s; runner %s copied in %s, checked and unpacked in %s",
		handle, started.Sub(began).Round(100*time.Millisecond), tb.Version, copied.Sub(started).Round(100*time.Millisecond),
		time.Since(copied).Round(100*time.Millisecond))
	return nil
}

// unpackScript checks the copied tarball against the digest and unpacks it.
// $1 the file, $2 the SHA-256, $3 the folder.
const unpackScript = `set -eu
if command -v sha256sum >/dev/null 2>&1; then got=$(sha256sum "$1"); else got=$(shasum -a 256 "$1"); fi
got=${got%% *}
[ "$got" = "$2" ] || { echo "the runner copied in has SHA-256 $got, not $2" >&2; exit 90; }
[ ! -e "$3" ] || { echo "$3 exists already in the clone" >&2; exit 91; }
mkdir "$3"
tar xzf "$1" -C "$3"
rm -f "$1"
[ -x "$3/run.sh" ]
`

// isolate takes this Mac's things out of a clone's settings before it
// starts, as vmpal run --isolated does: whatever the template has. The clone
// is burner's; the template isn't touched.
func (v *VMPal) isolate(ctx context.Context, id string) error {
	in, err := v.info(ctx, id)
	if err != nil {
		return err
	}
	args := []string{"set", id, "--local-network", "off", "--clipboard", "off", "--drag-and-drop", "off", "--microphone", "off"}
	for _, raw := range in.Settings.SharedFolders {
		var f struct {
			Path string `json:"path"`
			Name string `json:"name"`
		}
		if json.Unmarshal(raw, &f) != nil || (f.Path == "" && f.Name == "") {
			return errors.New("the clone has a shared folder burner can't read the name of")
		}
		args = append(args, "--unshare", cmp(f.Name, f.Path))
	}
	for _, raw := range in.Settings.ForwardedPorts {
		var p struct {
			HostPort int `json:"hostPort"`
		}
		if json.Unmarshal(raw, &p) != nil || p.HostPort == 0 {
			return errors.New("the clone has a forwarded port burner can't read")
		}
		args = append(args, "--unforward", fmt.Sprint(p.HostPort))
	}
	for _, raw := range in.Settings.VsockForwards {
		var p struct {
			Port int `json:"port"`
		}
		if json.Unmarshal(raw, &p) != nil || p.Port == 0 {
			return errors.New("the clone has a vsock forward burner can't read")
		}
		args = append(args, "--vsock-unforward", fmt.Sprint(p.Port))
	}
	_, err = v.run(ctx, args...)
	return err
}

func cmp(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func fileSum(path string) (string, error) {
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

var envNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// maxStdin bounds a command's standard input: it travels as one answer.
const maxStdin = 1 << 20

// Exec runs a command in the clone, as the account VMPal runs commands as,
// its output streamed to out.
//
// VMPal's exec gives a command no standard input. What c.Stdin holds is put
// into a file in the clone first, by a call whose arguments VMPal reads from
// its own standard input (vmpal tool … -), so it is on no command line and in
// no environment on this Mac; the command then reads that file as its
// standard input, already removed from the clone's disk.
//
// A cancelled Exec ends the vmpal command, which ends the command in the VM
// at once; the runner, started apart, is then interrupted by its guard
// (superviseScript), and given StopGrace to end.
//
// vmpal exits with the command's own status, and with 125 when it couldn't
// run it or lost it (VMPal Tools updating under it): that is ErrNoExitCode. A
// command that itself exits 125 reads the same.
func (v *VMPal) Exec(ctx context.Context, handle string, c env.Command, out io.Writer) (int, error) {
	if len(c.Args) == 0 {
		return -1, errors.New("no command")
	}
	id, err := v.id(ctx, handle)
	if err != nil {
		return -1, fmt.Errorf("%w: %w", env.ErrNoExitCode, err)
	}
	args := []string{"exec", id, "--timeout", "24h"}
	switch c.User {
	case "":
	case "root":
		args = append(args, "--admin")
	default:
		return -1, fmt.Errorf("a command in a VM runs as its account or as root, not as %q", c.User)
	}
	if c.Dir != "" {
		args = append(args, "--cwd", c.Dir)
	}
	var extra []string
	keys := make([]string, 0, len(c.Env))
	for k := range c.Env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if !envNameRE.MatchString(k) || slices.Contains([]string{"PATH", "HOME", "USER", "TMPDIR"}, k) {
			return -1, fmt.Errorf("the environment name %q can't be given to a command", k)
		}
		// By its name: the value is in vmpal's environment, not its arguments.
		args = append(args, "--env", k)
		extra = append(extra, k+"="+c.Env[k])
	}
	args = append(args, "--")
	in := "-"
	if c.Stdin != nil {
		data, err := io.ReadAll(io.LimitReader(c.Stdin, maxStdin+1))
		if err != nil {
			return -1, err
		}
		if len(data) > maxStdin {
			return -1, errors.New("the command's standard input is too long for a VM")
		}
		b := make([]byte, 8)
		rand.Read(b)
		in = ".burner-in-" + hex.EncodeToString(b)
		if err := v.put(ctx, id, in, data); err != nil {
			return -1, fmt.Errorf("%w: giving the command its input: %w", env.ErrNoExitCode, err)
		}
	}
	rb := make([]byte, 6)
	rand.Read(rb)
	args = append(args, "/bin/sh", "-c", superviseScript, "burner-exec", runFiles+"-"+hex.EncodeToString(rb), in, RunnerDir)
	args = append(args, c.Args...)
	errTail := &tail{max: 4096}
	w := &lockedWriter{w: out}
	stopped := make(chan struct{})
	finished := make(chan struct{})
	runCtx, cancelRun := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelRun()
	go func() {
		defer close(stopped)
		select {
		case <-ctx.Done():
			cancelRun()
		case <-finished:
		}
	}()
	exit, runErr := v.o.CLI.Run(runCtx, args, extra, nil, w, io.MultiWriter(w, errTail))
	close(finished)
	<-stopped
	switch {
	case ctx.Err() != nil:
		// Ended: VMPal has killed the command in the VM, where the guard now
		// interrupts the runner, which is given StopGrace to end its job
		// and tell GitHub.
		v.waitStopped(context.WithoutCancel(ctx), id)
		return -1, ctx.Err()
	case runErr != nil:
		return -1, fmt.Errorf("%w: vmpal exec: %v: %s", env.ErrNoExitCode, runErr, printable(errTail.String()))
	case exit == 125:
		return -1, fmt.Errorf("%w: VMPal couldn't run the command, or lost it: %s", env.ErrNoExitCode, printable(lastBytes(errTail.String(), 300)))
	case exit == 124:
		return -1, fmt.Errorf("%w: the command ran past VMPal's 24 hours", env.ErrNoExitCode)
	}
	return exit, nil
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// put writes data to a file only the account can read, in the clone's home.
// The data goes to vmpal on its standard input, inside the tool call's
// arguments: never on a command line, never in an environment on this Mac.
func (v *VMPal) put(ctx context.Context, id, file string, data []byte) error {
	call, err := json.Marshal(map[string]any{
		"vm": id, "command": "/bin/sh",
		"args": []string{"-c", `umask 077; printf %s "$BURNER_IN" > "$HOME/$1"`, "burner-put", file},
		"env":  map[string]string{"BURNER_IN": string(data)},
		// The longest VMPal's tool call waits for a command: the write takes
		// a moment.
		"waitSeconds": 30,
	})
	if err != nil {
		return err
	}
	out := &capped{max: 1 << 16}
	exit, err := v.o.CLI.Run(ctx, []string{"tool", "vmpal_exec", "-"}, nil, bytes.NewReader(call), out, io.Discard)
	if err != nil {
		return err
	}
	var res struct {
		IsError  bool   `json:"isError"`
		State    string `json:"state"`
		ExitCode *int   `json:"exitCode"`
	}
	if exit != 0 || json.Unmarshal(bytes.TrimSpace(out.b.Bytes()), &res) != nil || res.IsError || res.State != "completed" ||
		res.ExitCode == nil || *res.ExitCode != 0 {
		// Nothing of VMPal's answer goes into the error: it may repeat what
		// it was given, whole or in part.
		return fmt.Errorf("VMPal didn't write it (vmpal exit %d, an error of VMPal's: %v, state %q)", exit, res.IsError, res.State)
	}
	return nil
}

// runFiles is the start of the names, in a clone's home, of what a command
// burner runs there keeps: its output (".out"), its exit code (".code"), its
// process group (".pid"), and the note that it was interrupted (".sent").
// Each command has its own, under a random name: the guard of a command that
// ended must never take the next command's for its own (it did, on
// 2026-11-30: the first command's guard woke after the second had begun, and
// interrupted it).
const runFiles = ".burner-run"

// superviseScript runs a command in a clone so that burner can end it the
// way a runner must be ended: interrupted, as by Ctrl-C, so that it cancels
// its job and tells GitHub. A runner whose VM just goes can't, and GitHub
// then fails its job only ten minutes later, holding its registration until
// then (seen on 2026-11-30).
//
// What VMPal gives to do that with, as seen on that day: ending the vmpal
// command on this Mac kills the command's processes in the VM, at once, with
// no signal they could act on; and a macOS VM takes no second command while
// one runs ("Two CLI commands are already running in this VM": by exec, by
// tool call and by a copy alike, 60 tries of 60), where a Linux VM takes two.
// But VMPal's kill reaches only the command's own session on Linux, and its
// own process group on macOS. So the command is started apart: in a session
// of its own (setsid) where there is one, else in a process group of its own
// (the shell's job control). A guard, started apart the same way, waits for
// this script's shell to go: when it goes before the command has ended,
// which is VMPal ending it, the guard interrupts every process of the
// command's group at once: the runner's listener, its worker and the job's
// own processes, as a container's stop does (section 6). The listener alone,
// interrupted, waits for the job's processes to end before it tells GitHub,
// which took longer than StopGrace on a real job. This script only passes on
// the command's output and, at its end, its exit code.
//
// $1 the start of the files' names, $2 a file to read as standard input (-
// for none), $3 the runner's folder (not used by this script: it is the
// command's place among the arguments, as stopScript's), then the command.
const superviseScript = `p=$HOME/$1; in=$2; shift 3
: > "$p.out" || exit 125
if [ "$in" = - ]; then in=/dev/null; else in=$HOME/$in; fi
# The command's shell leads its process group: its ID is the group's.
run='in=$1; p=$2; shift 2; echo $$ > "$p.pid.tmp" && mv "$p.pid.tmp" "$p.pid"
exec 0<"$in" || { echo 125 > "$p.code"; exit; }; [ "$in" = /dev/null ] || rm -f "$in"
"$@" >>"$p.out" 2>&1; echo $? > "$p.code.tmp"; mv "$p.code.tmp" "$p.code"'
# The guard waits for this script's shell ($1) to go. If the command hasn't
# ended by then, it interrupts the command's group, once (the folder .sent is
# made by one of the guard and stopScript, never both), and only a group
# whose leader is still this command's shell: its words hold these files'
# name, which no other process has.
guard='w=$1; p=$2; while kill -0 "$w" 2>/dev/null; do sleep 1; done
n=0; while [ ! -e "$p.pid" ] && [ ! -e "$p.code" ] && [ "$n" -lt 100 ]; do sleep 0.1; n=$((n+1)); done
[ -e "$p.code" ] && exit 0
g=$(cat "$p.pid" 2>/dev/null); case $g in ""|*[!0-9]*) exit 0 ;; esac
ps -o command= -p "$g" 2>/dev/null | grep -qF "$p" || exit 0
mkdir "$p.sent" 2>/dev/null && kill -s INT -- "-$g"'
if setsid -f /bin/sh -c : >/dev/null 2>&1; then
  # -f: setsid forks by itself. Started with &, the shell would have the
  # command ignore the very interrupt it is to get.
  setsid -f /bin/sh -c "$run" burner-run "$in" "$p" "$@" </dev/null >/dev/null 2>&1
  setsid -f /bin/sh -c "$guard" burner-guard $$ "$p" </dev/null >/dev/null 2>&1
elif [ -n "${BASH_VERSION:-}" ]; then
  ( set -m; /bin/sh -c "$run" burner-run "$in" "$p" "$@" </dev/null >/dev/null 2>&1 & )
  ( set -m; /bin/sh -c "$guard" burner-guard $$ "$p" </dev/null >/dev/null 2>&1 & )
else
  echo "burner: this VM has neither setsid -f nor a shell with job control: a command can't be started apart" >&2
  exit 125
fi
# The command's output is passed on as it grows, from where the last pass
# ended to the file's size at this one: nothing twice, nothing lost.
off=0
emit() {
  size=$(($(wc -c < "$p.out")))
  [ "$size" -gt "$off" ] || return 0
  tail -c "+$((off + 1))" "$p.out" | head -c "$((size - off))"
  off=$size
}
# Until the command has ended: its exit code is there. One that went without
# leaving a code (killed), or never began, isn't waited for.
n=0
while [ ! -e "$p.code" ]; do
  emit
  n=$((n+1))
  if [ -e "$p.pid" ]; then kill -0 "$(cat "$p.pid")" 2>/dev/null || { sleep 0.5; break; }
  elif [ "$n" -ge 100 ]; then break; fi
  if [ "$n" -lt 50 ]; then sleep 0.1; else sleep 0.5; fi
done
emit
rc=$(cat "$p.code" 2>/dev/null)
case $rc in ''|*[!0-9]*) rc=125 ;; esac
exit "$rc"
`

// stopScript says whether the runner's listener still runs in a clone, and
// interrupts the command's processes if nothing has yet (a guard that
// didn't). Exit 0: no listener runs; 3: one does. $1 the start of the files'
// names, $2 the runner's folder.
const stopScript = `listener=$HOME/$2/bin/Runner.Listener
pgrep -f "$listener" >/dev/null 2>&1 || exit 0
for f in "$HOME/$1"-*.pid; do
  p=${f%.pid}
  [ -e "$f" ] && [ ! -e "$p.code" ] || continue
  g=$(cat "$f" 2>/dev/null); case $g in ""|*[!0-9]*) continue ;; esac
  ps -o command= -p "$g" 2>/dev/null | grep -qF "$p" || continue
  mkdir "$p.sent" 2>/dev/null && kill -s INT -- "-$g"
done
exit 3
`

// waitStopped waits, StopGrace at most, until no runner's listener runs in a
// clone whose command was ended: the guard interrupts it then, and it ends
// its job, tells GitHub and exits. Whether one runs is asked by a command,
// which the VM takes now that it runs none; while it still refuses one, a
// command of burner's still runs there. A clone that doesn't answer is left
// to what comes next.
func (v *VMPal) waitStopped(ctx context.Context, id string) {
	deadline := time.Now().Add(v.o.StopGrace)
	for ctx.Err() == nil {
		errOut := &tail{max: 1024}
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		exit, err := v.o.CLI.Run(cctx, []string{"exec", id, "--timeout", "15s", "--", "/bin/sh", "-c", stopScript, "burner-stop",
			runFiles, RunnerDir}, nil, nil, io.Discard, errOut)
		cancel()
		// Only "none runs" ends the wait early. A command the VM refuses
		// (its one command still runs) or can't run just now says nothing
		// of the runner: asked again, until StopGrace has passed.
		if err == nil && exit == 0 {
			return
		}
		if !time.Now().Before(deadline) {
			if exit == 3 {
				v.o.Logf("the runner in the clone %s still ran %s after it was asked to stop", id, v.o.StopGrace)
			} else {
				v.o.Logf("the clone %s didn't say within %s whether its runner had stopped (vmpal exec: exit %d, %v: %s)",
					id, v.o.StopGrace, exit, err, printable(lastBytes(errOut.String(), 200)))
			}
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}

// endCommands ends the vmpal commands this Mac still runs for a clone: those
// of a burner that was killed, which nobody holds any more. VMPal then ends
// the command in the VM, and the guard interrupts the runner. A command is
// one whose program is named vmpal, whose first word is exec and whose
// second is the clone's whole ID; it is looked at twice, and must be the
// same process both times (its start, and its words), before it is signalled:
// a process ID may have passed to another process since the list was made.
func endCommands(id string) {
	if !idRE.MatchString(id) {
		return
	}
	out, err := exec.Command("/bin/ps", "-axo", "pid=,command=").Output()
	if err != nil {
		return
	}
	for _, l := range strings.Split(string(out), "\n") {
		pid, ok := execOf(l, id)
		if !ok || pid == os.Getpid() {
			continue
		}
		before, exists, err := proc.Start(pid)
		if err != nil || !exists {
			continue
		}
		again, err := exec.Command("/bin/ps", "-o", "pid=,command=", "-p", strconv.Itoa(pid)).Output()
		if err != nil {
			continue
		}
		if p, ok := execOf(strings.TrimSpace(string(again)), id); !ok || p != pid {
			continue
		}
		if after, exists, err := proc.Start(pid); err != nil || !exists || after != before {
			continue
		}
		syscall.Kill(pid, syscall.SIGTERM)
	}
}

// execOf reads one line of ps (a process ID, then the command's words) and
// says whether it is a vmpal exec for the VM with that whole ID.
func execOf(line, id string) (pid int, ok bool) {
	f := strings.Fields(line)
	if len(f) < 4 || filepath.Base(f[1]) != "vmpal" || f[2] != "exec" || f[3] != id {
		return 0, false
	}
	pid, err := strconv.Atoi(f[0])
	if err != nil || pid <= 1 {
		return 0, false
	}
	return pid, true
}

// Destroy deletes the clone, for good, by its whole ID. instanceID is the ID
// the ledger recorded; while the ledger has none (the clone's answer was
// lost), the one VM named exactly handle is the clone. A clone that is gone
// already is forgotten. A VM with that ID under another name, or two VMs of
// that name, are left alone, and said.
func (v *VMPal) Destroy(ctx context.Context, handle, instanceID string) error {
	if !validHandle(handle) {
		return fmt.Errorf("invalid handle %q", handle)
	}
	if instanceID != "" && !idRE.MatchString(instanceID) {
		return fmt.Errorf("the ledger's ID for %s, %q, isn't a VM's whole ID: nothing is deleted by it", handle, instanceID)
	}
	vms, err := v.list(ctx)
	if err != nil {
		return err
	}
	var target *vm
	if instanceID != "" {
		for i := range vms {
			if vms[i].ID == instanceID {
				target = &vms[i]
			}
		}
		if target != nil && target.Name != handle {
			return fmt.Errorf("the VM %s is named %q now, not %s: left alone", instanceID, target.Name, handle)
		}
	} else {
		ms := named(vms, handle)
		if len(ms) > 1 {
			return fmt.Errorf("%d VMs are named %s: left alone", len(ms), handle)
		}
		if len(ms) == 1 {
			if !idRE.MatchString(ms[0].ID) {
				return fmt.Errorf("VMPal gives %s the ID %q, which isn't one: left alone", handle, ms[0].ID)
			}
			target = &ms[0]
		}
	}
	if target == nil {
		v.forget(handle)
		return nil // gone already
	}
	if !target.off() {
		// A runner still running (the burner that started it was killed) is
		// interrupted first, and given StopGrace, so it tells GitHub its
		// job ended.
		v.o.EndCommands(target.ID)
		v.waitStopped(ctx, target.ID)
	}
	_, derr := v.run(ctx, "delete", target.ID, "--force", "--permanently")
	// Whatever delete said, gone is what the list says.
	after, lerr := v.list(context.WithoutCancel(ctx))
	if lerr != nil {
		return errors.Join(derr, lerr)
	}
	for _, m := range after {
		if m.ID == target.ID {
			if derr == nil {
				derr = errors.New("VMPal still lists it")
			}
			return fmt.Errorf("deleting the clone %s (%s): %w", handle, target.ID, derr)
		}
	}
	v.forget(handle)
	return nil
}

func (v *VMPal) forget(handle string) { v.o.Handles.forget(handle) }

// printable keeps what a VM or a job said from carrying control sequences
// into an error that reaches a log or a terminal.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
}

func lastBytes(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}
