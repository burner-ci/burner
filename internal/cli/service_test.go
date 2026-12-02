package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/burner-ci/burner/internal/api"
	"github.com/burner-ci/burner/internal/attention"
	"github.com/burner-ci/burner/internal/engine"
	"github.com/burner-ci/burner/internal/ledger"
	"github.com/burner-ci/burner/internal/logbook"
)

type running struct{}

func (running) Status() api.Status {
	return api.Status{Format: api.Format, PID: 99, Machine: "m1", Runner: api.Runner{Version: "2.338.2", Image: "img"},
		Awake: true, Token: "keychain", Version: "abc1234", Binary: "/usr/local/bin/burner", BinarySum: strings.Repeat("e", 64),
		ContainerCPUs: "9", ContainerMemory: "4g", TokenExpires: time.Now().Add(5*24*time.Hour + time.Hour),
		Targets:   []engine.TargetState{{Repo: "octo/demo", Queue: "burner-linux-m1", Watched: true, Connected: true}},
		Pools:     []api.Pool{{Name: "containers", Size: 2, Used: 1}},
		Attempts:  []ledger.Attempt{{Handle: "burner-linux-abcdefghij", Repo: "octo/demo", Phase: ledger.PhaseRunning}},
		Attention: []attention.Item{{Key: "sign-in", Cause: "GitHub refuses the token", Remedy: "burner token set"}},
		History:   []ledger.Entry{{Repo: "octo/demo", Outcome: "succeeded", Began: time.Now().Add(-time.Minute), Ended: time.Now()}}}
}
func (running) Logs(n int) []string { return []string{"2026-11-30 09:00:00 burner: hello"} }
func (running) Follow() (<-chan string, func()) {
	ch := make(chan string)
	close(ch)
	return ch, func() {}
}
func (running) Envs() []api.Env {
	return []api.Env{{Name: "linux", Backend: "docker", Built: true, Size: 2}}
}
func (running) EnvCheck(context.Context) []api.Check {
	return []api.Check{{Name: "linux", OK: true, Detail: "ready"}}
}
func (running) Stop(string) error { return nil }
func (running) Doctor(context.Context) []api.Check {
	return []api.Check{{Name: "sign-in", OK: false, Detail: "refused"}}
}

func serviceDeps(t *testing.T, withBurner bool) (Deps, *bytes.Buffer, *bytes.Buffer) {
	dir, _ := os.MkdirTemp("/tmp", "bcli")
	t.Cleanup(func() { os.RemoveAll(dir) })
	if withBurner {
		ln, err := api.Listen(dir)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go api.Serve(ctx, ln, running{})
	}
	logFile := filepath.Join(dir, "burner.log")
	b, _ := logbook.Open(logFile, logbook.Options{})
	b.Printf("an old line")
	b.Close()
	var out, errOut bytes.Buffer
	return Deps{Stdout: &out, Stderr: &errOut, Service: Service{
		Client:  api.Dial(dir),
		LogFile: logFile,
		Ledger: func() ([]ledger.Attempt, []ledger.Entry, error) {
			return []ledger.Attempt{{Handle: "burner-linux-leftover00", Repo: "octo/demo", Settling: true, Tries: 2, LastError: "Docker doesn't answer"}}, nil, nil
		},
		Envs: func() ([]api.Env, error) {
			return []api.Env{{Name: "linux", Backend: "docker", Size: 2, Built: true}}, nil
		},
		EnvCheck: func(context.Context) []api.Check {
			return []api.Check{{Name: "linux", OK: true, Detail: "checked here"}}
		},
		Doctor: func(context.Context) []api.Check { return []api.Check{{Name: "docker", OK: true, Detail: "found"}} },
	}}, &out, &errOut
}

func TestCommandsWithABurner(t *testing.T) {
	d, out, _ := serviceDeps(t, true)
	if code := Run(context.Background(), []string{"status"}, d); code != 0 {
		t.Fatal(code)
	}
	for _, want := range []string{"process 99", "Runner 2.338.2", "Places taken: containers 1 of 2.", "kept awake",
		"GitHub token: the one set with burner token set, from the keychain; it expires on ",
		"Its build: burner abc1234, /usr/local/bin/burner (SHA-256 eeeeeeeeeeee…).", "Each job's container gets 9 CPUs and 4g of memory.", ", in 5 days.", "octo/demo, scale set burner-linux-m1: watched",
		"burner-linux-abcdefghij", "Needs you:", "remedy: burner token set", "Last finished:"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("status lacks %q:\n%s", want, out)
		}
	}
	out.Reset()
	Run(context.Background(), []string{"logs"}, d)
	if !strings.Contains(out.String(), "burner: hello") {
		t.Fatalf("logs: %s", out)
	}
	out.Reset()
	if code := Run(context.Background(), []string{"doctor"}, d); code != 1 || !strings.Contains(out.String(), "NO  sign-in") {
		t.Fatalf("doctor: %d %s", code, out)
	}
	out.Reset()
	if code := Run(context.Background(), []string{"env", "check"}, d); code != 0 || !strings.Contains(out.String(), "ready") {
		t.Fatalf("env check: %d %s", code, out)
	}
}

// Without a burner, each says so and something useful.
func TestCommandsWithoutABurner(t *testing.T) {
	d, out, errOut := serviceDeps(t, false)
	if code := Run(context.Background(), []string{"status"}, d); code != 0 ||
		!strings.Contains(out.String(), "isn't running") || !strings.Contains(out.String(), "burner-linux-leftover00") ||
		!strings.Contains(out.String(), "tried 2 times") {
		t.Fatalf("status: %d %s", code, out)
	}
	out.Reset()
	if code := Run(context.Background(), []string{"logs", "-n", "5"}, d); code != 0 || !strings.Contains(out.String(), "an old line") ||
		!strings.Contains(errOut.String(), "as it was left") {
		t.Fatalf("logs: %d %s %s", code, out, errOut)
	}
	out.Reset()
	if code := Run(context.Background(), []string{"logs", "-f"}, d); code != 1 {
		t.Fatalf("logs -f without a burner: %d", code)
	}
	out.Reset()
	Run(context.Background(), []string{"env", "list"}, d)
	if !strings.Contains(out.String(), "linux") {
		t.Fatalf("env list: %s", out)
	}
	out.Reset()
	Run(context.Background(), []string{"env", "check"}, d)
	if !strings.Contains(out.String(), "checked here") || !strings.Contains(out.String(), "isn't running") {
		t.Fatalf("env check: %s", out)
	}
	out.Reset()
	if code := Run(context.Background(), []string{"doctor"}, d); code != 0 || !strings.Contains(out.String(), "not running here") {
		t.Fatalf("doctor: %d %s", code, out)
	}
}

type memTokens struct{ tok string }

func (m *memTokens) Set(_ context.Context, t string) error { m.tok = t; return nil }
func (m *memTokens) Remove(context.Context) error          { m.tok = ""; return nil }

// token set reads the token, never from the command line, and prints it
// nowhere.
func TestTokenSet(t *testing.T) {
	var out, errOut bytes.Buffer
	m := &memTokens{}
	d := Deps{Stdout: &out, Stderr: &errOut, Tokens: m,
		ReadSecret: func(io.Writer) (string, error) { return "github_pat_0123456789abcdefghij", nil }}
	if code := Run(context.Background(), []string{"token", "set"}, d); code != 0 || m.tok != "github_pat_0123456789abcdefghij" {
		t.Fatalf("%d %q", code, m.tok)
	}
	if strings.Contains(out.String()+errOut.String(), "github_pat_") {
		t.Fatal("the token was printed")
	}
	if code := Run(context.Background(), []string{"token", "set", "github_pat_x"}, d); code != 2 {
		t.Fatal("a token on the command line taken")
	}
	d.ReadSecret = func(io.Writer) (string, error) { return "", errors.New("no input") }
	if code := Run(context.Background(), []string{"token", "set"}, d); code != 1 {
		t.Fatal(code)
	}
	Run(context.Background(), []string{"token", "remove"}, d)
	if m.tok != "" {
		t.Fatal("not removed")
	}
}

// An error that isn't "no burner" is said as such, not taken for none running.
func TestStatusOtherError(t *testing.T) {
	dir, _ := os.MkdirTemp("/tmp", "bcli")
	defer os.RemoveAll(dir)
	// A burner listens, on a socket this user may not open: permission
	// denied, which isn't "nothing listens" on any system.
	ln, err := net.Listen("unix", api.Socket(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	os.Chmod(api.Socket(dir), 0)
	if os.Getuid() == 0 {
		t.Skip("root opens any socket")
	}
	var out, errOut bytes.Buffer
	d := Deps{Stdout: &out, Stderr: &errOut, Service: Service{Client: api.Dial(dir),
		Ledger: func() ([]ledger.Attempt, []ledger.Entry, error) { return nil, nil, nil }}}
	code := Run(context.Background(), []string{"status"}, d)
	if code != 1 || strings.Contains(out.String(), "isn't running") {
		t.Fatalf("exit %d: %s%s", code, out.String(), errOut.String())
	}
}

// While burner starts, status says it runs.
func TestStatusStarting(t *testing.T) {
	dir, _ := os.MkdirTemp("/tmp", "bcli")
	defer os.RemoveAll(dir)
	ln, _ := api.Listen(dir)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go api.Serve(ctx, ln, starting{running{}})
	var out bytes.Buffer
	d := Deps{Stdout: &out, Stderr: io.Discard, Service: Service{Client: api.Dial(dir)}}
	Run(context.Background(), []string{"status"}, d)
	if !strings.Contains(out.String(), "is starting") {
		t.Fatal(out.String())
	}
}

type starting struct{ running }

func (starting) Status() api.Status { return api.Status{Format: api.Format, Starting: true, PID: 5} }

// A runner image whose digest changed for the same release is said in status.
func TestStatusImageChanged(t *testing.T) {
	dir, _ := os.MkdirTemp("/tmp", "bcli")
	defer os.RemoveAll(dir)
	ln, _ := api.Listen(dir)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go api.Serve(ctx, ln, imageChanged{running{}})
	var out bytes.Buffer
	d := Deps{Stdout: &out, Stderr: io.Discard, Service: Service{Client: api.Dial(dir)}}
	Run(context.Background(), []string{"status"}, d)
	if !strings.Contains(out.String(), "GitHub gave this release's image another digest on ") ||
		!strings.Contains(out.String(), "; it was img-before.") {
		t.Fatal(out.String())
	}
}

type imageChanged struct{ running }

func (r imageChanged) Status() api.Status {
	s := r.running.Status()
	s.Runner.ImageWas, s.Runner.ImageChanged = "img-before", time.Now()
	return s
}
