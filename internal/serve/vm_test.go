package serve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/burner-ci/burner/internal/api"
	"github.com/burner-ci/burner/internal/config"
	"github.com/burner-ci/burner/internal/env/vmpal"
	"github.com/burner-ci/burner/internal/env/vmpal/vmpaltest"
	"github.com/burner-ci/burner/internal/forge/github"
	"github.com/burner-ci/burner/internal/ledger"
)

type oneTarball struct{ t vmpal.Tarball }

func (o oneTarball) tarballFor(string) (vmpal.Tarball, error) { return o.t, nil }

// vmRig is a Mac with a fake VMPal holding a macOS template, a ledger, and
// settings that name the template.
func vmRig(t *testing.T) (*vmpaltest.Fake, *config.Settings, *ledger.Ledger, ledger.Settlers, Tarballs) {
	t.Helper()
	old := hostOS
	hostOS = "darwin"
	t.Cleanup(func() { hostOS = old })
	f := vmpaltest.New(t)
	f.Add("golden-mac", "macOS")
	f.Add("someone-elses", "macOS", func(m *vmpaltest.VM) { m.State = "suspended" })
	t.Cleanup(f.Clean)
	self, err := ledger.Self()
	if err != nil {
		t.Fatal(err)
	}
	l, err := ledger.Init(t.TempDir(), ledger.Options{Self: self})
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "runner.tgz")
	os.WriteFile(p, []byte("the runner"), 0o600)
	sum := sha256.Sum256([]byte("the runner"))
	zero := 0
	settings := &config.Settings{Templates: config.Templates{MacOS: "golden-mac"}, Disk: config.Disk{MacOSVMs: &zero}}
	return f, settings, l, Settlers(nil, VMSettler(f, nil), github.NewForge()), oneTarball{vmpal.Tarball{Path: p, SHA256: hex.EncodeToString(sum[:]), Version: "2.999.0"}}
}

func find(cs []api.Check, name string) (api.Check, bool) {
	for _, c := range cs {
		if c.Name == name {
			return c, true
		}
	}
	return api.Check{}, false
}

// env check clones the template through the ledger, runs the template checks
// in the clone, and deletes it: each check is a line, and nothing is left.
func TestVMChecksInAClone(t *testing.T) {
	f, settings, l, settlers, src := vmRig(t)
	before := f.Names()
	var handle string
	f.Command = func(_ context.Context, m *vmpaltest.VM, _ bool, _ string, _ []string, _ string, args []string, out io.Writer) int {
		if len(args) < 2 || args[1] != "-lc" {
			return 0 // what burner sets in a clone before the checks
		}
		handle = m.Name
		if all, _ := l.Attempts(); len(all) != 1 || all[0].Handle != m.Name || all[0].InstanceID != m.ID || all[0].Pool != "macos" {
			t.Errorf("the clone isn't the ledger's: %+v", all)
		}
		if !m.Unpacked[vmpal.RunnerDir] {
			t.Error("the runner wasn't copied in before the checks")
		}
		fmt.Fprint(out, "ok\tXcode runs\tXcode 26.1\nbad\tno keys\t1 private SSH keys in ~/.ssh\n")
		return 0
	}
	cs := vmChecks(context.Background(), config.EnvMacOS, settings, f, src, l, settlers, true)
	if c, ok := find(cs, "macos"); !ok || !c.OK || !strings.Contains(c.Detail, `the template "golden-mac" is there`) {
		t.Fatalf("%+v", cs)
	}
	if c, ok := find(cs, "macos: Xcode runs"); !ok || !c.OK {
		t.Fatalf("%+v", cs)
	}
	if c, ok := find(cs, "macos: no keys"); !ok || c.OK {
		t.Fatalf("a check that failed in the clone passed: %+v", cs)
	}
	if c, ok := find(cs, "macos: clipboard off"); !ok || !c.OK {
		t.Fatalf("%+v", cs)
	}
	if c, ok := find(cs, "macos in a clone"); !ok || !c.OK || !strings.Contains(c.Detail, "deleted") {
		t.Fatalf("%+v", cs)
	}
	if !strings.HasPrefix(handle, "burner-check-macos-") {
		t.Fatalf("the clone was named %q", handle)
	}
	if got := f.Names(); strings.Join(got, ",") != strings.Join(before, ",") {
		t.Fatalf("VMs before %v, after %v", before, got)
	}
	if all, _ := l.Attempts(); len(all) != 0 {
		t.Fatalf("left in the ledger: %+v", all)
	}
	if h, _, _ := l.History(5); len(h) != 1 || h[0].Outcome != "env check" {
		t.Fatalf("history: %+v", h)
	}
	for _, c := range f.Did("start") {
		if m := f.ByID(c[1]); m != nil && m.Name == "golden-mac" {
			t.Fatal("the template was started")
		}
	}
}

// A template that isn't ready is said with its remedy, and no clone is made;
// one that isn't set up, or isn't this machine's, isn't an error.
func TestVMChecksWithoutAClone(t *testing.T) {
	f, settings, l, settlers, src := vmRig(t)
	f.VMs[0].Tools = "0.41"
	cs := vmChecks(context.Background(), config.EnvMacOS, settings, f, src, l, settlers, true)
	if len(cs) != 1 || cs[0].OK || !strings.Contains(cs[0].Detail, "are behind VMPal's") || !strings.Contains(cs[0].Detail, "vmpal start golden-mac --wait") {
		t.Fatalf("%+v", cs)
	}
	f.VMs[0].Tools = "0.42"
	// The pool's place is a job's: checked without a clone, and said.
	a, err := l.Begin(ledger.Spec{Forge: "github", Repo: "o/r", Queue: "q", Label: "burner-macos", Pool: "macos", Backend: "vmpal",
		Template: "golden-mac", HandlePrefix: "burner-macos"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	cs = vmChecks(context.Background(), config.EnvMacOS, settings, f, src, l, settlers, true)
	if c, ok := find(cs, "macos in a clone"); !ok || !c.OK || !strings.Contains(c.Detail, "places are taken by jobs") {
		t.Fatalf("%+v", cs)
	}
	if all, _ := l.Attempts(); len(all) != 1 || all[0].ID != a.ID {
		t.Fatalf("the ledger: %+v", all)
	}
	if len(f.Did("clone")) != 0 {
		t.Fatal("a clone was made")
	}
	// Two macOS VMs run already: no room, not an error.
	f.Add("x1", "macOS", func(m *vmpaltest.VM) { m.State = "running" })
	f.Add("x2", "macOS", func(m *vmpaltest.VM) { m.State = "running" })
	cs = vmChecks(context.Background(), config.EnvMacOS, settings, f, src, l, settlers, true)
	if len(cs) != 1 || !cs[0].OK || !strings.Contains(cs[0].Detail, "no room for a clone now") {
		t.Fatalf("%+v", cs)
	}
	// No template named: an error only when a repo is served on it.
	none := &config.Settings{}
	if cs := vmChecks(context.Background(), config.EnvMacOS, none, f, src, l, settlers, false); len(cs) != 1 || !cs[0].OK || !strings.Contains(cs[0].Detail, "not set up") {
		t.Fatalf("%+v", cs)
	}
	if cs := vmChecks(context.Background(), config.EnvMacOS, none, f, src, l, settlers, true); len(cs) != 1 || cs[0].OK || !strings.Contains(cs[0].Detail, "[templates] macos") {
		t.Fatalf("%+v", cs)
	}
	// No vmpal command: wrong only where VM jobs are wanted.
	if cs := vmChecks(context.Background(), config.EnvMacOS, settings, nil, src, l, settlers, true); len(cs) != 1 || cs[0].OK {
		t.Fatalf("%+v", cs)
	}
	if cs := vmChecks(context.Background(), config.EnvMacOS, none, nil, src, l, settlers, false); len(cs) != 1 || !cs[0].OK {
		t.Fatalf("%+v", cs)
	}
	hostOS = "linux"
	if cs := vmChecks(context.Background(), config.EnvMacOS, settings, f, src, l, settlers, true); len(cs) != 1 || !cs[0].OK || !strings.Contains(cs[0].Detail, "need a Mac") {
		t.Fatalf("%+v", cs)
	}
}

// A check cut short leaves its clone to the ledger, which a later recovery
// deletes by its ID.
func TestVMCheckCutShortIsRecovered(t *testing.T) {
	f, settings, l, settlers, src := vmRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	asked := make(chan struct{})
	f.OnStop = func(*vmpaltest.VM) { close(asked) }
	f.Command = func(c context.Context, _ *vmpaltest.VM, _ bool, _ string, _ []string, _ string, args []string, _ io.Writer) int {
		if len(args) < 2 || args[1] != "-lc" {
			return 0
		}
		cancel()
		select {
		case <-asked:
		case <-c.Done():
		}
		return 143
	}
	cs := vmChecks(ctx, config.EnvMacOS, settings, f, src, l, settlers, true)
	if c, ok := find(cs, "macos in a clone"); !ok || c.OK {
		t.Fatalf("%+v", cs)
	}
	// Settled as the check ended, its context cancelled or not.
	if all, _ := l.Attempts(); len(all) != 0 {
		t.Fatalf("left in the ledger: %+v", all)
	}
	if n := len(f.Names()); n != 2 {
		t.Fatalf("%d VMs left: %v", n, f.Names())
	}
}

func TestPools(t *testing.T) {
	settings := &config.Settings{}
	served := &config.Served{Repos: []config.Repo{{Name: "o/r", Envs: []string{"linux", "macos"}}}}
	ps := pools(settings, served, func(p string) (int, error) {
		if p == "linux-vm" {
			return 1, nil // a clone still owed, of a repo no longer served
		}
		return 0, nil
	})
	if len(ps) != 3 || ps[0].Name != "containers" || ps[1].Name != "linux-vm" || ps[1].Used != 1 || ps[2].Name != "macos" || ps[2].Size != 1 {
		t.Fatalf("%+v", ps)
	}
	if ps := pools(settings, &config.Served{}, func(string) (int, error) { return 0, nil }); len(ps) != 0 {
		t.Fatalf("pools listed with nothing served: %+v", ps)
	}
	vmOnly := &config.Served{Repos: []config.Repo{{Name: "o/r", Envs: []string{"linux-vm"}}}}
	if ps := pools(settings, vmOnly, func(string) (int, error) { return 0, nil }); len(ps) != 1 || ps[0].Name != "linux-vm" {
		t.Fatalf("a VM-only machine: %+v", ps)
	}
	if poolSize(settings, "macos") != 1 || poolSize(settings, "containers") != 2 || poolSize(settings, "nope") != 0 {
		t.Fatal("pool sizes")
	}
}

// A clone env check can't delete is said, with what becomes of it: it isn't
// passed off as deleted.
func TestVMCheckSaysWhenItsCloneStays(t *testing.T) {
	f, settings, l, settlers, src := vmRig(t)
	f.Command = func(_ context.Context, _ *vmpaltest.VM, _ bool, _ string, _ []string, _ string, args []string, out io.Writer) int {
		if len(args) > 1 && args[1] == "-lc" {
			fmt.Fprint(out, "ok\tXcode runs\tXcode 26.1\n")
		}
		return 0
	}
	f.DeleteFails = true
	cs := vmChecks(context.Background(), config.EnvMacOS, settings, f, src, l, settlers, true)
	c, ok := find(cs, "macos clone")
	if !ok || c.OK || !strings.Contains(c.Detail, "couldn't be deleted") || !strings.Contains(c.Detail, "stays owed in the ledger") {
		t.Fatalf("%+v", cs)
	}
	if c, _ := find(cs, "macos in a clone"); strings.Contains(c.Detail, "deleted") {
		t.Fatalf("said deleted: %+v", c)
	}
	all, _ := l.Attempts()
	if len(all) != 1 || !all[0].Settling || all[0].InstanceID == "" {
		t.Fatalf("the ledger: %+v", all)
	}
	// burner's next recovery deletes it, by the ID the ledger has.
	f.DeleteFails = false
	if done, err := l.Settle(context.Background(), all[0].ID, "", settlers); err != nil || !done {
		t.Fatal(done, err)
	}
	if n := len(f.Names()); n != 2 {
		t.Fatalf("%d VMs left: %v", n, f.Names())
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{"/a/b": "'/a/b'", "/tmp/burner state/runners": "'/tmp/burner state/runners'", "it's": `'it'\''s'`} {
		if got := shellQuote(in); got != want {
			t.Errorf("%q: %s, want %s", in, got, want)
		}
	}
}
