package vmpal

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The scripts burner runs in a clone, run here: under this machine's /bin/sh,
// which is bash 3.2 on macOS and dash on most Linux, the two a clone has. A
// folder stands for the clone's home.

func scriptHome(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("the scripts are a macOS or Linux VM's")
	}
	for _, tool := range []string{"pgrep", "ps", "tail"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s here", tool)
		}
	}
	// A short path: it is among a process's words, which ps cuts.
	home, err := os.MkdirTemp("/tmp", "bvm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Whatever a test left running under this home.
		exec.Command("pkill", "-KILL", "-f", home).Run()
		os.RemoveAll(home)
	})
	listener := filepath.Join(home, RunnerDir, "bin", "Runner.Listener")
	os.MkdirAll(filepath.Dir(listener), 0o700)
	os.WriteFile(listener, []byte(`#!/bin/sh
trap 'echo interrupted >> "$HOME/listener.log"; exit 0' INT
echo up >> "$HOME/listener.log"
echo "listener: up"
n=0
while [ $n -lt 600 ]; do sleep 0.1; n=$((n+1)); done
echo "ended by itself" >> "$HOME/listener.log"
`), 0o700)
	return home
}

// supervised starts superviseScript as VMPal starts a command: in a process
// group of its own, which ending the command kills.
func supervised(t *testing.T, home, name, in string, command ...string) (*exec.Cmd, *lockedBuffer) {
	t.Helper()
	args := append([]string{"-c", superviseScript, "burner-exec", name, in, RunnerDir}, command...)
	cmd := exec.Command("/bin/sh", args...)
	cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
	cmd.Dir = home
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return cmd, out
}

// lockedBuffer is a command's output, read while the command still writes it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func exitOf(err error) int {
	if err == nil {
		return 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode()
	}
	return -1
}

func logged(home string) string {
	b, _ := os.ReadFile(filepath.Join(home, "listener.log"))
	return string(b)
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A command's output and exit code come through, and its input is read from
// a file that is gone before the command runs.
func TestSuperviseScriptPassesThrough(t *testing.T) {
	home := scriptHome(t)
	cmd, out := supervised(t, home, runFiles+"-a1", "-", "/bin/sh", "-c", `echo hello; echo "to stderr" >&2; exit 7`)
	if code := exitOf(cmd.Wait()); code != 7 {
		t.Fatalf("exit %d: %s", code, out.String())
	}
	if out.String() != "hello\nto stderr\n" {
		t.Fatalf("output %q", out.String())
	}
	os.WriteFile(filepath.Join(home, ".burner-in-x"), []byte("the secret\n"), 0o600)
	cmd, out = supervised(t, home, runFiles+"-a2", ".burner-in-x", "/bin/sh", "-c", `IFS= read -r x; echo "got:$x"; [ -e "$HOME/.burner-in-x" ] && echo "the file is still there"; exit 0`)
	if code := exitOf(cmd.Wait()); code != 0 || out.String() != "got:the secret\n" {
		t.Fatalf("exit %d, output %q", code, out.String())
	}
	// A command that can't be run has no exit code of its own.
	cmd, out = supervised(t, home, runFiles+"-a3", ".burner-in-missing", "/usr/bin/true")
	if code := exitOf(cmd.Wait()); code != 125 {
		t.Fatalf("input that isn't there: exit %d: %s", code, out.String())
	}
	// A lot of output, whole.
	cmd, out = supervised(t, home, runFiles+"-a4", "-", "/bin/sh", "-c", `i=0; while [ $i -lt 20000 ]; do echo "line $i"; i=$((i+1)); done`)
	if code := exitOf(cmd.Wait()); code != 0 || strings.Count(out.String(), "\n") != 20000 || !strings.HasSuffix(out.String(), "line 19999\n") {
		t.Fatalf("exit %d, %d lines", code, strings.Count(out.String(), "\n"))
	}
}

// Commands one after the other: none is interrupted by the guard of the one
// before (which happened when they shared their files).
func TestSuperviseScriptInARow(t *testing.T) {
	home := scriptHome(t)
	for i := range 8 {
		cmd, out := supervised(t, home, runFiles+"-b"+string(rune('0'+i)), "-", "/bin/sh", "-c", "sleep 0.2; echo done; exit 4")
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			if exitOf(err) != 4 || out.String() != "done\n" {
				t.Fatalf("command %d: exit %d, %q", i, exitOf(err), out.String())
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("command %d never returned: %q", i, out.String())
		}
	}
}

// Ending the command as VMPal does (its own process group killed, with no
// signal it could act on) leaves what it ran, which the guard interrupts:
// the listener ends by itself.
func TestSuperviseScriptGuardInterrupts(t *testing.T) {
	home := scriptHome(t)
	cmd, out := supervised(t, home, runFiles+"-c1", "-", "/bin/sh", "-c", `"$HOME/`+RunnerDir+`/bin/Runner.Listener"; echo "after: $?"`)
	eventually(t, "the listener is up", func() bool { return strings.Contains(out.String(), "listener: up") })
	syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	cmd.Wait()
	eventually(t, "the listener was interrupted", func() bool { return strings.Contains(logged(home), "interrupted") })
	if strings.Count(logged(home), "interrupted") != 1 {
		t.Fatalf("the listener said %q", logged(home))
	}
	eventually(t, "no listener runs", func() bool {
		return exec.Command("pgrep", "-f", filepath.Join(home, RunnerDir, "bin", "Runner.Listener")).Run() != nil
	})
	// And stopScript then says none runs.
	if code := runStop(home); code != 0 {
		t.Fatalf("stopScript: exit %d with no listener", code)
	}
}

func runStop(home string) int {
	cmd := exec.Command("/bin/sh", "-c", stopScript, "burner-stop", runFiles, RunnerDir)
	cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
	return exitOf(cmd.Run())
}

// stopScript says a listener runs, interrupts it when nothing has, and never
// twice; and says so when it has ended.
func TestStopScript(t *testing.T) {
	home := scriptHome(t)
	if code := runStop(home); code != 0 {
		t.Fatalf("exit %d with no listener", code)
	}
	cmd, out := supervised(t, home, runFiles+"-d1", "-", "/bin/sh", "-c", `"$HOME/`+RunnerDir+`/bin/Runner.Listener"`)
	eventually(t, "the listener is up", func() bool { return strings.Contains(out.String(), "listener: up") })
	if code := runStop(home); code != 3 {
		t.Fatalf("exit %d with a listener running", code)
	}
	runStop(home) // asked again: no second interrupt
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the command didn't end after its listener was interrupted")
	}
	if got := logged(home); strings.Count(got, "interrupted") != 1 {
		t.Fatalf("the listener said %q", got)
	}
	eventually(t, "stopScript says none runs", func() bool { return runStop(home) == 0 })
}

// A stale file never gets another process interrupted: the group's leader
// must still be the command's own shell.
func TestStopScriptLeavesOtherProcessesAlone(t *testing.T) {
	home := scriptHome(t)
	// A process that isn't burner's, in its own group, whose ID a stale file
	// names.
	other := exec.Command("/bin/sh", "-c", `trap 'echo hit > "$HOME/other.log"; exit 0' INT; n=0; while [ $n -lt 300 ]; do sleep 0.1; n=$((n+1)); done`)
	other.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
	other.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { syscall.Kill(-other.Process.Pid, syscall.SIGKILL); other.Wait() }()
	os.WriteFile(filepath.Join(home, runFiles+"-stale.pid"), []byte(strings.TrimSpace(itoa(other.Process.Pid))+"\n"), 0o600)
	// A listener runs (so stopScript looks at the files), under a command
	// that is already interrupted.
	cmd, out := supervised(t, home, runFiles+"-e1", "-", "/bin/sh", "-c", `"$HOME/`+RunnerDir+`/bin/Runner.Listener"`)
	eventually(t, "the listener is up", func() bool { return strings.Contains(out.String(), "listener: up") })
	if code := runStop(home); code != 3 {
		t.Fatalf("exit %d", code)
	}
	cmd.Wait()
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(home, "other.log")); err == nil {
		t.Fatal("a process that isn't the command's was interrupted through a stale file")
	}
}

func itoa(n int) string {
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}
