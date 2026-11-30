package serve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/burner-ci/burner/internal/api"
	"github.com/burner-ci/burner/internal/config"
	"github.com/burner-ci/burner/internal/disk"
	"github.com/burner-ci/burner/internal/env"
	"github.com/burner-ci/burner/internal/env/vmpal"
	"github.com/burner-ci/burner/internal/ledger"
	"github.com/burner-ci/burner/internal/tools"
)

// hostOS is this machine's system; a test's, in tests.
var hostOS = runtime.GOOS

// VMKinds are the VM environments, in the order they are shown.
var VMKinds = []string{config.EnvLinuxVM, config.EnvMacOS}

// RunnersDir is where the runner's files for VMs are kept on this machine.
func RunnersDir(stateDir string) string { return filepath.Join(stateDir, "runners") }

// VMCLI is the vmpal command found on this machine, or nil: VMPal is a Mac's.
func VMCLI() vmpal.CLI {
	if runtime.GOOS != "darwin" {
		return nil
	}
	p, err := tools.Find("vmpal")
	if err != nil {
		return nil
	}
	return vmpal.Command{Path: p}
}

// VMSettler is what the ledger settles a VM attempt with: nil where there is
// no VMPal. h is what the kinds' environments remember their clones in, so
// that a clone settled here is forgotten there; nil is its own.
func VMSettler(cli vmpal.CLI, h *vmpal.Handles) ledger.Instances {
	if cli == nil {
		return nil
	}
	return vmpal.New(vmpal.Options{CLI: cli, Handles: h})
}

// missingCLI answers every command as a machine without the vmpal command
// does.
type missingCLI struct{}

func (missingCLI) Run(context.Context, []string, []string, io.Reader, io.Writer, io.Writer) (int, error) {
	return -1, errors.New("the vmpal command isn't found (VMPal installs it from its Settings)")
}

// tarballs is where a VM environment gets the runner to copy in.
type tarballs interface {
	tarballFor(platform string) (vmpal.Tarball, error)
}

// newVM is the environment of one kind of VM, from the settings.
func newVM(kind string, settings *config.Settings, cli vmpal.CLI, src tarballs, logf func(string, ...any), h *vmpal.Handles) *vmpal.VMPal {
	o := vmpal.Options{Kind: kind, CLI: cli, MinFree: uint64(settings.Disk.MinFree(kind)) * disk.GB, Logf: logf, Handles: h}
	if cli == nil {
		o.CLI = missingCLI{}
	}
	if src != nil {
		o.Tarball = func(context.Context) (vmpal.Tarball, error) { return src.tarballFor(vmpal.Platform(kind)) }
	}
	return vmpal.New(o)
}

func poolSize(settings *config.Settings, pool string) int {
	for _, e := range config.Envs {
		if config.PoolOf(e) == pool {
			return settings.Pools.Size(e)
		}
	}
	return 0
}

// checkForge names the attempts env check makes in the ledger: a clone of a
// template, checked and deleted. No forge has them.
const checkForge = "burner"

// vmChecks says whether a VM environment can take a job, and looks at what
// its template holds, in a clone made for that (the checks the prototype's
// template scripts made). The clone is an attempt of the ledger like a job's:
// it takes a place of its pool, and what a check that is cut short leaves is
// settled like any attempt's. l is nil when the ledger can't be used: the
// clone's checks are then left out, and said.
func vmChecks(ctx context.Context, kind string, settings *config.Settings, cli vmpal.CLI, src tarballs, l *ledger.Ledger,
	settlers ledger.Settlers, served bool) []api.Check {
	var out []api.Check
	add := func(name string, ok bool, format string, args ...any) {
		out = append(out, api.Check{Name: name, OK: ok, Detail: fmt.Sprintf(format, args...)})
	}
	tmpl := settings.Templates.Name(kind)
	switch {
	case hostOS != "darwin":
		add(kind, true, "not on this machine: VM jobs need a Mac with VMPal")
		return out
	case cli == nil && !served && tmpl == "":
		add(kind, true, "not set up: no vmpal command here, and no template named in config.toml ([templates] %s)", kind)
		return out
	case cli == nil:
		add(kind, false, "the vmpal command isn't found (VMPal installs it from its Settings; burner looks on the PATH, in /usr/local/bin and /opt/homebrew/bin)")
		return out
	case tmpl == "" && !served:
		add(kind, true, "not set up: name its template in config.toml ([templates] %s = \"…\") to serve %s jobs", kind, kind)
		return out
	}
	v := newVM(kind, settings, cli, src, nil, nil)
	rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	err := v.Ready(rctx, tmpl)
	cancel()
	var nr *env.NotReady
	switch {
	case errors.As(err, &nr):
		add(kind, false, "can't take a job: %s. %s", nr.Cause, nr.Remedy)
		return out
	case errors.Is(err, env.ErrNoRoom):
		add(kind, true, "the template %q is ready; no room for a clone now (%v): its checks in a clone are left for when there is", tmpl, err)
		return out
	case err != nil:
		add(kind, false, "can't take a job: %v", err)
		return out
	}
	add(kind, true, "ready: the template %q is there, shut down, its VMPal Tools current, and its disk has room for a clone", tmpl)
	if rs, err := v.TemplateSettings(ctx, tmpl); err != nil {
		add(kind+" settings", false, "%v", err)
	} else {
		for _, r := range rs {
			add(kind+": "+r.Name, r.OK, "%s", r.Detail)
		}
	}
	if l == nil {
		add(kind+" in a clone", true, "not checked: the ledger can't be used from here")
		return out
	}
	rs, took, err, owed := checkInClone(ctx, kind, tmpl, v, l, settlers, poolSize(settings, config.PoolOf(kind)))
	for _, r := range rs {
		add(kind+": "+r.Name, r.OK, "%s", r.Detail)
	}
	if owed != nil {
		// Said, whatever the checks found: the clone is still there.
		add(kind+" clone", false, "the clone made for the checks couldn't be deleted (%v): it stays owed in the ledger, holds a place of the %s "+
			"pool, and is deleted when burner next starts (burner status lists it)", owed, config.PoolOf(kind))
	}
	switch {
	case errors.Is(err, ledger.ErrPoolFull):
		add(kind+" in a clone", true, "not checked now: the %s pool's places are taken by jobs; run it again when one is free", config.PoolOf(kind))
	case errors.Is(err, env.ErrNoRoom):
		add(kind+" in a clone", true, "not checked now: %v", err)
	case err != nil:
		add(kind+" in a clone", false, "%v", err)
	case owed != nil:
		add(kind+" in a clone", true, "checked in a clone of %q, made and started with the runner copied in, in %s", tmpl, took.Round(100*time.Millisecond))
	default:
		add(kind+" in a clone", true, "checked in a clone of %q, made, started with the runner copied in and deleted in %s", tmpl, took.Round(100*time.Millisecond))
	}
	return out
}

// checkInClone clones the template, starts the clone as a job's is, runs the
// template checks in it, and deletes it: all through the ledger. owed is why
// the clone couldn't be deleted, when it couldn't: it then stays in the
// ledger, for burner's next recovery.
func checkInClone(ctx context.Context, kind, tmpl string, v *vmpal.VMPal, l *ledger.Ledger, settlers ledger.Settlers, size int) (rs []vmpal.Result, took time.Duration, err, owed error) {
	began := time.Now()
	a, err := l.Begin(ledger.Spec{Forge: checkForge, Repo: "env-check", Queue: "check-" + kind, Label: kind, Pool: config.PoolOf(kind),
		Backend: vmpal.Backend, Template: tmpl, HandlePrefix: "burner-check-" + strings.ReplaceAll(kind, "-", "")}, size)
	if err != nil {
		return nil, 0, err, nil
	}
	// Whatever happens next, the clone goes: now, or at burner's next
	// recovery if this is cut short.
	defer func() {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 90*time.Second)
		defer cancel()
		done, serr := l.Settle(sctx, a.ID, "env check", settlers)
		switch {
		case serr != nil:
			owed = serr
		case !done:
			owed = errors.New("its cleanup isn't finished")
		}
	}()
	cctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	id, err := v.Create(cctx, tmpl, a.Handle)
	if err != nil {
		if errors.Is(err, env.ErrNothingMade) {
			l.CreateFailed(a.ID, err.Error())
		}
		return nil, 0, fmt.Errorf("cloning the template: %w", err), nil
	}
	if _, err := l.Created(a.ID, id); err != nil {
		return nil, 0, err, nil
	}
	if err := v.Start(cctx, a.Handle); err != nil {
		return nil, 0, fmt.Errorf("starting the clone: %w", err), nil
	}
	rs, err = v.CheckClone(cctx, a.Handle)
	return rs, time.Since(began), err, nil
}
