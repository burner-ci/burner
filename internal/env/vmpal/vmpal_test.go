package vmpal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/burner-ci/burner/internal/disk"
	"github.com/burner-ci/burner/internal/env"
	"github.com/burner-ci/burner/internal/env/vmpal/vmpaltest"
)

var ctx = context.Background()

// tarball writes a runner file and returns it with its digest.
func tarball(t *testing.T, content string) Tarball {
	t.Helper()
	p := t.TempDir() + "/actions-runner.tar.gz"
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content))
	return Tarball{Path: p, SHA256: hex.EncodeToString(sum[:]), Version: "2.999.0"}
}

func source(tb Tarball) func(context.Context) (Tarball, error) {
	return func(context.Context) (Tarball, error) { return tb, nil }
}

const (
	tmplMac   = "golden-mac"
	tmplLinux = "golden-linux"
)

// rig is a fake VMPal with a template of each kind, the user's own VMs
// beside them, and an environment for kind.
func rig(t *testing.T, kind string, o ...func(*Options)) (*vmpaltest.Fake, *VMPal) {
	t.Helper()
	f := vmpaltest.New(t)
	f.Add(tmplMac, "macOS")
	f.Add(tmplLinux, "linux")
	f.Add("mine", "linux", func(m *vmpaltest.VM) { m.State = "suspended" })
	f.Add("my-mac", "macOS", func(m *vmpaltest.VM) { m.State = "suspended" })
	opts := Options{Kind: kind, CLI: f, MinFree: 20 * disk.GB, Free: func(string) (uint64, error) { return 100 * disk.GB, nil },
		Tarball: source(tarball(t, "the runner")), StopGrace: time.Second, EndCommands: f.EndCommands}
	for _, c := range o {
		c(&opts)
	}
	t.Cleanup(f.Clean)
	return f, New(opts)
}

func template(kind string) string {
	if kind == MacOS {
		return tmplMac
	}
	return tmplLinux
}

func TestReady(t *testing.T) {
	for _, kind := range []string{MacOS, Linux} {
		t.Run(kind, func(t *testing.T) {
			_, v := rig(t, kind)
			if err := v.Ready(ctx, template(kind)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Each thing section 9 asks of a template is its own failure, with the words
// and the remedy that go to the attention list.
func TestNotReady(t *testing.T) {
	tmpl := func(f *vmpaltest.Fake) *vmpaltest.VM { return f.VMs[0] }
	for _, tc := range []struct {
		name     string
		template string
		change   func(f *vmpaltest.Fake, o *Options)
		key      string
		cause    string
		remedy   string
	}{
		{"no template named", "", nil, "template", "no macos template is named", "[templates] macos"},
		{"no such VM", "no-such", nil, "template", `no VM named "no-such"`, "config.toml"},
		{"two of the name", tmplMac, func(f *vmpaltest.Fake, _ *Options) { f.Add(tmplMac, "macOS") }, "template", "2 VMs are named", "rename"},
		{"the other system", tmplLinux, nil, "template", "runs linux", "macOS VM"},
		{"running", tmplMac, func(f *vmpaltest.Fake, _ *Options) { tmpl(f).State = "running" }, "template", "is running", "vmpal stop " + tmplMac},
		{"suspended", tmplMac, func(f *vmpaltest.Fake, _ *Options) { tmpl(f).State = "suspended" }, "template", "is suspended", "vmpal stop"},
		{"tools behind", tmplMac, func(f *vmpaltest.Fake, _ *Options) { tmpl(f).Tools = "0.41" }, "tools", "(0.41) are behind VMPal's (0.42)", "vmpal start " + tmplMac + " --wait"},
		{"tools behind, by number", tmplMac, func(f *vmpaltest.Fake, _ *Options) { tmpl(f).Tools, tmpl(f).Latest = "0.9", "0.10" }, "tools", "behind", "vmpal start"},
		{"no tools", tmplMac, func(f *vmpaltest.Fake, _ *Options) { tmpl(f).Tools = "" }, "tools", "has no VMPal Tools", "reinstall-tools"},
		{"agent control off", tmplMac, func(f *vmpaltest.Fake, _ *Options) { tmpl(f).AgentControl = false }, "template", "agent control is off", "--agent-control on"},
		{"a full disk", tmplMac, func(_ *vmpaltest.Fake, o *Options) { o.Free = func(string) (uint64, error) { return 3 * disk.GB, nil } },
			"disk", "has 3.0 GB left, and a clone needs 20.0 GB", "free some room"},
		{"VMPal not answering", tmplMac, func(f *vmpaltest.Fake, _ *Options) { f.ListErr = true }, "vmpal", "VMPal doesn't answer", "open VMPal"},
		{"no runner to copy", tmplMac, func(_ *vmpaltest.Fake, o *Options) {
			o.Tarball = func(context.Context) (Tarball, error) { return Tarball{}, errors.New("GitHub is down") }
		}, "runner", "GitHub is down", "burner doctor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, v := rig(t, MacOS)
			if tc.change != nil {
				tc.change(f, &v.o)
			}
			err := v.Ready(ctx, tc.template)
			var nr *env.NotReady
			if !errors.As(err, &nr) {
				t.Fatalf("got %v, want a NotReady", err)
			}
			if nr.Key != tc.key || !strings.Contains(nr.Cause, tc.cause) || !strings.Contains(nr.Remedy, tc.remedy) {
				t.Fatalf("key %q, cause %q, remedy %q", nr.Key, nr.Cause, nr.Remedy)
			}
			if len(f.Did("clone"))+len(f.Did("start"))+len(f.Did("set"))+len(f.Did("delete")) != 0 {
				t.Fatal("Ready changed something")
			}
		})
	}
}

// A newer Tools version in the template than VMPal's isn't "behind".
func TestToolsAhead(t *testing.T) {
	f, v := rig(t, MacOS)
	f.VMs[0].Tools, f.VMs[0].Latest = "0.43", "0.42"
	if err := v.Ready(ctx, tmplMac); err != nil {
		t.Fatal(err)
	}
}

// Two macOS VMs running already (the user's, another tool's clone) isn't the
// template's fault and isn't an error to tell of: no room now.
func TestReadyNoRoomForMacOS(t *testing.T) {
	f, v := rig(t, MacOS)
	f.Add("theirs-1", "macOS", func(m *vmpaltest.VM) { m.State = "running" })
	if err := v.Ready(ctx, tmplMac); err != nil {
		t.Fatalf("one macOS VM running leaves a place: %v", err)
	}
	f.Add("theirs-2", "macOS", func(m *vmpaltest.VM) { m.State = "paused" }) // a paused one counts
	err := v.Ready(ctx, tmplMac)
	var nr *env.NotReady
	if !errors.Is(err, env.ErrNoRoom) || errors.As(err, &nr) {
		t.Fatalf("got %v, want ErrNoRoom and no attention item", err)
	}
	// Linux VMs have no such limit.
	_, lv := rig(t, Linux)
	if err := lv.Ready(ctx, tmplLinux); err != nil {
		t.Fatal(err)
	}
}

func mustCreate(t *testing.T, v *VMPal, kind, handle string) string {
	t.Helper()
	id, err := v.Create(ctx, template(kind), handle)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// Create clones the template, by the template's whole ID, and returns the
// clone's; the template is cloned and nothing more.
func TestCreate(t *testing.T) {
	f, v := rig(t, MacOS)
	tm := f.VMs[0]
	id := mustCreate(t, v, MacOS, "burner-macos-abcdefghij")
	c := f.ByID(id)
	if c == nil || c.Name != "burner-macos-abcdefghij" || c.State != "stopped" {
		t.Fatalf("clone %+v", c)
	}
	if cl := f.Did("clone"); len(cl) != 1 || cl[0][1] != tm.ID {
		t.Fatalf("clone calls: %v", cl)
	}
	if tm.State != "stopped" || len(f.Did("start"))+len(f.Did("set")) != 0 {
		t.Fatal("Create did more than clone")
	}
	if ok, err := v.Find(ctx, "burner-macos-abcdefghij"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, _ := v.Find(ctx, "burner-macos-zzzzzzzzzz"); ok {
		t.Fatal("found a handle that isn't there")
	}
}

// A clone that was asked for and failed says nothing of what was made: VMPal
// may still make it after its answer was lost, so "nothing made" isn't
// claimed, and the clone is left to the ledger's handle. Only what fails
// before VMPal is asked to clone made nothing.
func TestCreateFailures(t *testing.T) {
	f, v := rig(t, Linux)
	f.CloneErr = "“golden-linux” isn't shut down."
	if _, err := v.Create(ctx, tmplLinux, "burner-linux-vm-aaaaaaaaaa"); err == nil || errors.Is(err, env.ErrNothingMade) {
		t.Fatalf("a clone that failed: %v", err)
	}
	f.CloneErr, f.CloneLost = "", true
	_, err := v.Create(ctx, tmplLinux, "burner-linux-vm-bbbbbbbbbb")
	if err == nil || errors.Is(err, env.ErrNothingMade) {
		t.Fatalf("a clone whose answer was lost: %v", err)
	}
	if ok, _ := v.Find(ctx, "burner-linux-vm-bbbbbbbbbb"); !ok {
		t.Fatal("the lost clone isn't found by its handle")
	}
	// Destroyed without an ID: by its exact name, then its whole ID.
	if err := v.Destroy(ctx, "burner-linux-vm-bbbbbbbbbb", ""); err != nil {
		t.Fatal(err)
	}
	if ok, _ := v.Find(ctx, "burner-linux-vm-bbbbbbbbbb"); ok {
		t.Fatal("still there")
	}
	f.CloneLost = false
	if _, err := v.Create(ctx, "no-such", "burner-linux-vm-cccccccccc"); !errors.Is(err, env.ErrNothingMade) {
		t.Fatalf("no template: %v", err)
	}
	for _, h := range []string{"", "ABCD", "abcd1234", "burner", "-x", "burner-macos-" + strings.Repeat("a", 60)} {
		if _, err := v.Create(ctx, tmplLinux, h); err == nil {
			t.Errorf("handle %q taken", h)
		}
	}
}

// A handle that is a VM's name already isn't taken over: nothing of burner's
// was made, and Create says so, so that the ledger never settles the attempt
// by the handle, which would delete that VM by its name.
func TestCreateNameTaken(t *testing.T) {
	f, v := rig(t, Linux)
	f.Add("burner-linux-vm-dddddddddd", "linux")
	if _, err := v.Create(ctx, tmplLinux, "burner-linux-vm-dddddddddd"); !errors.Is(err, env.ErrNothingMade) {
		t.Fatalf("got %v", err)
	}
	if len(f.Did("clone")) != 0 {
		t.Fatal("cloned over a name that exists")
	}
}

// A clone VMPal answers for in words burner can't check isn't taken for
// made under another name or ID: it is left to the handle.
func TestCreateChecksTheAnswer(t *testing.T) {
	for i, reply := range []string{
		`not json`,
		`{"id":"abcd","name":"burner-linux-vm-aaaaaaaaa1"}`,
		`{"id":"00000000-0000-4000-8000-000000000000","name":"another-name"}`,
		`{"id":"$TEMPLATE","name":"burner-linux-vm-aaaaaaaaa3"}`,
	} {
		f, v := rig(t, Linux)
		f.CloneReply = reply
		h := fmt.Sprintf("burner-linux-vm-aaaaaaaaa%d", i)
		id, err := v.Create(ctx, tmplLinux, h)
		if err == nil || id != "" || errors.Is(err, env.ErrNothingMade) {
			t.Fatalf("%q: id %q, %v", reply, id, err)
		}
		// Made all the same: found by its handle, and destroyed by it.
		if ok, _ := v.Find(ctx, h); !ok {
			t.Fatalf("%q: the clone isn't found by its handle", reply)
		}
		if err := v.Destroy(ctx, h, ""); err != nil {
			t.Fatal(err)
		}
	}
}

// A template that already holds burner's folder (it was made from a clone):
// the runner isn't unpacked over it.
func TestStartRefusesAnExistingRunnerFolder(t *testing.T) {
	f, v := rig(t, Linux)
	f.VMs[1].Unpacked[RunnerDir] = true
	mustCreate(t, v, Linux, "burner-linux-vm-aaaaaaaaaa")
	if err := v.Start(ctx, "burner-linux-vm-aaaaaaaaaa"); err == nil || !strings.Contains(err.Error(), "exists already") {
		t.Fatalf("got %v", err)
	}
}

// Nothing but a whole ID or a handle of burner's own shape reaches VMPal.
func TestOnlyWholeIDsAndHandles(t *testing.T) {
	f, v := rig(t, Linux)
	n := len(f.Calls)
	// Not handles: a template's name and a user's VM's among them, which
	// have a handle's letters and hyphens and not its shape.
	for _, bad := range []string{"", "golden-linux", "mine", "my-mac", "ABCD1234", "0F61C812", "burner", "burner-macos", "Burner-x-1",
		"burner-linux-vm-short", "burner-x-" + strings.Repeat("a", 60), "x-burner-macos-aaaaaaaaaa"} {
		if _, err := v.info(ctx, bad); err == nil {
			t.Errorf("info took %q for a whole ID", bad)
		}
		if err := v.Destroy(ctx, bad, ""); err == nil {
			t.Errorf("Destroy took the handle %q", bad)
		}
		if _, err := v.Find(ctx, bad); err == nil {
			t.Errorf("Find took the handle %q", bad)
		}
		if err := v.Start(ctx, bad); err == nil {
			t.Errorf("Start took the handle %q", bad)
		}
		if _, err := v.Exec(ctx, bad, env.Command{Args: []string{"true"}}, io.Discard); err == nil {
			t.Errorf("Exec took the handle %q", bad)
		}
	}
	if len(f.Calls) != n {
		t.Fatalf("VMPal was asked: %v", f.Calls[n:])
	}
	// A VM named as a handle whose ID isn't one: left alone.
	f.Add("burner-linux-vm-bbbbbbbbbb", "linux", func(m *vmpaltest.VM) { m.ID = "abcd" })
	if err := v.Destroy(ctx, "burner-linux-vm-bbbbbbbbbb", ""); err == nil || !strings.Contains(err.Error(), "left alone") {
		t.Fatalf("got %v", err)
	}
	// Two VMs of a handle's name: neither is started or run in by name.
	f.Add("burner-linux-vm-cccccccccc", "linux")
	f.Add("burner-linux-vm-cccccccccc", "linux")
	if err := v.Start(ctx, "burner-linux-vm-cccccccccc"); err == nil {
		t.Fatal("one of two VMs of a name was started")
	}
	if len(f.Did("start"))+len(f.Did("delete"))+len(f.Did("set")) != 0 {
		t.Fatal("something was started, changed or deleted")
	}
}

// VMPal's own word for the two-VM limit is "no room", whatever its list
// shows (other tools' VMs aren't in it).
func TestStartNoRoomByItsWords(t *testing.T) {
	f, v := rig(t, MacOS)
	mustCreate(t, v, MacOS, "burner-macos-aaaaaaaaaa")
	f.StartErr = "Two macOS VMs are running already, as many as macOS allows. Stop or suspend one first."
	if err := v.Start(ctx, "burner-macos-aaaaaaaaaa"); !errors.Is(err, env.ErrNoRoom) {
		t.Fatalf("got %v", err)
	}
}

// What VMPal answers a refused input with never reaches an error: it may
// repeat the input, whole or in part.
func TestInputNeverInAnError(t *testing.T) {
	f, v := rig(t, Linux)
	mustCreate(t, v, Linux, "burner-linux-vm-aaaaaaaaaa")
	v.Start(ctx, "burner-linux-vm-aaaaaaaaaa")
	f.ToolReply = `{"isError":true,"text":"Couldn't run with env BURNER_IN=$IN (cut: the-one-job-secret-01234)"}`
	_, err := v.Exec(ctx, "burner-linux-vm-aaaaaaaaaa", env.Command{Args: []string{"cat"}, Stdin: strings.NewReader(secret)}, io.Discard)
	if !errors.Is(err, env.ErrNoExitCode) {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(err.Error(), "the-one-job") || strings.Contains(err.Error(), "BURNER_IN=") {
		t.Fatalf("VMPal's answer is in the error: %v", err)
	}
}

// Which processes are a clone's vmpal commands: the program named vmpal,
// exec, and the clone's whole ID, and nothing that only looks like it.
func TestExecOf(t *testing.T) {
	const id = "0F61C812-7AD1-457B-8D38-9F6148E3FFA6"
	for line, want := range map[string]int{
		"  812 /usr/local/bin/vmpal exec " + id + " --timeout 24h -- /bin/sh -c x": 812,
		"813 vmpal exec " + id:                                                        813,
		"814 /tmp/not-vmpal exec " + id + " -- x":                                     0,
		"815 /usr/local/bin/vmpal exec 0F61C812 -- x":                                 0,
		"816 /usr/local/bin/vmpal info " + id:                                         0,
		"817 /usr/local/bin/vmpal exec 00000000-0000-4000-8000-000000000000 -- " + id: 0,
		"818 /bin/sh -c /usr/local/bin/vmpal exec " + id:                              0,
		"1 /usr/local/bin/vmpal exec " + id:                                           0,
		"x /usr/local/bin/vmpal exec " + id:                                           0,
		"":                                                                            0,
	} {
		pid, ok := execOf(line, id)
		if (want == 0) == ok || pid != want {
			t.Errorf("%q: %d %v, want %d", line, pid, ok, want)
		}
	}
}

// Start takes this Mac's things out of the clone, never the template, starts
// it in the background, and copies the runner in, checked twice.
func TestStart(t *testing.T) {
	var said []string
	f, v := rig(t, MacOS, func(o *Options) {
		o.Logf = func(format string, a ...any) { said = append(said, fmt.Sprintf(format, a...)) }
	})
	tm := f.VMs[0]
	tm.Shared, tm.Forwards, tm.LocalNetwork, tm.Clipboard = []string{"docs"}, []int{8080}, "on", true
	id := mustCreate(t, v, MacOS, "burner-macos-abcdefghij")
	if err := v.Start(ctx, "burner-macos-abcdefghij"); err != nil {
		t.Fatal(err)
	}
	c := f.ByID(id)
	if c.State != "running" || len(c.Shared) != 0 || len(c.Forwards) != 0 || c.LocalNetwork != "off" || c.Clipboard {
		t.Fatalf("the clone: %+v", c)
	}
	if len(tm.Shared) != 1 || tm.LocalNetwork != "on" || !tm.Clipboard || tm.State != "stopped" {
		t.Fatalf("the template was changed: %+v", tm)
	}
	for _, s := range f.Did("set") {
		if s[1] != id {
			t.Fatalf("set on %s, not the clone", s[1])
		}
	}
	st := f.Did("start")
	if len(st) != 1 || st[0][1] != id || !slices.Contains(st[0], "--background") || !slices.Contains(st[0], "--wait") {
		t.Fatalf("start: %v", st)
	}
	if !c.Unpacked[RunnerDir] || len(c.Files) != 0 {
		t.Fatalf("the runner wasn't unpacked in %s: %+v", RunnerDir, c)
	}
	if len(said) != 1 || !strings.Contains(said[0], "copied in") || !strings.Contains(said[0], "2.999.0") {
		t.Fatalf("the times weren't said: %q", said)
	}
}

// A runner file that isn't the one GitHub's digest names never reaches a
// clone; one changed on the way is refused in the clone.
func TestRunnerDigest(t *testing.T) {
	tb := tarball(t, "the runner")
	f, v := rig(t, Linux, func(o *Options) { o.Tarball = source(tb) })
	mustCreate(t, v, Linux, "burner-linux-vm-aaaaaaaaaa")
	os.WriteFile(tb.Path, []byte("something else"), 0o600)
	err := v.Start(ctx, "burner-linux-vm-aaaaaaaaaa")
	if err == nil || !strings.Contains(err.Error(), "not GitHub's") {
		t.Fatalf("got %v", err)
	}
	if len(f.Did("cp")) != 0 {
		t.Fatal("a file with the wrong digest was copied")
	}
	// Right on this machine, changed in the clone.
	os.WriteFile(tb.Path, []byte("the runner"), 0o600)
	mustCreate(t, v, Linux, "burner-linux-vm-bbbbbbbbbb")
	// The fake's copy lands, then is changed before the check.
	orig := v.o.CLI
	v.o.CLI = cliFunc(func(ctx context.Context, args []string, e []string, in io.Reader, out, errw io.Writer) (int, error) {
		code, err := orig.Run(ctx, args, e, in, out, errw)
		if args[0] == "cp" {
			f.Mu.Lock()
			for _, m := range f.VMs {
				for k := range m.Files {
					m.Files[k] = "tampered"
				}
			}
			f.Mu.Unlock()
		}
		return code, err
	})
	err = v.Start(ctx, "burner-linux-vm-bbbbbbbbbb")
	if err == nil || !strings.Contains(err.Error(), "checking and unpacking") {
		t.Fatalf("got %v", err)
	}
	for _, m := range f.VMs {
		if m.Unpacked[RunnerDir] {
			t.Fatal("a runner that failed its check was unpacked")
		}
	}
}

type cliFunc func(ctx context.Context, args []string, env []string, stdin io.Reader, stdout, stderr io.Writer) (int, error)

func (c cliFunc) Run(ctx context.Context, args []string, env []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	return c(ctx, args, env, stdin, stdout, stderr)
}

// A start refused because the Mac runs two macOS VMs already is "no room":
// by VMPal's own words, or by what its list shows.
func TestStartNoRoom(t *testing.T) {
	f, v := rig(t, MacOS)
	mustCreate(t, v, MacOS, "burner-macos-aaaaaaaaaa")
	f.Add("theirs-1", "macOS", func(m *vmpaltest.VM) { m.State = "running" })
	f.Add("theirs-2", "macOS", func(m *vmpaltest.VM) { m.State = "running" })
	if err := v.Start(ctx, "burner-macos-aaaaaaaaaa"); !errors.Is(err, env.ErrNoRoom) {
		t.Fatalf("got %v", err)
	}
	// Other words (another app's VMs hold the places), and the list shows two.
	f.StartErr = "The virtual machine couldn't start."
	if err := v.Start(ctx, "burner-macos-aaaaaaaaaa"); !errors.Is(err, env.ErrNoRoom) {
		t.Fatalf("got %v", err)
	}
	// A start that fails with room left is an error.
	f.VMs = slices.DeleteFunc(f.VMs, func(m *vmpaltest.VM) bool { return strings.HasPrefix(m.Name, "theirs") })
	if err := v.Start(ctx, "burner-macos-aaaaaaaaaa"); err == nil || errors.Is(err, env.ErrNoRoom) {
		t.Fatalf("got %v", err)
	}
	// Nothing was left running, and the clone is destroyed like any other.
	if err := v.Destroy(ctx, "burner-macos-aaaaaaaaaa", ""); err != nil {
		t.Fatal(err)
	}
	// A Linux VM's failed start is never "no room".
	_, lv := rig(t, Linux)
	lf := lv.o.CLI.(*vmpaltest.Fake)
	mustCreate(t, lv, Linux, "burner-linux-vm-aaaaaaaaaa")
	lf.StartErr = "Two macOS VMs are running already"
	if err := lv.Start(ctx, "burner-linux-vm-aaaaaaaaaa"); err == nil || errors.Is(err, env.ErrNoRoom) {
		t.Fatalf("got %v", err)
	}
}

const secret = "the-one-job-secret-0123456789"

// A command's standard input reaches it, and on this Mac passes on vmpal's
// standard input only: on no command line and in no environment.
func TestExecStdin(t *testing.T) {
	f, v := rig(t, MacOS)
	id := mustCreate(t, v, MacOS, "burner-macos-aaaaaaaaaa")
	if err := v.Start(ctx, "burner-macos-aaaaaaaaaa"); err != nil {
		t.Fatal(err)
	}
	var got, gotCwd string
	var gotArgs []string
	f.Command = func(_ context.Context, m *vmpaltest.VM, _ bool, cwd string, _ []string, stdin string, args []string, out io.Writer) int {
		got, gotCwd, gotArgs = stdin, cwd, args
		for name := range m.Files {
			if strings.HasPrefix(name, ".burner-in-") {
				t.Errorf("the input's file is still in the clone as the command runs: %s", name)
			}
		}
		fmt.Fprintln(out, "Listening for Jobs")
		return 7
	}
	var out bytes.Buffer
	code, err := v.Exec(ctx, "burner-macos-aaaaaaaaaa", env.Command{Args: []string{"/bin/zsh", "-lc", "read x; exec ./run.sh"},
		Dir: RunnerDir, Stdin: strings.NewReader(secret + "\n")}, &out)
	if err != nil || code != 7 {
		t.Fatal(code, err)
	}
	if got != secret+"\n" || gotCwd != RunnerDir || !slices.Equal(gotArgs, []string{"/bin/zsh", "-lc", "read x; exec ./run.sh"}) {
		t.Fatalf("the command got stdin %q, cwd %q, args %q", got, gotCwd, gotArgs)
	}
	if out.String() != "Listening for Jobs\n" {
		t.Fatalf("output %q", out.String())
	}
	if strings.Contains(f.Everything(false), secret) {
		t.Fatal("the secret is in a command line or an environment given to vmpal")
	}
	if !strings.Contains(f.Everything(true), secret) {
		t.Fatal("the secret never reached vmpal at all")
	}
	for _, e := range f.Did("exec") {
		if e[1] != id {
			t.Fatalf("exec on %s, not the clone", e[1])
		}
	}
}

// An environment variable goes by its name: its value is in vmpal's
// environment, not its arguments.
func TestExecEnv(t *testing.T) {
	f, v := rig(t, Linux)
	mustCreate(t, v, Linux, "burner-linux-vm-aaaaaaaaaa")
	v.Start(ctx, "burner-linux-vm-aaaaaaaaaa")
	var gotEnv []string
	f.Command = func(_ context.Context, _ *vmpaltest.VM, admin bool, _ string, e []string, _ string, _ []string, _ io.Writer) int {
		gotEnv = e
		if !admin {
			t.Error("root wasn't asked for")
		}
		return 0
	}
	if _, err := v.Exec(ctx, "burner-linux-vm-aaaaaaaaaa", env.Command{Args: []string{"true"}, User: "root",
		Env: map[string]string{"TOKEN": "s3cret"}}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(gotEnv, "TOKEN=s3cret") {
		t.Fatalf("env %v", gotEnv)
	}
	for _, e := range f.Did("exec") {
		if strings.Contains(strings.Join(e, " "), "s3cret") {
			t.Fatal("the value is on vmpal's command line")
		}
	}
	for _, bad := range []string{"PATH", "A B", "HOME"} {
		if _, err := v.Exec(ctx, "burner-linux-vm-aaaaaaaaaa", env.Command{Args: []string{"true"}, Env: map[string]string{bad: "x"}}, io.Discard); err == nil {
			t.Errorf("the name %q was taken", bad)
		}
	}
	if _, err := v.Exec(ctx, "burner-linux-vm-aaaaaaaaaa", env.Command{Args: []string{"true"}, User: "someone"}, io.Discard); err == nil {
		t.Error("another account was taken")
	}
}

// What VMPal can't run, or loses, is the instance's failure, not an exit code.
func TestExecNoExitCode(t *testing.T) {
	f, v := rig(t, Linux)
	mustCreate(t, v, Linux, "burner-linux-vm-aaaaaaaaaa")
	// Not started: vmpal exits 125.
	if _, err := v.Exec(ctx, "burner-linux-vm-aaaaaaaaaa", env.Command{Args: []string{"true"}}, io.Discard); !errors.Is(err, env.ErrNoExitCode) {
		t.Fatalf("got %v", err)
	}
	if _, err := v.Exec(ctx, "burner-linux-vm-zzzzzzzzzz", env.Command{Args: []string{"true"}}, io.Discard); !errors.Is(err, env.ErrNoExitCode) {
		t.Fatalf("no such instance: %v", err)
	}
	v.Start(ctx, "burner-linux-vm-aaaaaaaaaa")
	f.Command = func(context.Context, *vmpaltest.VM, bool, string, []string, string, []string, io.Writer) int {
		return 124
	}
	if _, err := v.Exec(ctx, "burner-linux-vm-aaaaaaaaaa", env.Command{Args: []string{"true"}}, io.Discard); !errors.Is(err, env.ErrNoExitCode) {
		t.Fatalf("a timeout: %v", err)
	}
	// Input that can't be delivered: the command isn't run.
	ran := false
	f.Command = func(context.Context, *vmpaltest.VM, bool, string, []string, string, []string, io.Writer) int {
		ran = true
		return 0
	}
	f.VMs[len(f.VMs)-1].State = "paused"
	if _, err := v.Exec(ctx, "burner-linux-vm-aaaaaaaaaa", env.Command{Args: []string{"cat"}, Stdin: strings.NewReader(secret)}, io.Discard); !errors.Is(err, env.ErrNoExitCode) || ran {
		t.Fatalf("got %v, ran %v", err, ran)
	} else if strings.Contains(err.Error(), secret) {
		t.Fatal("the input is in the error")
	}
}

// A cancelled Exec ends the vmpal command; the runner, started apart from
// it, is interrupted and ends by itself, and Exec waits for that: it then
// has ended its job and told GitHub. No second command is run beside the
// first, which a macOS VM wouldn't take.
func TestExecCancelInterruptsTheRunner(t *testing.T) {
	for _, kind := range []string{MacOS, Linux} {
		t.Run(kind, func(t *testing.T) {
			f, v := rig(t, kind, func(o *Options) { o.StopGrace = 5 * time.Second })
			h := "burner-" + kind + "-aaaaaaaaaa"
			id := mustCreate(t, v, kind, h)
			if err := v.Start(ctx, h); err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var order []string
			running, asked := make(chan struct{}), make(chan struct{})
			f.Command = func(c context.Context, _ *vmpaltest.VM, _ bool, _ string, _ []string, _ string, _ []string, _ io.Writer) int {
				close(running)
				select {
				case <-asked: // the runner, interrupted, ends its job and exits
					time.Sleep(50 * time.Millisecond)
					mu.Lock()
					order = append(order, "ended by itself")
					mu.Unlock()
					return 0
				case <-c.Done():
					mu.Lock()
					order = append(order, "went with its VM")
					mu.Unlock()
					return 143
				}
			}
			f.OnStop = func(*vmpaltest.VM) {
				mu.Lock()
				order = append(order, "interrupted")
				mu.Unlock()
				close(asked)
			}
			cctx, cancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			began := time.Now()
			go func() {
				_, err := v.Exec(cctx, h, env.Command{Args: []string{"run"}}, io.Discard)
				done <- err
			}()
			<-running
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			// Exec returned only once the runner had ended.
			if !slices.Equal(order, []string{"interrupted", "ended by itself"}) {
				t.Fatalf("order %v", order)
			}
			if !slices.Equal(f.Stops, []string{id}) {
				t.Fatalf("stops %v", f.Stops)
			}
			if took := time.Since(began); took > 3*time.Second {
				t.Fatalf("a runner that ended at once was waited for %s", took)
			}
		})
	}
}

// A runner that doesn't end when interrupted is waited for StopGrace, and no
// longer; its clone's delete is what ends it.
func TestExecCancelWaitsStopGrace(t *testing.T) {
	f, v := rig(t, MacOS, func(o *Options) { o.StopGrace = 1200 * time.Millisecond })
	id := mustCreate(t, v, MacOS, "burner-macos-aaaaaaaaaa")
	v.Start(ctx, "burner-macos-aaaaaaaaaa")
	running, ended := make(chan struct{}), make(chan struct{})
	f.Command = func(c context.Context, _ *vmpaltest.VM, _ bool, _ string, _ []string, _ string, _ []string, _ io.Writer) int {
		close(running)
		<-c.Done() // only its VM going ends it
		close(ended)
		return 137
	}
	cctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		_, err := v.Exec(cctx, "burner-macos-aaaaaaaaaa", env.Command{Args: []string{"run"}}, io.Discard)
		done <- err
	}()
	<-running
	began := time.Now()
	cancel()
	<-done
	if took := time.Since(began); took < 1100*time.Millisecond || took > 5*time.Second {
		t.Fatalf("waited %s", took)
	}
	if len(f.Stops) != 1 {
		t.Fatalf("interrupted %d times", len(f.Stops))
	}
	// Destroyed after: the runner goes with its VM, and isn't sent a second
	// interrupt.
	if err := v.Destroy(ctx, "burner-macos-aaaaaaaaaa", id); err != nil {
		t.Fatal(err)
	}
	<-ended
	if len(f.Stops) != 1 {
		t.Fatalf("interrupted %d times", len(f.Stops))
	}
}

// Destroy deletes by the whole ID the ledger recorded, for good, and nothing
// else: not a VM that got the clone's name, not a VM under another name.
func TestDestroy(t *testing.T) {
	f, v := rig(t, MacOS)
	before := f.Names()
	id := mustCreate(t, v, MacOS, "burner-macos-aaaaaaaaaa")
	v.Start(ctx, "burner-macos-aaaaaaaaaa")
	if err := v.Destroy(ctx, "burner-macos-aaaaaaaaaa", id); err != nil {
		t.Fatal(err)
	}
	d := f.Did("delete")
	if len(d) != 1 || !slices.Equal(d[0], []string{"delete", id, "--force", "--permanently"}) {
		t.Fatalf("delete: %v", d)
	}
	if len(f.Stops) != 0 {
		t.Fatalf("a clone that ran no runner had one interrupted: %v", f.Stops)
	}
	if !slices.Equal(f.Names(), before) {
		t.Fatalf("VMs before %v, after %v", before, f.Names())
	}
	// Gone already: forgotten, and nothing is asked of VMPal but its list.
	if err := v.Destroy(ctx, "burner-macos-aaaaaaaaaa", id); err != nil {
		t.Fatal(err)
	}
	if len(f.Did("delete")) != 1 {
		t.Fatal("deleted again")
	}
}

func TestDestroyLeavesOthersAlone(t *testing.T) {
	f, v := rig(t, Linux)
	tm := f.VMs[1]
	mine := f.VMs[2]
	// The ledger's ID is a VM now named otherwise (renamed by its user).
	id := mustCreate(t, v, Linux, "burner-linux-vm-aaaaaaaaaa")
	f.ByID(id).Name = "kept-by-me"
	if err := v.Destroy(ctx, "burner-linux-vm-aaaaaaaaaa", id); err == nil || !strings.Contains(err.Error(), "left alone") {
		t.Fatalf("got %v", err)
	}
	// An ID the ledger never had right: the template's, the user's VM's.
	for _, other := range []*vmpaltest.VM{tm, mine} {
		if err := v.Destroy(ctx, "burner-linux-vm-aaaaaaaaaa", other.ID); err == nil {
			t.Fatalf("destroyed %s by an ID that isn't the handle's", other.Name)
		}
	}
	// Not a whole ID: nothing is asked of VMPal with it.
	for _, part := range []string{id[:8], "golden-linux", "mine", strings.ToLower(id)} {
		if err := v.Destroy(ctx, "burner-linux-vm-aaaaaaaaaa", part); err == nil {
			t.Fatalf("took %q for an ID", part)
		}
	}
	// A gone ID isn't made up for by a VM that has the handle's name.
	f.Add("burner-linux-vm-bbbbbbbbbb", "linux")
	if err := v.Destroy(ctx, "burner-linux-vm-bbbbbbbbbb", vmpaltest.NewID()); err != nil {
		t.Fatal(err)
	}
	// Two VMs of the handle's name, and no ID: neither is ours for sure.
	f.Add("burner-linux-vm-bbbbbbbbbb", "linux")
	if err := v.Destroy(ctx, "burner-linux-vm-bbbbbbbbbb", ""); err == nil || !strings.Contains(err.Error(), "left alone") {
		t.Fatalf("got %v", err)
	}
	if len(f.Did("delete")) != 0 {
		t.Fatalf("something was deleted: %v", f.Did("delete"))
	}
	if n := len(f.Names()); n != 4+1+2 {
		t.Fatalf("%d VMs left: %v", n, f.Names())
	}
}

// A delete VMPal says it did, with the clone still listed, isn't done.
func TestDestroyChecksItIsGone(t *testing.T) {
	f, v := rig(t, Linux)
	id := mustCreate(t, v, Linux, "burner-linux-vm-aaaaaaaaaa")
	f.DeleteFails = true
	if err := v.Destroy(ctx, "burner-linux-vm-aaaaaaaaaa", id); err == nil || !strings.Contains(err.Error(), "still lists it") {
		t.Fatalf("got %v", err)
	}
	f.DeleteFails = false
	if err := v.Destroy(ctx, "burner-linux-vm-aaaaaaaaaa", id); err != nil {
		t.Fatal(err)
	}
	// VMPal not answering: owed, not gone.
	id = mustCreate(t, v, Linux, "burner-linux-vm-bbbbbbbbbb")
	f.ListErr = true
	if err := v.Destroy(ctx, "burner-linux-vm-bbbbbbbbbb", id); err == nil {
		t.Fatal("VMPal not answering was taken for gone")
	}
	if _, err := v.Find(ctx, "burner-linux-vm-bbbbbbbbbb"); err == nil {
		t.Fatal("VMPal not answering was taken for not found")
	}
}

// What doctor asks: whether VMPal answers, and nothing more.
func TestAnswers(t *testing.T) {
	f, v := rig(t, MacOS)
	if err := v.Answers(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.Calls) != 1 || f.Calls[0].Args[0] != "list" {
		t.Fatalf("asked %v", f.Calls)
	}
	f.ListErr = true
	if err := v.Answers(ctx); err == nil {
		t.Fatal("a VMPal that doesn't answer was taken for one that does")
	}
}

func TestProfile(t *testing.T) {
	_, m := rig(t, MacOS)
	p, _ := m.Profile(tmplMac)
	if p.OS != "macOS" || p.Pool != MacOS || !slices.Equal(p.Shell, []string{"/bin/zsh", "-lc"}) || p.RunnerDir != RunnerDir {
		t.Fatalf("%+v", p)
	}
	_, l := rig(t, Linux)
	p, _ = l.Profile(tmplLinux)
	if p.OS != "Linux" || p.Pool != Linux || !slices.Equal(p.Shell, []string{"/bin/bash", "-lc"}) {
		t.Fatalf("%+v", p)
	}
}

// The checks read each line a clone prints, and a check that fails says so.
func TestCheckClone(t *testing.T) {
	f, v := rig(t, Linux)
	mustCreate(t, v, Linux, "burner-linux-vm-aaaaaaaaaa")
	v.Start(ctx, "burner-linux-vm-aaaaaaaaaa")
	f.Command = func(_ context.Context, _ *vmpaltest.VM, _ bool, _ string, _ []string, _ string, args []string, out io.Writer) int {
		if args[0] != "/bin/bash" || args[1] != "-lc" || !strings.Contains(args[2], "docker version") {
			t.Errorf("the checks ran as %q", args[:2])
		}
		fmt.Fprint(out, "ok\tdocker\tDocker 29 answers\nbad\tno keys\t2 private SSH keys\nnoise\n")
		return 0
	}
	rs, err := v.CheckClone(ctx, "burner-linux-vm-aaaaaaaaaa")
	if err != nil || len(rs) != 2 || !rs[0].OK || rs[1].OK || rs[1].Name != "no keys" {
		t.Fatalf("%+v %v", rs, err)
	}
	f.Command = func(context.Context, *vmpaltest.VM, bool, string, []string, string, []string, io.Writer) int {
		return 3
	}
	if _, err := v.CheckClone(ctx, "burner-linux-vm-aaaaaaaaaa"); err == nil {
		t.Fatal("checks that printed nothing passed")
	}
}

func TestTemplateSettings(t *testing.T) {
	f, v := rig(t, MacOS)
	rs, err := v.TemplateSettings(ctx, tmplMac)
	if err != nil || len(rs) != 4 {
		t.Fatal(rs, err)
	}
	for _, r := range rs {
		if !r.OK {
			t.Errorf("%s: %s", r.Name, r.Detail)
		}
	}
	f.VMs[0].Shared, f.VMs[0].Clipboard = []string{"x"}, true
	rs, _ = v.TemplateSettings(ctx, tmplMac)
	if rs[0].OK || rs[2].OK {
		t.Fatalf("%+v", rs)
	}
	if len(f.Did("set")) != 0 {
		t.Fatal("the check changed a setting")
	}
}

// A clone whose runner still runs (the burner that started it was killed, and
// its vmpal command still runs on this machine) has that command ended, and
// its runner interrupted and waited for, before it is deleted: the runner
// then tells GitHub its job ended.
func TestDestroyInterruptsARunningRunnerFirst(t *testing.T) {
	for _, kind := range []string{MacOS, Linux} {
		t.Run(kind, func(t *testing.T) {
			f, v := rig(t, kind, func(o *Options) { o.StopGrace = 5 * time.Second })
			h := "burner-" + kind + "-aaaaaaaaaa"
			id := mustCreate(t, v, kind, h)
			v.Start(ctx, h)
			running, asked, ended := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var endedBeforeDelete bool
			f.Command = func(c context.Context, _ *vmpaltest.VM, _ bool, _ string, _ []string, _ string, _ []string, _ io.Writer) int {
				close(running)
				select {
				case <-asked:
					f.Mu.Lock()
					endedBeforeDelete = f.ByID(id) != nil
					f.Mu.Unlock()
				case <-c.Done():
				}
				close(ended)
				return 0
			}
			f.OnStop = func(*vmpaltest.VM) { close(asked) }
			// The killed burner's command: nobody holds it any more.
			go v.Exec(context.Background(), h, env.Command{Args: []string{"run"}}, io.Discard)
			<-running
			// Another burner, which knows the clone by the ledger alone.
			other := New(Options{Kind: kind, CLI: f, StopGrace: 5 * time.Second, EndCommands: f.EndCommands})
			began := time.Now()
			if err := other.Destroy(ctx, h, id); err != nil {
				t.Fatal(err)
			}
			<-ended
			if !slices.Equal(f.Stops, []string{id}) || !endedBeforeDelete {
				t.Fatalf("the runner wasn't interrupted before its clone went: stops %v, ended before the delete: %v", f.Stops, endedBeforeDelete)
			}
			if took := time.Since(began); took > 3*time.Second {
				t.Fatalf("a runner that ended at once was waited for %s", took)
			}
			if f.ByID(id) != nil {
				t.Fatal("the clone is still there")
			}
		})
	}
}

// A runner that lives on with no command around it and no guard that worked
// is interrupted by burner's own command, once, and waited for StopGrace.
func TestDestroyInterruptsAnOrphanRunner(t *testing.T) {
	f, v := rig(t, MacOS, func(o *Options) { o.StopGrace = 1200 * time.Millisecond })
	id := mustCreate(t, v, MacOS, "burner-macos-aaaaaaaaaa")
	v.Start(ctx, "burner-macos-aaaaaaaaaa")
	f.ByID(id).Orphan = true
	began := time.Now()
	if err := v.Destroy(ctx, "burner-macos-aaaaaaaaaa", id); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.Stops, []string{id}) {
		t.Fatalf("stops %v", f.Stops)
	}
	if took := time.Since(began); took < 1100*time.Millisecond || took > 5*time.Second {
		t.Fatalf("a runner that didn't end was waited for %s", took)
	}
}
