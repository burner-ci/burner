//go:build vmpal

// Tests against the real VMPal, on a Mac: go test -tags vmpal ./internal/env/vmpal
// with the templates to clone named in the environment:
//
//	BURNER_TEST_VMPAL_MACOS=<a shut-down macOS VM>   BURNER_TEST_VMPAL_LINUX=<a shut-down Linux VM>
//
// Each test clones the template, uses the clone and deletes it by its ID; the
// template is cloned and nothing more. One clone at a time.
package vmpal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/burner-ci/burner/internal/env"
)

func realKinds(t *testing.T) map[string]string {
	t.Helper()
	ks := map[string]string{}
	if v := os.Getenv("BURNER_TEST_VMPAL_MACOS"); v != "" {
		ks[MacOS] = v
	}
	if v := os.Getenv("BURNER_TEST_VMPAL_LINUX"); v != "" {
		ks[Linux] = v
	}
	if len(ks) == 0 {
		t.Skip("no template named: BURNER_TEST_VMPAL_MACOS, BURNER_TEST_VMPAL_LINUX")
	}
	if _, err := exec.LookPath("vmpal"); err != nil {
		t.Skip("no vmpal command")
	}
	return ks
}

// vmNames is every VM VMPal has, by ID: what a test must leave as it found.
func vmNames(t *testing.T) []string {
	t.Helper()
	out, err := exec.Command("vmpal", "list", "--json").Output()
	if err != nil {
		t.Fatal(err)
	}
	var l struct {
		VMs []struct{ ID, Name, State string } `json:"vms"`
	}
	if err := json.Unmarshal(out, &l); err != nil {
		t.Fatal(err)
	}
	var ns []string
	for _, m := range l.VMs {
		ns = append(ns, m.ID+" "+m.State)
	}
	slices.Sort(ns)
	return ns
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func randomHandle(kind string) string {
	return "burner-test-" + strings.ReplaceAll(kind, "-", "") + "-" + strings.ToLower(strings.ReplaceAll(realID(), "-", ""))[:10]
}

func realID() string {
	b := make([]byte, 16)
	f, _ := os.Open("/dev/urandom")
	defer f.Close()
	io.ReadFull(f, b)
	const hexd = "0123456789ABCDEF"
	var s strings.Builder
	for _, c := range b {
		s.WriteByte(hexd[c>>4])
		s.WriteByte(hexd[c&15])
	}
	return s.String()
}

// fakeListener is put where the runner's listener would be: it says when it
// is interrupted, and ends, as the runner does.
const fakeListener = `mkdir -p "$HOME/` + RunnerDir + `/bin" && cat > "$HOME/` + RunnerDir + `/bin/Runner.Listener" <<'EOF'
#!/bin/sh
trap 'echo "listener: interrupted" >> "$HOME/listener.log"; exit 0' INT
trap 'echo "listener: terminated" >> "$HOME/listener.log"; exit 0' TERM
echo "listener: up" >> "$HOME/listener.log"
echo "listener: up"
n=0
while [ $n -lt 300 ]; do sleep 1; n=$((n+1)); done
echo "listener: ended by itself" >> "$HOME/listener.log"
EOF
chmod +x "$HOME/` + RunnerDir + `/bin/Runner.Listener"`

// A whole instance: ready, cloned, found, started, a command with input and
// its exit code, destroyed by its ID; and VMPal's VMs as they were.
func TestRealLifecycle(t *testing.T) {
	for kind, tmpl := range realKinds(t) {
		t.Run(kind, func(t *testing.T) {
			before := vmNames(t)
			v := New(Options{Kind: kind, Logf: t.Logf})
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			if err := v.Ready(ctx, tmpl); err != nil {
				t.Fatalf("the template isn't ready: %v", err)
			}
			h := randomHandle(kind)
			began := time.Now()
			id, err := v.Create(ctx, tmpl, h)
			if err != nil {
				t.Fatal(err)
			}
			defer v.Destroy(context.Background(), h, id)
			t.Logf("cloned in %s: %s", time.Since(began).Round(10*time.Millisecond), id)
			if !idRE.MatchString(id) {
				t.Fatalf("ID %q", id)
			}
			if ok, err := v.Find(ctx, h); err != nil || !ok {
				t.Fatal(ok, err)
			}
			if err := v.Start(ctx, h); err != nil {
				t.Fatal(err)
			}
			t.Logf("ready for commands %s after the clone began", time.Since(began).Round(100*time.Millisecond))
			// Input reaches the command, and its exit code comes back.
			var out syncBuffer
			code, err := v.Exec(ctx, h, env.Command{Args: []string{"/bin/sh", "-c", `IFS= read -r x; echo "got:$x"; ls "$HOME"/.burner-in-* 2>/dev/null | wc -l; exit 7`},
				Stdin: strings.NewReader(secret + "\n")}, &out)
			if err != nil || code != 7 {
				t.Fatalf("exit %d, %v: %s", code, err, out.String())
			}
			if !strings.Contains(out.String(), "got:"+secret) {
				t.Fatalf("the input didn't arrive: %q", out.String())
			}
			if f := strings.Fields(out.String()); f[len(f)-1] != "0" {
				t.Fatalf("the input's file is still in the clone: %q", out.String())
			}
			// The profile's login shell runs, in the home.
			p, _ := v.Profile(tmpl)
			out = syncBuffer{}
			if code, err := v.Exec(ctx, h, env.Command{Args: append(slices.Clone(p.Shell), `echo "shell:$0 home:$PWD"`)}, &out); err != nil || code != 0 {
				t.Fatalf("the login shell: %d %v %s", code, err, out.String())
			}
			t.Logf("%s", strings.TrimSpace(out.String()))
			// Commands one after the other, at once: none is taken for the
			// one before by that one's guard (which interrupted the next, on
			// 2026-11-30, when they shared their files).
			quick := time.Now()
			for i := range 12 {
				var o syncBuffer
				code, err := v.Exec(ctx, h, env.Command{Args: []string{"/bin/sh", "-c", "sleep 0.3; echo done; exit 4"}}, &o)
				if err != nil || code != 4 || strings.TrimSpace(o.String()) != "done" {
					t.Fatalf("command %d: exit %d, %v, %q", i, code, err, o.String())
				}
			}
			t.Logf("12 commands in a row took %s", time.Since(quick).Round(100*time.Millisecond))
			// What VMPal can't run is the instance's failure.
			if _, err := v.Exec(ctx, h, env.Command{Args: []string{"/usr/bin/true"}, Dir: "no-such-folder"}, io.Discard); !errors.Is(err, env.ErrNoExitCode) {
				t.Fatalf("a missing folder: %v", err)
			}
			d := time.Now()
			if err := v.Destroy(ctx, h, id); err != nil {
				t.Fatal(err)
			}
			t.Logf("destroyed in %s", time.Since(d).Round(10*time.Millisecond))
			if ok, err := v.Find(ctx, h); err != nil || ok {
				t.Fatal("still found", err)
			}
			if err := v.Destroy(ctx, h, id); err != nil {
				t.Fatalf("gone already isn't success: %v", err)
			}
			if after := vmNames(t); !slices.Equal(before, after) {
				t.Fatalf("VMs before %v\nafter %v", before, after)
			}
		})
	}
}

// startWithListener makes a started clone with the fake listener in it.
func startWithListener(t *testing.T, ctx context.Context, v *VMPal, tmpl, h string) string {
	t.Helper()
	id, err := v.Create(ctx, tmpl, h)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { v.Destroy(context.Background(), h, id) })
	if err := v.Start(ctx, h); err != nil {
		t.Fatal(err)
	}
	if code, err := v.Exec(ctx, h, env.Command{Args: []string{"/bin/sh", "-c", fakeListener}}, io.Discard); err != nil || code != 0 {
		t.Fatalf("putting the listener in: %d %v", code, err)
	}
	return id
}

// said is what the fake listener noted in the clone: the command that ran it
// is gone by then, and its output with it.
func said(t *testing.T, ctx context.Context, v *VMPal, h string) string {
	t.Helper()
	var out syncBuffer
	if code, err := v.Exec(ctx, h, env.Command{Args: []string{"/bin/sh", "-c", `cat "$HOME/listener.log"; echo "still running: $(pgrep -f "$HOME/` + RunnerDir + `/bin/Runner.Listener" | wc -l | tr -d " ")"`}}, &out); err != nil || code != 0 {
		t.Fatalf("reading what the listener said: %d %v", code, err)
	}
	return out.String()
}

// A cancelled Exec ends the command in the VM, where the runner's listener is
// interrupted, not killed: it ends by itself.
func TestRealCancelAsksFirst(t *testing.T) {
	for kind, tmpl := range realKinds(t) {
		t.Run(kind, func(t *testing.T) {
			v := New(Options{Kind: kind, Logf: t.Logf})
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			h := randomHandle(kind)
			startWithListener(t, ctx, v, tmpl, h)
			var out syncBuffer
			cctx, stop := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() {
				// As the runner runs: a shell that runs a script that runs
				// the listener.
				_, err := v.Exec(cctx, h, env.Command{Args: []string{"/bin/sh", "-c", `"$HOME/` + RunnerDir + `/bin/Runner.Listener"; echo "after: $?"`}}, &out)
				done <- err
			}()
			deadline := time.Now().Add(time.Minute)
			for !strings.Contains(out.String(), "listener: up") {
				if time.Now().After(deadline) {
					t.Fatalf("the listener never came up: %q", out.String())
				}
				time.Sleep(200 * time.Millisecond)
			}
			began := time.Now()
			stop()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v", err)
			}
			took := time.Since(began)
			log := said(t, ctx, v, h)
			t.Logf("Exec returned %s after the cancel; the listener said %q", took.Round(100*time.Millisecond), log)
			if !strings.Contains(log, "listener: interrupted") || !strings.Contains(log, "still running: 0") {
				t.Fatalf("the listener wasn't interrupted: %q", log)
			}
			if took > 9*time.Second {
				t.Fatal("it took the whole grace")
			}
		})
	}
}

// A clone whose command another process started (a burner that was killed)
// has its listener interrupted before it is deleted.
func TestRealDestroyAsksFirst(t *testing.T) {
	for kind, tmpl := range realKinds(t) {
		t.Run(kind, func(t *testing.T) {
			before := vmNames(t)
			v := New(Options{Kind: kind, Logf: t.Logf})
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			h := randomHandle(kind)
			id := startWithListener(t, ctx, v, tmpl, h)
			var out syncBuffer
			done := make(chan struct{})
			go func() {
				v.Exec(context.Background(), h, env.Command{Args: []string{"/bin/sh", "-c", `"$HOME/` + RunnerDir + `/bin/Runner.Listener"; echo "after: $?"`}}, &out)
				close(done)
			}()
			deadline := time.Now().Add(time.Minute)
			for !strings.Contains(out.String(), "listener: up") {
				if time.Now().After(deadline) {
					t.Fatalf("the listener never came up: %q", out.String())
				}
				time.Sleep(200 * time.Millisecond)
			}
			// Another burner, which has the handle and the ID from the ledger:
			// what its Destroy does before it deletes the clone.
			other := New(Options{Kind: kind, Logf: t.Logf})
			began := time.Now()
			other.o.EndCommands(id)
			other.waitStopped(ctx, id)
			<-done
			log := said(t, ctx, other, h)
			t.Logf("stopped in %s; the listener said %q", time.Since(began).Round(100*time.Millisecond), log)
			if !strings.Contains(log, "listener: interrupted") || !strings.Contains(log, "still running: 0") {
				t.Fatalf("the listener wasn't interrupted before its clone goes: %q", log)
			}
			if err := other.Destroy(ctx, h, id); err != nil {
				t.Fatal(err)
			}
			if after := vmNames(t); !slices.Equal(before, after) {
				t.Fatalf("VMs before %v\nafter %v", before, after)
			}
		})
	}
}

// A template that isn't there, and a clone that is gone: said, not guessed.
func TestRealNotThere(t *testing.T) {
	for kind := range realKinds(t) {
		v := New(Options{Kind: kind})
		err := v.Ready(context.Background(), "burner-test-no-such-template")
		var nr *env.NotReady
		if !errors.As(err, &nr) || nr.Key != "template" {
			t.Fatalf("%s: %v", kind, err)
		}
		if err := v.Destroy(context.Background(), "burner-test-nothing-aaaaaaaaaa", "00000000-0000-4000-8000-000000000000"); err != nil {
			t.Fatalf("a clone that is gone: %v", err)
		}
	}
}
