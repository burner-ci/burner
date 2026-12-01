package service

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/burner-ci/burner/internal/serve"
)

// The system's stop limit outlasts burner's own stop under it.
func TestStopLimitOutlastsBurner(t *testing.T) {
	for name, limit := range map[string]time.Duration{"launchd": LaunchdLimit, "systemd": StopLimit} {
		if b := serve.StopBudget(name).Total(); limit <= b {
			t.Errorf("%s kills burner after %s, before its own %s", name, limit, b)
		}
	}
}

var spec = Spec{Binary: "/Users/u/bin/burner", StateDir: "/Users/u/.local/state/burner",
	Env: map[string]string{"BURNER_SERVICE": "launchd", "XDG_CONFIG_HOME": "/Users/u/cfg & co"}}

func TestPlist(t *testing.T) {
	l := &Launchd{Home: "/Users/u", UID: 501}
	p := string(l.Render(spec))
	for _, want := range []string{
		"<string>/Users/u/bin/burner</string>\n\t\t<string>run</string>",
		"<key>ExitTimeOut</key>\n\t<integer>60</integer>",
		"<key>SuccessfulExit</key>\n\t\t<false/>",
		"<string>/Users/u/cfg &amp; co</string>",
		"<string>/Users/u/.local/state/burner/service.err</string>",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("no %q in\n%s", want, p)
		}
	}
	if strings.Contains(strings.ToLower(p), "token") {
		t.Fatal("the plist names a token")
	}
	if l.File() != "/Users/u/Library/LaunchAgents/io.github.burner-ci.burner.plist" {
		t.Fatal(l.File())
	}
	if runtime.GOOS == "darwin" {
		f := filepath.Join(t.TempDir(), "x.plist")
		os.WriteFile(f, []byte(p), 0o644)
		if out, err := exec.Command("/usr/bin/plutil", "-lint", f).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
}

func TestUnit(t *testing.T) {
	s := &Systemd{Home: "/home/u", ConfigDir: "/home/u/.config"}
	sp := spec
	sp.Binary = "/home/u/my bin/burner"
	sp.Env = map[string]string{"BURNER_SERVICE": "systemd"}
	u := string(s.Render(sp))
	for _, want := range []string{
		`ExecStart="/home/u/my bin/burner" run`,
		"TimeoutStopSec=180\n",
		"Restart=on-failure\n",
		"KillMode=mixed\n",
		`Environment="BURNER_SERVICE=systemd"`,
		"WantedBy=default.target",
	} {
		if !strings.Contains(u, want) {
			t.Errorf("no %q in\n%s", want, u)
		}
	}
	if s.File() != "/home/u/.config/systemd/user/burner.service" {
		t.Fatal(s.File())
	}
}

// fakeSystem answers the service manager's commands, and records them.
type fakeSystem struct {
	calls   []string
	answers map[string]string // by the command's first words
	fail    map[string]error
}

func (f *fakeSystem) run(_ context.Context, name string, args ...string) (string, error) {
	c := filepath.Base(name) + " " + strings.Join(args, " ")
	f.calls = append(f.calls, c)
	for k, err := range f.fail {
		if strings.HasPrefix(c, k) {
			return "", err
		}
	}
	for k, v := range f.answers {
		if strings.HasPrefix(c, k) {
			return v, nil
		}
	}
	return "", nil
}

// An exit error with a code, as exec gives.
func exitErr(t *testing.T, code int) error {
	err := exec.Command("/bin/sh", "-c", "exit "+strconv.Itoa(code)).Run()
	return &CmdError{Cmd: "x", Err: err}
}

func TestLaunchdState(t *testing.T) {
	home := t.TempDir()
	f := &fakeSystem{answers: map[string]string{"launchctl print": "gui/501/io.github.burner-ci.burner = {\n\tactive count = 1\n\tstate = running\n\tpid = 4242\n\tlast exit code = (never exited)\n}\n"}}
	l := &Launchd{Home: home, UID: 501, Run: f.run}
	st, err := l.State(context.Background())
	if err != nil || !st.Loaded || !st.Running || st.PID != 4242 || st.Installed {
		t.Fatalf("%+v %v", st, err)
	}
	if !strings.Contains(st.Detail, "never exited") {
		t.Fatal(st.Detail)
	}
	f.answers["launchctl print"] = "\tstate = spawn scheduled\n\tlast terminating signal = Killed: 9\n"
	if st, _ := l.State(context.Background()); !st.Restarting || st.Running || !strings.Contains(st.Detail, "last terminating signal Killed: 9") {
		t.Fatalf("%+v", st)
	}
	f.fail = map[string]error{"launchctl print": exitErr(t, 113)}
	st, err = l.State(context.Background())
	if err != nil || st.Loaded || st.Running {
		t.Fatalf("not loaded: %+v %v", st, err)
	}
}

func TestLaunchdInstallRemove(t *testing.T) {
	home := t.TempDir()
	f := &fakeSystem{answers: map[string]string{}, fail: map[string]error{"launchctl print": exitErr(t, 113)}}
	l := &Launchd{Home: home, UID: 501, Run: f.run}
	if err := l.Install(context.Background(), l.Render(spec)); err != nil {
		t.Fatal(err)
	}
	delete(f.fail, "launchctl print")
	if fi, err := os.Stat(l.File()); err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatal(fi, err)
	}
	f.answers["launchctl print"] = "\tstate = not running\n"
	if err := l.Remove(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(l.File()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the plist stays")
	}
	got := strings.Join(f.calls, "\n")
	want := "launchctl bootout gui/501/" + Label + "\nlaunchctl print gui/501/" + Label + "\nlaunchctl bootstrap gui/501 " + l.File() +
		"\nlaunchctl print gui/501/" + Label + "\nlaunchctl bootout gui/501/" + Label
	if got != want {
		t.Fatalf("%s\nwant\n%s", got, want)
	}
}

func TestSystemdState(t *testing.T) {
	f := &fakeSystem{answers: map[string]string{"systemctl --user show": "LoadState=loaded\nUnitFileState=enabled\nActiveState=active\nSubState=running\nMainPID=77\nResult=success\nExecMainStatus=0\n"}}
	s := &Systemd{ConfigDir: t.TempDir(), Run: f.run}
	st, err := s.State(context.Background())
	if err != nil || !st.Loaded || !st.Running || st.PID != 77 {
		t.Fatalf("%+v %v", st, err)
	}
	f.answers["systemctl --user show"] = "LoadState=not-found\nUnitFileState=\nActiveState=inactive\nSubState=dead\nMainPID=0\nResult=success\n"
	if st, _ := s.State(context.Background()); st.Loaded || st.Running {
		t.Fatalf("%+v", st)
	}
	f.answers["systemctl --user show"] = "LoadState=loaded\nUnitFileState=enabled\nActiveState=failed\nSubState=failed\nMainPID=0\nResult=exit-code\nExecMainStatus=1\n"
	if st, _ := s.State(context.Background()); !st.Loaded || st.Running || !strings.Contains(st.Detail, "last exit status 1") {
		t.Fatalf("%+v", st)
	}
}

// Lingering: turned on by up when it was off, and off again by down; left as
// it was when it was on already.
func TestSystemdLinger(t *testing.T) {
	for _, was := range []string{"no", "yes"} {
		state := filepath.Join(t.TempDir(), "not-yet") // burner's state folder, before burner ever ran
		f := &fakeSystem{answers: map[string]string{"loginctl show-user": was + "\n",
			"systemctl --user show": "LoadState=loaded\nUnitFileState=enabled\nActiveState=inactive\nMainPID=0\n"}}
		bus := filepath.Join(t.TempDir(), "bus")
		os.WriteFile(bus, nil, 0o600)
		s := &Systemd{ConfigDir: t.TempDir(), StateDir: state, User: "u", UID: 1000, Run: f.run, Bus: bus}
		if err := s.Install(context.Background(), s.Render(spec)); err != nil {
			t.Fatal(err)
		}
		if err := s.Remove(context.Background()); err != nil {
			t.Fatal(err)
		}
		calls := strings.Join(f.calls, "\n")
		on, off := strings.Contains(calls, "enable-linger u"), strings.Contains(calls, "disable-linger u")
		if on != (was == "no") || off != (was == "no") {
			t.Fatalf("lingering was %s:\n%s", was, calls)
		}
	}
}

// Lingering's state not known: up fails, and claims nothing.
func TestSystemdLingerUnknown(t *testing.T) {
	state := t.TempDir()
	f := &fakeSystem{fail: map[string]error{"loginctl show-user": errors.New("no bus")}, answers: map[string]string{}}
	s := &Systemd{ConfigDir: t.TempDir(), StateDir: state, User: "u", UID: 1000, Run: f.run, Bus: "/nonexistent"}
	if err := s.Install(context.Background(), s.Render(spec)); err == nil {
		t.Fatal("installed")
	}
	if strings.Contains(strings.Join(f.calls, "\n"), "enable-linger") {
		t.Fatal(f.calls)
	}
	if _, err := os.Stat(filepath.Join(state, "linger-by-burner")); err == nil {
		t.Fatal("claimed")
	}
}

// An up that fails after turning lingering on turns it off again.
func TestSystemdLingerRolledBack(t *testing.T) {
	state := t.TempDir()
	f := &fakeSystem{answers: map[string]string{"loginctl show-user": "no\n"}}
	s := &Systemd{ConfigDir: t.TempDir(), StateDir: state, User: "u", UID: 1000, Run: f.run, Bus: "/nonexistent", BusWait: time.Millisecond}
	if err := s.Install(context.Background(), s.Render(spec)); err == nil {
		t.Fatal("installed without the user's bus")
	}
	if !strings.Contains(strings.Join(f.calls, "\n"), "disable-linger u") {
		t.Fatal(f.calls)
	}
	if _, err := os.Stat(filepath.Join(state, "linger-by-burner")); err == nil {
		t.Fatal("the note stays")
	}
}

// The state folder a service serves is read back from its file, in each
// manager's own form.
func TestServedState(t *testing.T) {
	sp := Spec{Binary: "/usr/local/bin/burner", StateDir: "/home/a b/.local/state/burner",
		Env: map[string]string{"BURNER_SERVICE": "x", StateEnv: "/home/a b/100%&<x>/burner"}}
	for _, m := range []Manager{&Launchd{Home: "/home/a b", UID: 501}, &Systemd{Home: "/home/a b", ConfigDir: "/home/a b/.config"}} {
		if got := ServedState(m.Render(sp)); got != "/home/a b/100%&<x>/burner" {
			t.Errorf("%s: %q", m.Name(), got)
		}
	}
	if got := ServedState([]byte("[Service]\nEnvironment=\"BURNER_SERVICE=systemd\"\n")); got != "" {
		t.Fatalf("a file that names none: %q", got)
	}
}

// A LaunchAgent written before the state folder was in it: the folder of its
// standard error file.
func TestServedStateOldPlist(t *testing.T) {
	old := []byte("<key>StandardErrorPath</key>\n\t<string>/Users/you/.local/state/burner/service.err</string>")
	if got := ServedState(old); got != "/Users/you/.local/state/burner" {
		t.Fatal(got)
	}
}

// A unit written before the state folder was in it: the XDG_STATE_HOME it was
// given, or nothing (the default folder, which the caller knows).
func TestServedStateOldUnit(t *testing.T) {
	if got := ServedState([]byte("[Service]\nEnvironment=\"XDG_STATE_HOME=/tmp/t/s\"\n")); got != "/tmp/t/s/burner" {
		t.Fatal(got)
	}
	if got := ServedState([]byte("[Service]\nExecStart=/x run\n")); got != "" {
		t.Fatal(got)
	}
}
