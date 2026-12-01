package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/burner-ci/burner/internal/api"
	"github.com/burner-ci/burner/internal/config"
	"github.com/burner-ci/burner/internal/engine"
	"github.com/burner-ci/burner/internal/fsys"
	"github.com/burner-ci/burner/internal/ledger"
	"github.com/burner-ci/burner/internal/service"
)

// fakeBurner is a burner answering on the API, as a test sets it.
type fakeBurner struct {
	running
	mu     sync.Mutex
	st     api.Status
	busy   bool // a job under way: an idle stop is refused
	stops  []string
	stop   func() // ends it, as a burner that stops does
	starts int
}

func (f *fakeBurner) Status() api.Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.st
}

func (f *fakeBurner) Stop(mode string) error {
	f.mu.Lock()
	f.stops = append(f.stops, mode)
	busy := f.busy
	f.mu.Unlock()
	if mode == api.StopIdle && busy {
		return fmt.Errorf("%w: octo/demo (burner-linux-abc)", engine.ErrBusy)
	}
	go f.stop()
	return nil
}

// fakeManager is the system's service manager: Install starts a burner.
type fakeManager struct {
	file      string
	installed []string
	removed   int
	state     service.State
	start     func() // what the system starts
}

func (m *fakeManager) Name() string  { return "launchd" }
func (m *fakeManager) Label() string { return "io.github.burner-ci.burner" }
func (m *fakeManager) File() string  { return m.file }
func (m *fakeManager) Notes() string { return "a LaunchAgent" }
func (m *fakeManager) Render(s service.Spec) []byte {
	return []byte("plist for " + s.Binary)
}
func (m *fakeManager) State(context.Context) (service.State, error) { return m.state, nil }
func (m *fakeManager) Install(_ context.Context, content []byte) error {
	m.installed = append(m.installed, string(content))
	os.WriteFile(m.file, content, 0o644)
	m.state = service.State{Installed: true, Loaded: true, Running: true, PID: 4242, Detail: "launchd: running"}
	if m.start != nil {
		m.start()
	}
	return nil
}
func (m *fakeManager) Remove(context.Context) error {
	m.removed++
	os.Remove(m.file)
	m.state = service.State{Detail: "not loaded"}
	return nil
}

type hostRig struct {
	t      *testing.T
	dir    string
	d      Deps
	out    *bytes.Buffer
	errOut *bytes.Buffer
	m      *fakeManager
	b      *fakeBurner
	cancel context.CancelFunc
	done   chan struct{}
	ledger []ledger.Attempt
	proc   *exec.Cmd
}

const thisSum, otherSum, cfgSum = "sum-of-this", "sum-of-another", "cfg-now"

func newHostRig(t *testing.T) *hostRig {
	dir, _ := os.MkdirTemp("/tmp", "bup")
	t.Cleanup(func() { os.RemoveAll(dir) })
	var out, errOut bytes.Buffer
	r := &hostRig{t: t, dir: dir, out: &out, errOut: &errOut}
	r.m = &fakeManager{file: filepath.Join(dir, "agent.plist"), state: service.State{Detail: "not loaded"}}
	r.d = Deps{Stdout: &out, Stderr: &errOut, Version: "v2", Service: Service{
		Client:  api.Dial(dir),
		LogFile: filepath.Join(dir, "burner.log"),
		Ledger:  func() ([]ledger.Attempt, []ledger.Entry, error) { return r.ledger, nil, nil },
		Doctor:  func(context.Context) []api.Check { return []api.Check{{Name: "docker", OK: true, Detail: "found"}} },
	}, Host: Host{
		Manager:    r.m,
		Spec:       func() (service.Spec, error) { return service.Spec{Binary: "/opt/burner/bin/burner"}, nil },
		Self:       func() string { return thisSum },
		ConfigSum:  func() string { return cfgSum },
		Ready:      func(context.Context) error { return nil },
		ErrFile:    filepath.Join(dir, "service.err"),
		Poll:       5 * time.Millisecond,
		AnswerWait: 50 * time.Millisecond,
	}}
	return r
}

// alive is a process that runs until the fake burner stops: up and down wait
// for it.
func (r *hostRig) alive() int {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		r.t.Fatal(err)
	}
	r.proc = cmd
	go cmd.Wait()
	r.t.Cleanup(func() { cmd.Process.Kill() })
	return cmd.Process.Pid
}

// burner starts answering: st as given.
func (r *hostRig) serve(st api.Status) {
	r.t.Helper()
	st.Format = api.Format
	ln, err := api.Listen(r.dir)
	if err != nil {
		r.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	r.b = &fakeBurner{st: st}
	proc := r.proc
	r.b.stop = func() {
		time.Sleep(50 * time.Millisecond) // a stop takes a moment
		cancel()
		<-done
		if proc != nil && proc.Process.Pid == st.PID {
			proc.Process.Kill()
		}
	}
	r.cancel, r.done = cancel, done
	go func() { api.Serve(ctx, ln, r.b); close(done) }()
	r.t.Cleanup(cancel)
}

func (r *hostRig) run(args ...string) int {
	r.out.Reset()
	r.errOut.Reset()
	return Run(context.Background(), args, r.d)
}

func running0(service string, sum string) api.Status {
	return api.Status{PID: 999999, Service: service, BinarySum: sum, ConfigSum: cfgSum, Version: "v1",
		Binary: "/opt/burner/bin/burner", Started: time.Now(), Machine: "m1"}
}

func TestUpInstalls(t *testing.T) {
	r := newHostRig(t)
	r.m.start = func() { r.serve(running0("launchd", thisSum)) }
	if code := r.run("up"); code != 0 {
		t.Fatalf("%d %s%s", code, r.out, r.errOut)
	}
	if len(r.m.installed) != 1 || r.m.installed[0] != "plist for /opt/burner/bin/burner" {
		t.Fatal(r.m.installed)
	}
	if !strings.Contains(r.out.String(), "burner is up: process 999999, as a LaunchAgent") {
		t.Fatal(r.out)
	}
}

func TestUpNotReady(t *testing.T) {
	r := newHostRig(t)
	r.d.Host.Ready = func(context.Context) error { return errors.New("burner has no GitHub token") }
	if code := r.run("up"); code != 1 || len(r.m.installed) != 0 || !strings.Contains(r.errOut.String(), "no GitHub token") {
		t.Fatalf("%d %v %s", code, r.m.installed, r.errOut)
	}
}

func TestUpUnchanged(t *testing.T) {
	r := newHostRig(t)
	os.WriteFile(r.m.file, []byte("plist for /opt/burner/bin/burner"), 0o644)
	r.m.state = service.State{Installed: true, Loaded: true, Running: true, PID: 999999}
	r.serve(running0("launchd", thisSum))
	if code := r.run("up"); code != 0 || len(r.m.installed) != 0 || !strings.Contains(r.out.String(), "Nothing changed") {
		t.Fatalf("%d %v %s%s", code, r.m.installed, r.out, r.errOut)
	}
	if len(r.b.stops) != 0 {
		t.Fatal(r.b.stops)
	}
}

// A new binary with a job under way: up says so, and changes nothing.
func TestUpChangedWithAJob(t *testing.T) {
	r := newHostRig(t)
	os.WriteFile(r.m.file, []byte("plist for /opt/burner/bin/burner"), 0o644)
	r.m.state = service.State{Installed: true, Loaded: true, Running: true, PID: 999999}
	r.serve(running0("launchd", otherSum))
	r.b.busy = true
	code := r.run("up")
	if code != 1 || len(r.m.installed) != 0 {
		t.Fatalf("%d %v", code, r.m.installed)
	}
	e := r.errOut.String()
	if !strings.Contains(e, "a new binary, and a job is under way (octo/demo (burner-linux-abc)): nothing is changed now") {
		t.Fatal(e)
	}
	if strings.Join(r.b.stops, ",") != "idle" {
		t.Fatal(r.b.stops)
	}
}

// A new binary, or config, and no job: burner stops as asked and the system
// starts the new one.
func TestUpChangedRestarts(t *testing.T) {
	for _, c := range []struct {
		name string
		st   api.Status
		want string
	}{
		{"binary", running0("launchd", otherSum), "a new binary"},
		{"config", func() api.Status { s := running0("launchd", thisSum); s.ConfigSum = "cfg-before"; return s }(), "a changed config"},
	} {
		r := newHostRig(t)
		os.WriteFile(r.m.file, []byte("plist for /opt/burner/bin/burner"), 0o644)
		pid := r.alive()
		r.m.state = service.State{Installed: true, Loaded: true, Running: true, PID: pid}
		c.st.PID = pid
		r.serve(c.st)
		r.m.start = func() { r.proc = nil; r.serve(running0("launchd", thisSum)) }
		r.d.Host.Manager = r.m
		if code := r.run("up"); code != 0 {
			t.Fatalf("%s: %d %s%s", c.name, code, r.out, r.errOut)
		}
		if len(r.m.installed) != 1 || !strings.Contains(r.out.String(), "No job under way: burner restarts for "+c.want) {
			t.Fatalf("%s: %v %s", c.name, r.m.installed, r.out)
		}
	}
}

func TestUpWithForegroundBurner(t *testing.T) {
	r := newHostRig(t)
	r.serve(running0("", thisSum))
	if code := r.run("up"); code != 1 || len(r.m.installed) != 0 || !strings.Contains(r.errOut.String(), "in the foreground") {
		t.Fatalf("%d %s", code, r.errOut)
	}
}

func TestDownNothingInstalled(t *testing.T) {
	r := newHostRig(t)
	// Remove still runs: it clears what a failed up or down left (lingering).
	if code := r.run("down"); code != 0 || r.m.removed != 1 || !strings.Contains(r.out.String(), "nothing to stop") {
		t.Fatalf("%d %s", code, r.out)
	}
}

func TestDown(t *testing.T) {
	r := newHostRig(t)
	r.m.state = service.State{Installed: true, Loaded: true, Running: true, PID: 999999}
	r.serve(running0("launchd", thisSum))
	r.ledger = []ledger.Attempt{{Handle: "burner-linux-owed", Repo: "octo/demo", Settling: true, Tries: 1, LastError: "Docker doesn't answer"}}
	forgot := false
	r.d.Host.Forget = func(_ context.Context, only *config.Repo) ([]string, error) {
		if only != nil {
			t.Error("down forgets every repository")
		}
		if r.m.removed == 0 {
			t.Error("GitHub's scale set removed while burner may still listen on it")
		}
		forgot = true
		return []string{"Removed from GitHub: the scale set burner-linux-m1 of octo/demo; GitHub no longer lists it."}, nil
	}
	if code := r.run("down"); code != 0 || r.m.removed != 1 || !forgot || !strings.Contains(r.out.String(), "Removed from GitHub: the scale set burner-linux-m1 of octo/demo; GitHub no longer lists it.") {
		t.Fatalf("%d %d %s%s", code, r.m.removed, r.out, r.errOut)
	}
	o := r.out.String()
	if !strings.Contains(o, "burner is down") || !strings.Contains(o, "Still owed in the ledger") || len(r.b.stops) != 0 {
		t.Fatal(o, r.b.stops)
	}
	if strings.Contains(o, "Kept on this machine") {
		t.Fatal("down spoke of a cache where there is none: ", o)
	}
}

// down keeps the runner image and the runner's files as a cache, and says so:
// each with its size and the command that removes it.
func TestDownSaysWhatItKeeps(t *testing.T) {
	r := newHostRig(t)
	r.m.state = service.State{Installed: true, Loaded: true, Running: true, PID: 999999}
	r.serve(running0("launchd", thisSum))
	r.d.Host.Kept = func(context.Context) []string {
		if r.m.removed == 0 {
			t.Error("what is kept was asked before the service was removed")
		}
		return []string{"the runner image, 1.8 GB: docker image rm ghcr.io/x/runner@sha256:abc", "the runner's files for VMs, 257 MB: rm -r /state/runners"}
	}
	if code := r.run("down"); code != 0 {
		t.Fatal(code, r.out.String(), r.errOut.String())
	}
	o := r.out.String()
	for _, want := range []string{"Kept on this machine", "the runner image, 1.8 GB: docker image rm ghcr.io/x/runner@sha256:abc", "257 MB: rm -r /state/runners"} {
		if !strings.Contains(o, want) {
			t.Fatalf("down doesn't say %q:\n%s", want, o)
		}
	}
}

func TestDownWait(t *testing.T) {
	r := newHostRig(t)
	pid := r.alive()
	r.m.state = service.State{Installed: true, Loaded: true, Running: true, PID: pid}
	st := running0("launchd", thisSum)
	st.PID = pid
	r.serve(st)
	start := time.Now()
	defer func() {
		if time.Since(start) < 50*time.Millisecond {
			t.Error("down --wait didn't wait for burner to stop")
		}
	}()
	if code := r.run("down", "--wait"); code != 0 || r.m.removed != 1 {
		t.Fatalf("%d %s%s", code, r.out, r.errOut)
	}
	if strings.Join(r.b.stops, ",") != "wait" || !strings.Contains(r.out.String(), "nothing of burner's is left") {
		t.Fatal(r.b.stops, r.out)
	}
}

func TestDownForeground(t *testing.T) {
	r := newHostRig(t)
	r.serve(running0("", thisSum))
	if code := r.run("down"); code != 1 || !strings.Contains(r.errOut.String(), "in the foreground") {
		t.Fatalf("%d %s", code, r.errOut)
	}
}

// status, logs and doctor in each state of the service.
func TestStates(t *testing.T) {
	type check struct{ status, logs, doctor string }
	cases := []struct {
		name  string
		setup func(r *hostRig)
		want  check
	}{
		{"not installed", func(r *hostRig) {}, check{
			"The service: not installed: burner up installs it",
			"The service: not installed",
			"ok  service          not installed"}},
		{"installed, stopped", func(r *hostRig) {
			r.m.state = service.State{Installed: true, Loaded: true, Detail: "launchd: not running, last exit code 1"}
			os.WriteFile(r.d.Host.ErrFile, []byte("burner: the config: line 3\n"), 0o600)
		}, check{
			"isn't running (launchd: not running, last exit code 1): burner logs says why it stopped; burner up starts it; its last words on standard error: burner: the config: line 3",
			"isn't running (launchd: not running, last exit code 1)",
			"NO  service"}},
		{"starting", func(r *hostRig) {
			s := running0("launchd", thisSum)
			s.Starting = true
			r.serve(s)
		}, check{"burner is starting here: process 999999 under launchd", "burner: hello", "ok  service          launchd io.github.burner-ci.burner: burner runs"}},
		{"running", func(r *hostRig) { r.serve(running0("launchd", thisSum)) }, check{
			"burner runs here: process 999999 under launchd", "burner: hello", "ok  binary           the one running is this one"}},
		{"running an older binary", func(r *hostRig) { r.serve(running0("launchd", otherSum)) }, check{
			"Note: it runs another binary than this one (version v1, from /opt/burner/bin/burner; this is v2): burner up restarts it when no job is under way",
			"burner: hello",
			"NO  binary           it runs another binary than this one"}},
	}
	for _, c := range cases {
		r := newHostRig(t)
		c.setup(r)
		r.run("status")
		if !strings.Contains(r.out.String(), c.want.status) {
			t.Errorf("%s: status:\n%s", c.name, r.out)
		}
		r.run("logs")
		if !strings.Contains(r.out.String()+r.errOut.String(), c.want.logs) {
			t.Errorf("%s: logs:\n%s%s", c.name, r.out, r.errOut)
		}
		r.run("doctor")
		if !strings.Contains(r.out.String(), c.want.doctor) {
			t.Errorf("%s: doctor:\n%s", c.name, r.out)
		}
	}
}

// The service's process runs and doesn't answer here (another state
// directory, or starting): up changes nothing, down --wait stops nothing.
func TestServiceNotAnswering(t *testing.T) {
	for _, args := range [][]string{{"up"}, {"down", "--wait"}} {
		r := newHostRig(t)
		os.WriteFile(r.m.file, []byte("plist for /opt/burner/bin/burner"), 0o644)
		r.m.state = service.State{Installed: true, Loaded: true, Running: true, PID: os.Getpid()}
		if code := r.run(args...); code != 1 || len(r.m.installed) != 0 || r.m.removed != 0 {
			t.Fatalf("%v: %d %v %d %s", args, code, r.m.installed, r.m.removed, r.errOut)
		}
		if !strings.Contains(r.errOut.String(), "doesn't answer") {
			t.Fatalf("%v: %s", args, r.errOut)
		}
	}
}

// A burner answering that isn't the service's process: refused.
func TestOtherBurnerAnswers(t *testing.T) {
	r := newHostRig(t)
	r.m.state = service.State{Installed: true, Loaded: true, Running: true, PID: 1}
	r.serve(running0("launchd", otherSum))
	if code := r.run("up"); code != 1 || len(r.m.installed) != 0 || !strings.Contains(r.errOut.String(), "isn't the service's") {
		t.Fatalf("%d %s", code, r.errOut)
	}
}

// A service installed for another state folder isn't this burner's: up and
// down refuse and change nothing, status and doctor say whose it is.
func TestServiceOfAnotherStateFolder(t *testing.T) {
	r := newHostRig(t)
	r.d.Host.StateDir = "/tmp/test-state/burner"
	os.WriteFile(r.m.file, []byte("<key>"+service.StateEnv+"</key>\n\t\t<string>/Users/you/.local/state/burner</string>"), 0o644)
	r.m.state = service.State{Installed: true, Loaded: true, Running: true, PID: 999999, Detail: "launchd: running"}
	if code := r.run("up"); code != 1 || !strings.Contains(r.errOut.String(), "installed for another state folder (/Users/you/.local/state/burner)") {
		t.Fatalf("up: %d %s%s", code, r.out, r.errOut)
	}
	// down leaves the service alone, and removes this burner's scale sets.
	forgot := false
	r.d.Host.Forget = func(_ context.Context, only *config.Repo) ([]string, error) {
		if only != nil {
			t.Error("down forgets every repository")
		}
		forgot = true
		return []string{"Removed from GitHub: the scale set burner-linux-test-1a2b of octo/demo; GitHub no longer lists it."}, nil
	}
	r.out.Reset()
	if code := r.run("down"); code != 0 || !forgot || !strings.Contains(r.out.String(), "it is left alone") ||
		!strings.Contains(r.out.String(), "Removed from GitHub: the scale set burner-linux-test-1a2b of octo/demo; GitHub no longer lists it.") ||
		!strings.Contains(r.out.String(), "The ledger holds nothing") ||
		!strings.Contains(r.out.String(), "keep them while it serves") {
		t.Fatalf("down: %d %s%s", code, r.out, r.errOut)
	}
	if r.m.removed != 0 || len(r.m.installed) != 0 {
		t.Fatal("the other folder's service was changed")
	}
	c := serviceCheck(context.Background(), r.d, nil)
	if !c.OK || !strings.Contains(c.Detail, "not this burner's (/tmp/test-state/burner)") || strings.Contains(c.Detail, "doesn't answer") {
		t.Fatalf("%+v", c)
	}
	// Its own folder: as before.
	r.d.Host.StateDir = "/Users/you/.local/state/burner/"
	if _, other := otherService(r.d); other {
		t.Fatal("its own folder taken for another")
	}
}

// A unit written before it named its folder is the default folder's; a file
// burner can't read is taken as another's, and left alone.
func TestServiceFileOldOrUnreadable(t *testing.T) {
	r := newHostRig(t)
	home, _ := os.UserHomeDir()
	os.WriteFile(r.m.file, []byte("[Service]\nExecStart=/x run\n"), 0o644)
	r.d.Host.StateDir = "/tmp/test-state/burner"
	if other, ok := otherService(r.d); !ok || other != filepath.Join(home, ".local/state/burner") {
		t.Fatal(other, ok)
	}
	r.d.Host.StateDir = filepath.Join(home, ".local/state/burner")
	if other, ok := otherService(r.d); ok {
		t.Fatal(other)
	}
	os.Chmod(r.m.file, 0)
	if os.Getuid() != 0 {
		if other, ok := otherService(r.d); !ok || !strings.Contains(other, "can't be read") {
			t.Fatal(other, ok)
		}
	}
}

// remove takes the repository's scale sets off GitHub when no burner runs
// here; with one running, it says the restart will, and doesn't delete them
// under it.
func TestRemoveUnregisters(t *testing.T) {
	r := newHostRig(t)
	r.d.ConfigDir, r.d.FS = filepath.Join(r.dir, "config"), fsys.OS{}
	add := func() {
		config.UpdateServed(r.d.FS, r.d.ConfigDir, func(s *config.Served) error {
			s.Repos = []config.Repo{{Name: "octo/demo", ID: 10, Forge: "github", Envs: []string{"linux"}}}
			return nil
		})
	}
	var forgot []string
	r.d.Host.Forget = func(_ context.Context, only *config.Repo) ([]string, error) {
		if only == nil {
			t.Fatal("remove forgets one repository")
		}
		forgot = append(forgot, only.Name)
		return []string{"Removed from GitHub: the scale set burner-linux-m of octo/demo; GitHub no longer lists it."}, nil
	}
	add()
	if code := r.run("remove", "--id", "10"); code != 0 || len(forgot) != 1 ||
		!strings.Contains(r.out.String(), "GitHub no longer lists it") {
		t.Fatalf("%d %v %s%s", code, forgot, r.out, r.errOut)
	}
	add()
	r.serve(running0("launchd", thisSum))
	r.out.Reset()
	if code := r.run("remove", "--id", "10"); code != 0 || len(forgot) != 1 ||
		!strings.Contains(r.out.String(), "serves it until it starts again: burner up restarts it") {
		t.Fatalf("%d %v %s%s", code, forgot, r.out, r.errOut)
	}
}
