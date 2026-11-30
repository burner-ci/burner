package ledger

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

	"github.com/burner-ci/burner/internal/fsys"
	"github.com/burner-ci/burner/internal/fsys/fsystest"
	"github.com/burner-ci/burner/internal/proc"
)

var ctx = context.Background()

func TestLifecycleCompletes(t *testing.T) {
	w := newWorld(t)
	l := w.open(ownerA, nil)
	id, err := w.lifecycle(ctx, l, 0)
	if err != nil {
		t.Fatal(err)
	}
	w.clean(l)
	h, skipped, err := l.History(10)
	if err != nil || skipped != 0 || len(h) != 1 || h[0].Attempt != id || h[0].Outcome != "succeeded" {
		t.Fatalf("history %+v skipped %d err %v", h, skipped, err)
	}
}

// A process dies after each step of the lifecycle; another one starts and
// recovers.
func TestCrashAtEveryStep(t *testing.T) {
	for stop := 1; stop <= 9; stop++ {
		t.Run(fmt.Sprintf("after-step-%d", stop), func(t *testing.T) {
			w := newWorld(t)
			if _, err := w.lifecycle(ctx, w.open(ownerA, nil), stop); err != nil {
				t.Fatal(err)
			}
			w.live.kill(ownerA)
			w.restartAndCheck()
		})
	}
}

// A process dies at every write, sync, rename and close the ledger makes during
// a whole lifecycle, once with the operation not done and once with it done.
func TestCrashAtEveryWrite(t *testing.T) {
	for _, after := range []bool{false, true} {
		for n := 1; ; n++ {
			w := newWorld(t)
			ffs := &fsystest.Faulty{FS: fsys.OS{}, FailAt: n, After: after}
			_, err := w.lifecycle(ctx, w.open(ownerA, ffs), 0)
			if !ffs.Crashed() {
				if err != nil {
					t.Fatalf("op %d: lifecycle failed without a fault: %v", n, err)
				}
				if n < 10 {
					t.Fatalf("only %d operations: the fault loop tested nothing", n)
				}
				break
			}
			if err == nil {
				t.Fatalf("op %d (after=%v): fault hit but the lifecycle said it succeeded", n, after)
			}
			w.live.kill(ownerA)
			t.Run(fmt.Sprintf("op-%d-after-%v", n, after), func(t *testing.T) { w.t = t; w.restartAndCheck() })
		}
	}
}

// restartAndCheck is process B taking over from the dead A.
func (w *world) restartAndCheck() {
	w.t.Helper()
	lb := w.open(ownerB, nil)
	before, err := lb.Attempts()
	if err != nil {
		w.t.Fatal(err)
	}
	for _, a := range before {
		if a.Owner != ownerA {
			w.t.Fatalf("attempt owned by %v", a.Owner)
		}
	}
	w.recoverAll(ctx, lb)
	w.clean(lb)
	h, _, err := lb.History(100)
	if err != nil {
		w.t.Fatal(err)
	}
	if len(h) > 1 {
		w.t.Fatalf("journal has %d lines for one attempt", len(h))
	}
	if len(before) == 1 && len(h) != 1 {
		w.t.Fatalf("attempt %s finished without a journal line", before[0].ID)
	}
}

// The backend created the instance, or didn't, and the answer was lost.
func TestLostCreate(t *testing.T) {
	for _, exists := range []bool{true, false} {
		for _, crash := range []bool{false, true} {
			t.Run(fmt.Sprintf("exists=%v crash=%v", exists, crash), func(t *testing.T) {
				w := newWorld(t)
				l := w.open(ownerA, nil)
				a, err := l.Begin(spec, 1)
				if err != nil {
					t.Fatal(err)
				}
				w.b.lose = map[bool]string{true: "exists", false: "absent"}[exists]
				if _, err := w.b.Create(a.Handle); !errors.Is(err, errLost) {
					t.Fatalf("create: %v", err)
				}
				if n, _ := l.PoolUsage(spec.Pool); n != 1 {
					t.Fatalf("lease not held while the outcome is unknown: %d", n)
				}
				if crash {
					w.live.kill(ownerA)
					l = w.open(ownerB, nil)
					w.recoverAll(ctx, l)
				} else {
					done, err := l.Settle(ctx, a.ID, "create failed", w.settlers())
					if exists && (err != nil || !done) {
						t.Fatalf("settle: %v %v", done, err)
					}
					if !exists {
						// Not found: it may still be on its way, so it waits out
						// the create timeout before it is taken as absent.
						var we *waitError
						if done || !errors.As(err, &we) {
							t.Fatalf("absent instance struck at once: %v %v", done, err)
						}
						w.clock.advance(DefaultCreateTimeout)
						if rep, err := l.Recover(ctx, w.live, w.settlers()); err != nil || rep.Finished != 1 {
							t.Fatalf("after the timeout: %+v %v", rep, err)
						}
					}
				}
				w.clean(l)
				if w.b.finds == 0 {
					t.Fatal("the backend was never asked for the handle")
				}
				if destroyed := len(w.b.destroys) == 1; destroyed != exists {
					t.Fatalf("destroys %v for exists=%v", w.b.destroys, exists)
				}
			})
		}
	}
}

func TestInstanceThatWontDestroy(t *testing.T) {
	w := newWorld(t)
	l := w.open(ownerA, nil)
	if _, err := w.lifecycle(ctx, l, 9); err != nil {
		t.Fatal(err)
	}
	a := mustOne(t, l)
	w.b.noDelete = -1
	done, err := l.Settle(ctx, a.ID, "", w.settlers())
	if done || !errors.Is(err, errNoDelete) {
		t.Fatalf("settle: %v %v", done, err)
	}
	a = mustOne(t, l)
	if !a.OwesInstance() || a.OwesRunner() || a.Tries != 1 || !strings.Contains(a.LastError, "won't destroy") ||
		!a.NextTry.Equal(w.clock.now().Add(Backoff(1))) {
		t.Fatalf("not reported as owed: %+v", a)
	}
	// It keeps its lease: a pool of one is full.
	if _, err := l.Begin(spec, 1); !errors.Is(err, ErrPoolFull) {
		t.Fatalf("begin in a pool held by an undestroyed instance: %v", err)
	}
	// Not retried before its time, retried after.
	rep, _ := l.Recover(ctx, w.live, w.settlers())
	if len(rep.Owed) != 1 || mustOne(t, l).Tries != 1 {
		t.Fatalf("retried early: %+v", rep)
	}
	w.clock.advance(Backoff(1))
	l.Recover(ctx, w.live, w.settlers())
	if a := mustOne(t, l); a.Tries != 2 || !a.NextTry.Equal(w.clock.now().Add(Backoff(2))) {
		t.Fatalf("not retried with back-off: %+v", a)
	}
	w.b.noDelete = 0
	w.clock.advance(Backoff(2))
	if rep, err := l.Recover(ctx, w.live, w.settlers()); err != nil || rep.Finished != 1 {
		t.Fatalf("recover: %+v %v", rep, err)
	}
	w.clean(l)
	if h, _, _ := l.History(1); len(h) != 1 || h[0].Tries != 2 {
		t.Fatalf("history: %+v", h)
	}
}

// The forge stops answering while a runner removal is owed, and the repo is
// taken out of the config meanwhile. Settling looks the forge up by the entry's
// forge name, not through the served repos, so the removal is done later.
func TestForgeDownAndRepoRemoved(t *testing.T) {
	w := newWorld(t)
	served := map[string]bool{spec.Repo: true} // the config
	l := w.open(ownerA, nil)
	if _, err := w.lifecycle(ctx, l, 9); err != nil {
		t.Fatal(err)
	}
	w.f.setDown(true)
	a := mustOne(t, l)
	if done, err := l.Settle(ctx, a.ID, "", w.settlers()); done || !errors.Is(err, errDown) {
		t.Fatalf("settle with the forge down: %v %v", done, err)
	}
	a = mustOne(t, l)
	if a.OwesInstance() || !a.OwesRunner() {
		t.Fatalf("instance should be gone, runner owed: %+v", a)
	}
	if n, _ := l.PoolUsage(spec.Pool); n != 0 {
		t.Fatal("a destroyed instance still holds its lease")
	}
	if n, _ := l.Supply(a.Forge, a.Repo, a.Queue); n != 0 {
		t.Fatal("an ended job still counts against demand")
	}
	delete(served, spec.Repo)
	for range 3 { // still down: owed, retried, kept
		w.clock.advance(time.Hour)
		l.Recover(ctx, w.live, w.settlers())
	}
	if a := mustOne(t, l); !a.OwesRunner() || a.Tries != 4 {
		t.Fatalf("%+v", a)
	}
	w.f.setDown(false)
	w.clock.advance(time.Hour)
	if rep, _ := l.Recover(ctx, w.live, w.settlers()); rep.Finished != 1 || served[spec.Repo] {
		t.Fatalf("%+v", rep)
	}
	w.clean(l)
}

// Several goroutines, each its own Ledger, race for a pool's leases.
func TestLeasesUnderContention(t *testing.T) {
	w := newWorld(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	got, full := 0, 0
	for i := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l, err := Open(w.dir, w.opts(ProcessOwner(2000+i, "x"), nil))
			if err != nil {
				t.Error(err)
				return
			}
			_, err = l.Begin(spec, 3)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				got++
			case errors.Is(err, ErrPoolFull):
				full++
			default:
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if got != 3 || full != 9 {
		t.Fatalf("got %d leases, %d refused", got, full)
	}
}

// Two processes take the last lease of a pool at the same moment: one gets it.
func TestLastLeaseTwoProcesses(t *testing.T) {
	if os.Getenv("LEDGER_HELPER_DIR") != "" {
		t.Skip("helper")
	}
	for round := range 8 {
		dir := t.TempDir()
		self, err := Self()
		if err != nil {
			t.Fatal(err)
		}
		l, err := Init(dir, Options{Self: self})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := l.Begin(spec, 2); err != nil { // one of two taken
			t.Fatal(err)
		}
		gate := filepath.Join(dir, "go")
		var cmds []*exec.Cmd
		var outs []*bytes.Buffer
		for range 2 {
			cmd := exec.Command(os.Args[0], "-test.run=^TestHelperBegin$")
			cmd.Env = append(os.Environ(), "LEDGER_HELPER_DIR="+dir)
			out := &bytes.Buffer{}
			cmd.Stdout, cmd.Stderr = out, out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			cmds, outs = append(cmds, cmd), append(outs, out)
		}
		time.Sleep(200 * time.Millisecond) // both are waiting at the gate
		os.WriteFile(gate, nil, 0o600)
		var results []string
		for i, cmd := range cmds {
			cmd.Wait()
			s := outs[i].String()
			switch {
			case strings.Contains(s, "RESULT got"):
				results = append(results, "got")
			case strings.Contains(s, "RESULT full"):
				results = append(results, "full")
			default:
				t.Fatalf("helper: %s", s)
			}
		}
		if results[0] == results[1] {
			t.Fatalf("round %d: both helpers: %v", round, results)
		}
		if n, _ := l.PoolUsage(spec.Pool); n != 2 {
			t.Fatalf("round %d: usage %d", round, n)
		}
	}
}

func TestHelperBegin(t *testing.T) {
	dir := os.Getenv("LEDGER_HELPER_DIR")
	if dir == "" {
		t.Skip("run by TestLastLeaseTwoProcesses")
	}
	self, err := Self()
	if err != nil {
		t.Fatal(err)
	}
	l, err := Open(dir, Options{Self: self})
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go")); err == nil {
			break
		}
		time.Sleep(time.Millisecond)
	}
	_, err = l.Begin(spec, 2)
	switch {
	case err == nil:
		fmt.Println("RESULT got")
	case errors.Is(err, ErrPoolFull):
		fmt.Println("RESULT full")
	default:
		t.Fatal(err)
	}
}

// Real processes: a live owner's attempts are left alone by another process's
// recovery; an owner whose ID was reused by a later process is taken for dead.
func TestLiveOwnerAndReusedPID(t *testing.T) {
	w := newWorld(t)
	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { child.Process.Kill(); child.Wait() }()
	start, exists, err := proc.Start(child.Process.Pid)
	if err != nil || !exists {
		t.Fatal(err)
	}
	live := ProcessOwner(child.Process.Pid, start)
	reused := ProcessOwner(child.Process.Pid, start+"0") // same ID, another start: an earlier process
	for _, o := range []Owner{live, reused} {
		l := w.open(o, nil)
		a, err := l.Begin(spec, 5)
		if err != nil {
			t.Fatal(err)
		}
		inst, _ := w.b.Create(a.Handle)
		l.Created(a.ID, inst)
	}
	self, err := Self()
	if err != nil {
		t.Fatal(err)
	}
	me := w.open(self, nil)
	rep, err := me.Recover(ctx, Processes{}, w.settlers())
	if err != nil || rep.Adopted != 1 || rep.Finished != 1 {
		t.Fatalf("recover: %+v %v", rep, err)
	}
	a := mustOne(t, me)
	if a.Owner != live || a.Settling || a.Instance != InstanceCreated {
		t.Fatalf("live owner's attempt touched: %+v", a)
	}
	if _, err := me.Created(a.ID, "x"); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("another process changed a live owner's attempt: %v", err)
	}
	child.Process.Kill()
	child.Wait()
	if rep, err := me.Recover(ctx, Processes{}, w.settlers()); err != nil || rep.Adopted != 1 || rep.Finished != 1 {
		t.Fatalf("after the owner ended: %+v %v", rep, err)
	}
	w.clean(me)
}

// A GitLab job owns its attempt across hook processes; it is left alone while
// the job checker says it runs.
func TestJobOwner(t *testing.T) {
	w := newWorld(t)
	job := JobOwner("gitlab", "4242")
	prepare := w.open(job, nil)
	a, err := prepare.Begin(spec, 2)
	if err != nil {
		t.Fatal(err)
	}
	run := w.open(job, nil) // a later hook, another process
	if got, err := run.ByOwner(job); err != nil || len(got) != 1 || got[0].ID != a.ID {
		t.Fatalf("hook can't find its attempt: %v %v", got, err)
	}
	running := true
	liveness := Processes{Jobs: func(_ context.Context, o Owner) (bool, error) { return running, nil }}
	svc := w.open(ownerB, nil)
	if rep, _ := svc.Recover(ctx, liveness, w.settlers()); rep.Adopted != 0 {
		t.Fatal("a running job's attempt was taken")
	}
	running = false // cleanup never came
	if rep, _ := svc.Recover(ctx, liveness, w.settlers()); rep.Adopted != 1 || rep.Finished != 0 {
		t.Fatalf("%+v", rep)
	}
	w.clock.advance(DefaultCreateTimeout) // its instance was never created
	if rep, _ := svc.Recover(ctx, liveness, w.settlers()); rep.Finished != 1 {
		t.Fatalf("%+v", rep)
	}
	w.clean(svc)
}

func TestUnreadableLedger(t *testing.T) {
	valid := func(t *testing.T) (*world, []byte) {
		w := newWorld(t)
		if _, err := w.lifecycle(ctx, w.open(ownerA, nil), 3); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(w.dir, fileName))
		if err != nil {
			t.Fatal(err)
		}
		return w, data
	}
	cases := map[string]func([]byte) []byte{
		"truncated": func(b []byte) []byte { return b[:len(b)/2] },
		"empty":     func([]byte) []byte { return nil },
		"flipped": func(b []byte) []byte { // still JSON, one character changed
			return bytes.Replace(b, []byte(`"instance": "created"`), []byte(`"instance": "gone"   `), 1)
		},
		"garbage": func([]byte) []byte { return []byte("\x00\x01not json") },
		"newer":   func(b []byte) []byte { return bytes.Replace(b, []byte(`"format": 1`), []byte(`"format": 2`), 1) },
		"no format": func(b []byte) []byte {
			return bytes.Replace(b, []byte(`"format": 1,`), []byte(``), 1)
		},
	}
	for name, damage := range cases {
		t.Run(name, func(t *testing.T) {
			w, good := valid(t)
			before := damage(bytes.Clone(good))
			if bytes.Equal(before, good) {
				t.Fatal("damage changed nothing")
			}
			path := filepath.Join(w.dir, fileName)
			os.WriteFile(path, before, 0o600)
			l := &Ledger{dir: w.dir, fs: fsys.OS{}, self: ownerB, now: w.clock.now, jmax: 10}
			_, errOpen := Open(w.dir, w.opts(ownerB, nil))
			_, errInit := Init(w.dir, w.opts(ownerB, nil))
			_, errBegin := l.Begin(spec, 5)
			_, errRecover := l.Recover(ctx, w.live, w.settlers())
			_, errSupply := l.Supply("gh", "o/r", "set-1")
			for i, err := range []error{errOpen, errInit, errBegin, errRecover, errSupply} {
				var ue *UnreadableError
				if !errors.As(err, &ue) {
					t.Fatalf("call %d: %v", i, err)
				}
				if name == "newer" && !errors.Is(err, ErrNewerFormat) {
					t.Fatalf("newer format not said: %v", err)
				}
			}
			after, _ := os.ReadFile(path)
			if !bytes.Equal(after, before) {
				t.Fatal("an unreadable ledger was written over")
			}
			if w.b.finds != 0 || len(w.b.destroys) != 0 {
				t.Fatal("something was settled from an unreadable ledger")
			}
			t.Log(errOpen)
		})
	}
	t.Run("missing", func(t *testing.T) {
		if _, err := Open(t.TempDir(), Options{Self: ownerA}); !errors.Is(err, ErrNoLedger) {
			t.Fatal(err)
		}
	})
}

// After a restart with a job still running, the ledger still counts it: the
// engine starts no spare runner for it.
func TestSupplyAfterRestartWithJobRunning(t *testing.T) {
	w := newWorld(t)
	if _, err := w.lifecycle(ctx, w.open(ownerA, nil), 8); err != nil { // the job runs
		t.Fatal(err)
	}
	w.live.kill(ownerA)
	lb := w.open(ownerB, nil)
	const demand = 1 // the forge's count: the running job
	supply := func() int {
		n, err := lb.Supply(spec.Forge, spec.Repo, spec.Queue)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if spare := demand - supply(); spare != 0 {
		t.Fatalf("before recovery: %d spare runners would start", spare)
	}
	lb.Recover(ctx, w.live, w.settlers()) // instance destroyed; the busy runner can't be removed yet
	a := mustOne(t, lb)
	if a.OwesInstance() || !a.OwesRunner() {
		t.Fatalf("%+v", a)
	}
	if spare := demand - supply(); spare != 0 {
		t.Fatalf("after recovery: %d spare runners would start", spare)
	}
	if found, err := lb.JobEnded(a.Forge, a.Repo, a.RunnerName, "failed"); !found || err != nil {
		t.Fatal(found, err)
	}
	if supply() != 0 {
		t.Fatal("an ended job still counted")
	}
	w.recoverAll(ctx, lb)
	w.clean(lb)
	if h, _, _ := lb.History(1); h[0].Outcome != "failed" {
		t.Fatalf("%+v", h)
	}
}

// Supply counts what is starting, listening or running, and not what is being
// cleaned up after a job that never came.
func TestSupplyCounts(t *testing.T) {
	w := newWorld(t)
	w.pool = 10
	l := w.open(ownerA, nil)
	for _, stop := range []int{1, 3, 7, 8} {
		if _, err := w.lifecycle(ctx, l, stop); err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := l.Supply(spec.Forge, spec.Repo, spec.Queue); n != 4 {
		t.Fatalf("supply %d", n)
	}
	if n, _ := l.Supply(spec.Forge, spec.Repo, "other-set"); n != 0 {
		t.Fatalf("another queue: %d", n)
	}
	all, _ := l.Attempts()
	w.b.noDelete = -1
	for _, a := range all {
		if a.Phase == PhaseListening { // gave up: no job came
			l.Settle(ctx, a.ID, "no job came", w.settlers())
		}
	}
	if n, _ := l.Supply(spec.Forge, spec.Repo, spec.Queue); n != 3 {
		t.Fatalf("supply after giving one up: %d", n)
	}
}

// All macOS VMs share one pool, whatever the backend or the forge.
func TestPoolSharedAcrossBackendsAndForges(t *testing.T) {
	w := newWorld(t)
	l := w.open(ownerA, nil)
	mac := func(forge, backend string) Spec {
		return Spec{Forge: forge, Repo: "o/r", Queue: "q", Pool: "macos", Backend: backend, HandlePrefix: "burner-macos"}
	}
	if _, err := l.Begin(mac("gh", "vmpal"), 2); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Begin(mac("gitlab", "tart"), 2); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Begin(mac("gh", "tart"), 2); !errors.Is(err, ErrPoolFull) {
		t.Fatalf("third macOS lease: %v", err)
	}
	if _, err := l.Begin(spec, 1); err != nil {
		t.Fatalf("another pool: %v", err)
	}
}

func TestStepsInOrderAndOwnership(t *testing.T) {
	w := newWorld(t)
	l := w.open(ownerA, nil)
	a, _ := l.Begin(spec, 2)
	if _, err := l.RunnerRegistered(a.ID, 5); !errors.Is(err, ErrStep) {
		t.Fatalf("registered before requested: %v", err)
	}
	if _, err := w.open(ownerB, nil).Created(a.ID, "i"); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("B changed A's attempt: %v", err)
	}
	if _, err := l.Created("0123456789abcdef0123456789abcdef", "i"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := l.Begin(Spec{Forge: "gh", Repo: "o/r", Queue: "q", Pool: "p", Backend: "b", HandlePrefix: "Bad Name"}, 9); err == nil {
		t.Fatal("a handle that isn't a valid name")
	}
	names, _ := l.RunnerNames("gh", "o/r")
	if len(names) != 0 {
		t.Fatal(names)
	}
	l.RunnerRequested(a.ID, "Burner-Linux-M-1")
	if names, _ = l.RunnerNames("gh", "o/r"); !names["burner-linux-m-1"] {
		t.Fatal(names)
	}
}

func TestJournalBounded(t *testing.T) {
	w := newWorld(t)
	l, err := Open(w.dir, Options{Self: ownerA, Now: w.clock.now, JournalMax: 3})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for range 10 {
		id, err := w.lifecycle(ctx, l, 0)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	raw, _ := os.ReadFile(filepath.Join(w.dir, journalName))
	if lines := strings.Count(string(raw), "\n") - 1; lines < 3 || lines > 6 {
		t.Fatalf("journal holds %d lines", lines)
	}
	h, _, _ := l.History(3)
	if len(h) != 3 || h[2].Attempt != ids[9] || h[0].Attempt != ids[7] {
		t.Fatalf("history %v", h)
	}
	w.clean(l)
}

// A torn last line, as a crash mid-append leaves, is skipped and doesn't stop
// the next line.
func TestJournalTornLine(t *testing.T) {
	w := newWorld(t)
	l := w.open(ownerA, nil)
	if _, err := w.lifecycle(ctx, l, 0); err != nil {
		t.Fatal(err)
	}
	f, _ := os.OpenFile(filepath.Join(w.dir, journalName), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"attempt":"torn`)
	f.Close()
	id, err := w.lifecycle(ctx, l, 0)
	if err != nil {
		t.Fatal(err)
	}
	h, skipped, err := l.History(5)
	if err != nil || skipped != 1 || len(h) != 2 || h[1].Attempt != id {
		t.Fatalf("after a torn line: %v skipped %d %v", h, skipped, err)
	}
}

// A create that is still running when its owner dies lands after recovery
// first looked: the attempt waits out the create timeout, keeping its lease,
// and the instance is destroyed once it shows.
func TestLateCreate(t *testing.T) {
	for _, lands := range []bool{true, false} {
		t.Run(fmt.Sprintf("lands=%v", lands), func(t *testing.T) {
			w := newWorld(t)
			la := w.open(ownerA, nil)
			a, err := la.Begin(spec, 1)
			if err != nil {
				t.Fatal(err)
			}
			// A starts the create and dies; the create goes on without it.
			w.live.kill(ownerA)
			lb := w.open(ownerB, nil)
			rep, err := lb.Recover(ctx, w.live, w.settlers())
			if err != nil || rep.Adopted != 1 || rep.Finished != 0 {
				t.Fatalf("struck an instance that may still be on its way: %+v %v", rep, err)
			}
			if _, err := lb.Begin(spec, 1); !errors.Is(err, ErrPoolFull) {
				t.Fatalf("the lease went while the create may run: %v", err)
			}
			if lands {
				w.clock.advance(5 * time.Minute)
				if _, err := w.b.Create(a.Handle); err != nil { // the clone finishes
					t.Fatal(err)
				}
			}
			w.clock.advance(DefaultCreateTimeout)
			if rep, err := lb.Recover(ctx, w.live, w.settlers()); err != nil || rep.Finished != 1 {
				t.Fatalf("%+v %v", rep, err)
			}
			if len(w.b.destroys) != map[bool]int{true: 1, false: 0}[lands] {
				t.Fatalf("destroys %v", w.b.destroys)
			}
			w.clean(lb)
		})
	}
}

// The same for a runner whose registration may land late.
func TestLateRunner(t *testing.T) {
	w := newWorld(t)
	la := w.open(ownerA, nil)
	if _, err := w.lifecycle(ctx, la, 4); err != nil { // runner requested, forge not asked yet
		t.Fatal(err)
	}
	a := mustOne(t, la)
	w.live.kill(ownerA)
	lb := w.open(ownerB, nil)
	lb.Recover(ctx, w.live, w.settlers())
	if got := mustOne(t, lb); got.Runner != RunnerPending || got.OwesInstance() {
		t.Fatalf("%+v", got)
	}
	if _, err := w.f.NewRunner(a.Repo, a.RunnerName); err != nil { // the request lands late
		t.Fatal(err)
	}
	w.clock.advance(DefaultRegisterTimeout)
	if rep, _ := lb.Recover(ctx, w.live, w.settlers()); rep.Finished != 1 {
		t.Fatalf("%+v", rep)
	}
	w.clean(lb)
}

// Giving up on a runner that takes its job at the deadline: the job wins.
func TestGiveUpWhenTheJobCame(t *testing.T) {
	w := newWorld(t)
	l := w.open(ownerA, nil)
	if _, err := w.lifecycle(ctx, l, 7); err != nil { // listening
		t.Fatal(err)
	}
	a := mustOne(t, l)
	w.f.setBusy(a.RunnerID, true) // took the job just now; the ledger doesn't know yet
	took, done, err := l.GiveUp(ctx, a.ID, "no job came", w.settlers())
	if !took || done || err != nil {
		t.Fatalf("give up: took=%v done=%v %v", took, done, err)
	}
	a = mustOne(t, l)
	if a.Phase != PhaseRunning || a.Settling || !a.OwesInstance() || len(w.b.destroys) != 0 {
		t.Fatalf("the job's instance was touched: %+v %v", a, w.b.destroys)
	}
	if n, _ := l.Supply(a.Forge, a.Repo, a.Queue); n != 1 {
		t.Fatalf("supply %d", n)
	}
	// The forge down: nothing is destroyed either, and it can be tried again.
	w.f.setBusy(a.RunnerID, false)
	w.f.setDown(true)
	if took, done, err := l.GiveUp(ctx, a.ID, "", w.settlers()); took || done || !errors.Is(err, errDown) || len(w.b.destroys) != 0 {
		t.Fatalf("forge down: %v %v %v", took, done, err)
	}
	w.f.setDown(false)
	if took, done, err := l.GiveUp(ctx, a.ID, "no job came", w.settlers()); took || !done || err != nil {
		t.Fatalf("idle runner: %v %v %v", took, done, err)
	}
	w.clean(l)
}

// A runner still registered counts against demand whatever cleanup is doing:
// it can take a job, or have one the ledger didn't hear of.
func TestSupplyWhileRunnerRegistered(t *testing.T) {
	t.Run("cleanup failing", func(t *testing.T) {
		w := newWorld(t)
		l := w.open(ownerA, nil)
		w.lifecycle(ctx, l, 7)
		a := mustOne(t, l)
		w.b.noDelete = -1
		w.f.setDown(true)
		if done, _ := l.Settle(ctx, a.ID, "", w.settlers()); done {
			t.Fatal("settled with everything failing")
		}
		if n, _ := l.Supply(a.Forge, a.Repo, a.Queue); n != 1 {
			t.Fatalf("a registered runner not counted: %d", n)
		}
	})
	t.Run("job taken before the ledger heard", func(t *testing.T) {
		w := newWorld(t)
		w.lifecycle(ctx, w.open(ownerA, nil), 7)
		lb := w.open(ownerB, nil)
		a := mustOne(t, lb)
		w.f.setBusy(a.RunnerID, true) // took a job, then A died before writing Running
		w.live.kill(ownerA)
		lb.Recover(ctx, w.live, w.settlers())
		if n, _ := lb.Supply(a.Forge, a.Repo, a.Queue); n != 1 {
			t.Fatalf("the forge counts the job, the ledger %d", n)
		}
		w.recoverAll(ctx, lb)
		w.clean(lb)
	})
}

// An I/O error inside Begin's write, in a process that lives on, with a caller
// that only checks the error: whether or not the entry landed, and whether or
// not marking it given up worked, nothing stays behind and the pool frees.
func TestBeginWriteErrorInLiveProcess(t *testing.T) {
	for _, after := range []bool{false, true} {
		for _, markFails := range []bool{false, true} {
			for n := 1; n <= 6; n++ { // create, write, sync, close, rename, sync dir
				t.Run(fmt.Sprintf("op-%d-after-%v-markfails-%v", n, after, markFails), func(t *testing.T) {
					w := newWorld(t)
					ffs := &fsystest.Faulty{FS: fsys.OS{}, Survive: true}
					l := w.open(ownerA, ffs)
					ffs.FailAt = ffs.Ops() + n
					if markFails {
						ffs.Also = ffs.FailAt + 1 // the marking's first operation, right after the fault
					}
					if _, err := l.Begin(spec, 1); err != nil { // the caller looks no further
						var be *BeginError
						if !errors.As(err, &be) || be.ID == "" || !errors.Is(err, fsystest.ErrInjected) {
							t.Fatalf("begin: %v", err)
						}
					} else {
						t.Fatal("begin succeeded through a fault")
					}
					w.clock.advance(DefaultCreateTimeout)
					if _, err := l.Recover(ctx, w.live, w.settlers()); err != nil {
						t.Fatal(err)
					}
					w.clean(l)
					ffs.FailAt, ffs.Also = 0, 0 // a fault not reached (nothing to mark) mustn't hit what follows
					if _, err := l.Begin(spec, 1); err != nil {
						t.Fatalf("the pool stayed full: %v", err)
					}
				})
			}
		}
	}
}

// Torn lines alone, as repeated crashes mid-append leave, count toward the
// bound: the next append rotates them away.
func TestJournalBoundedUnderTornAppends(t *testing.T) {
	w := newWorld(t)
	l, err := Open(w.dir, Options{Self: ownerA, Now: w.clock.now, JournalMax: 3})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(w.dir, journalName)
	if _, err := w.lifecycle(ctx, l, 0); err != nil {
		t.Fatal(err)
	}
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	for range 30 {
		f.WriteString(`{"attempt":"torn` + "\n")
	}
	f.Close()
	id, err := w.lifecycle(ctx, l, 0) // one good append: 1 good + 30 torn + 1 > 2*3
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if lines := strings.Count(string(raw), "\n"); lines > 3+1 {
		t.Fatalf("journal holds %d lines after an append over 30 torn ones", lines)
	}
	if h, skipped, _ := l.History(5); skipped != 0 || h[len(h)-1].Attempt != id {
		t.Fatalf("%v skipped %d", h, skipped)
	}
}

var ownerC = ProcessOwner(1003, "300.000003")

// Supplies, case by case.
func TestSuppliesTable(t *testing.T) {
	base := Attempt{Instance: InstanceCreated, Runner: RunnerRegistered, Phase: PhaseListening}
	cases := []struct {
		name string
		mod  func(a *Attempt)
		want bool
	}{
		{"listening", func(a *Attempt) {}, true},
		{"starting, no runner yet", func(a *Attempt) { a.Runner, a.Phase = RunnerNone, PhaseStarting }, true},
		{"giving up, no runner, instance not yet gone", func(a *Attempt) { a.Runner, a.Settling = RunnerNone, true }, false},
		{"no runner, instance gone", func(a *Attempt) { a.Runner, a.Instance = RunnerNone, InstanceGone }, false},
		{"settling, runner still registered", func(a *Attempt) { a.Settling = true }, true},
		{"settling, runner pending", func(a *Attempt) { a.Settling, a.Runner = true, RunnerPending }, true},
		{"job ended", func(a *Attempt) { a.JobEnded = true }, false},
		{"runner gone", func(a *Attempt) { a.Runner = RunnerGone }, false},
		{"running, instance gone, runner busy", func(a *Attempt) { a.Phase, a.Instance, a.Settling = PhaseRunning, InstanceGone, true }, true},
	}
	for _, c := range cases {
		a := base
		c.mod(&a)
		if got := a.Supplies(); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

// Power loss: a disk keeps only what was synced, under the names a directory
// sync made durable. Process A dies at every file operation of a lifecycle,
// and then: power is lost at once and B recovers; or B recovers (trusting the
// page cache) and power is lost after; or power is lost, B dies at every
// operation of its recovery, power is lost again, and C recovers. Each with no
// journal yet, with one, and at its rotation.
func TestPowerLossAtEveryWrite(t *testing.T) {
	journals := []struct {
		name          string
		preload, jmax int
	}{{"new-journal", 0, 50}, {"existing-journal", 2, 50}, {"rotating-journal", 4, 2}}
	afters := []bool{false, true}
	// With -short (for local runs; CI runs the full set): one journal case,
	// faults before the operation only, and every 7th fault in B's recovery.
	bStep, minCases := 1, 5000
	if testing.Short() {
		// existing-journal: the one case where both journal syncs are checked
		// (a line kept needs a bound above the lines preloaded).
		journals, afters, bStep, minCases = journals[1:2], afters[:1], 7, 200
	}
	cases := 0
	for _, j := range journals {
		for _, after := range afters {
			for n := 1; ; n++ {
				if !powerLossCase(t, j.preload, j.jmax, n, after, lossNow, 0) {
					break
				}
				powerLossCase(t, j.preload, j.jmax, n, after, lossAfterB, 0)
				cases += 2
				for m := 1; powerLossCase(t, j.preload, j.jmax, n, after, bCrashes, m); m += bStep {
					cases++
				}
			}
		}
	}
	if cases < minCases {
		t.Fatalf("only %d cases: the loops tested little", cases)
	}
	t.Logf("%d power-loss cases", cases)
}

const (
	lossNow = iota
	lossAfterB
	bCrashes
)

// powerLossCase runs one case. It returns false when the fault it was asked
// for (A's at aFault, or with bCrashes B's at bFault) wasn't reached.
func powerLossCase(t *testing.T, preload, jmax, aFault int, after bool, mode, bFault int) bool {
	t.Helper()
	mem := fsystest.NewMem()
	w := newWorldOn(t, mem, jmax)
	pre := w.open(ownerC, nil)
	for range preload {
		if _, err := w.lifecycle(ctx, pre, 0); err != nil {
			t.Fatal(err)
		}
	}
	name := fmt.Sprintf("preload-%d-jmax-%d/a-op-%d-after-%v/mode-%d/b-op-%d", preload, jmax, aFault, after, mode, bFault)
	afs := &fsystest.Faulty{FS: mem, FailAt: aFault, After: after}
	if _, err := w.lifecycle(ctx, w.open(ownerA, afs), 0); !afs.Crashed() {
		if err != nil {
			t.Fatalf("%s: A failed without a fault: %v", name, err)
		}
		return false
	}
	w.live.kill(ownerA)
	w.t = t
	switch mode {
	case lossNow:
		mem.PowerLoss()
		w.recoverAll(ctx, w.open(ownerB, nil))
		w.checkAfterLoss(name, preload, nil)
	case lossAfterB:
		lb := w.open(ownerB, nil)
		seen, err := lb.Attempts()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		w.recoverAll(ctx, lb)
		mem.PowerLoss()
		w.checkAfterLoss(name, preload, seen)
	case bCrashes:
		mem.PowerLoss()
		bfs := &fsystest.Faulty{FS: mem, FailAt: bFault}
		lb, err := Open(w.dir, w.opts(ownerB, bfs))
		if err == nil {
			err = w.tryRecoverAll(ctx, lb)
		}
		if !bfs.Crashed() {
			if err != nil {
				t.Fatalf("%s: B failed without a fault: %v", name, err)
			}
			return false
		}
		w.live.kill(ownerB)
		mem.PowerLoss()
		w.recoverAll(ctx, w.open(ownerC, nil))
		w.checkAfterLoss(name, preload, nil)
	}
	return true
}

// checkAfterLoss reopens and checks that nothing is lost track of, that the
// journal has no line twice, and that every attempt in finished (settled
// before the power went) kept its line.
func (w *world) checkAfterLoss(name string, preload int, finished []Attempt) {
	w.t.Helper()
	l, err := Open(w.dir, w.opts(ownerC, nil))
	if err != nil {
		w.t.Fatalf("%s: %v", name, err)
	}
	// Power lost after a recovery can bring back an entry whose removal wasn't
	// synced yet: an earlier state, which owes no less than the later one. A
	// further recovery must leave nothing behind.
	if err := w.tryRecoverAll(ctx, l); err != nil {
		w.t.Fatalf("%s: recover after the loss: %v", name, err)
	}
	w.clean(l)
	h, _, err := l.History(100)
	if err != nil {
		w.t.Fatalf("%s: %v", name, err)
	}
	seen := map[string]bool{}
	for _, e := range h {
		if seen[e.Attempt] {
			w.t.Fatalf("%s: journal line twice for %s", name, e.Attempt)
		}
		seen[e.Attempt] = true
	}
	for _, a := range finished {
		if !seen[a.ID] && w.jmax > preload {
			w.t.Fatalf("%s: attempt %s settled, then its journal line lost with the power", name, a.ID)
		}
	}
}

// An owner whose life can't be told is left alone and reported, with its lease.
func TestUnknownLiveness(t *testing.T) {
	w := newWorld(t)
	if _, err := w.lifecycle(ctx, w.open(ownerA, nil), 3); err != nil {
		t.Fatal(err)
	}
	w.live.unknown = map[Owner]bool{ownerA: true}
	w.live.kill(ownerA) // dead, but nothing can tell
	lb := w.open(ownerB, nil)
	rep, err := lb.Recover(ctx, w.live, w.settlers())
	if err != nil || rep.Adopted != 0 || len(rep.Unknown) != 1 || rep.Unknown[0].Owner != ownerA || rep.Unknown[0].Attempts != 1 {
		t.Fatalf("%+v %v", rep, err)
	}
	if a := mustOne(t, lb); a.Owner != ownerA || a.Settling || len(w.b.destroys) != 0 {
		t.Fatalf("touched: %+v", a)
	}
	// A job owner with no way to ask about jobs is unknown too, not alive forever.
	if _, err := w.open(JobOwner("gitlab", "7"), nil).Begin(spec, 5); err != nil {
		t.Fatal(err)
	}
	rep, _ = lb.Recover(ctx, Processes{}, w.settlers())
	found := false
	for _, u := range rep.Unknown {
		found = found || u.Owner.Kind == OwnerJob
	}
	if !found {
		t.Fatalf("job owner without a checker not reported: %+v", rep)
	}
}

// Someone else's instance came to be under one of our handles (ours went, a
// new one got the name): the backend ID recorded at create keeps it safe.
func TestForeignInstanceUnderOurHandle(t *testing.T) {
	w := newWorld(t)
	l := w.open(ownerA, nil)
	if _, err := w.lifecycle(ctx, l, 3); err != nil { // created, with its backend ID
		t.Fatal(err)
	}
	a := mustOne(t, l)
	w.b.mu.Lock()
	w.b.inst[a.Handle] = "someone-elses"
	w.b.foreign[a.Handle] = true
	w.b.mu.Unlock()
	if done, _ := l.Settle(ctx, a.ID, "", w.settlers()); done {
		t.Fatal("settled by destroying another's instance")
	}
	if w.b.violation != "" || w.b.inst[a.Handle] != "someone-elses" {
		t.Fatalf("foreign instance destroyed: %s", w.b.violation)
	}
	if a := mustOne(t, l); !a.OwesInstance() || a.LastError == "" {
		t.Fatalf("not reported: %+v", a)
	}
}

// A ledger write that fails during Recover is Recover's error, not swallowed.
func TestRecoverReportsStoreErrors(t *testing.T) {
	w := newWorld(t)
	if _, err := w.lifecycle(ctx, w.open(ownerA, nil), 9); err != nil {
		t.Fatal(err)
	}
	w.live.kill(ownerA)
	ffs := &fsystest.Faulty{FS: fsys.OS{}, Survive: true}
	lb := w.open(ownerB, ffs)
	ffs.FailAt = ffs.Ops() + 6 + 1 // past the adoption's write, at the first strike
	_, err := lb.Recover(ctx, w.live, w.settlers())
	if !errors.Is(err, fsystest.ErrInjected) {
		t.Fatalf("recover hid a failed write: %v", err)
	}
	w.recoverAll(ctx, lb)
	w.clean(lb)
}

// Settling an attempt that another call settled meanwhile is success.
func TestSettleTwice(t *testing.T) {
	w := newWorld(t)
	l := w.open(ownerA, nil)
	id, err := w.lifecycle(ctx, l, 0)
	if err != nil {
		t.Fatal(err)
	}
	if done, err := l.Settle(ctx, id, "", w.settlers()); !done || err != nil {
		t.Fatalf("second settle: %v %v", done, err)
	}
	if _, err := l.Settle(ctx, randomID(), "", w.settlers()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown attempt: %v", err)
	}
}

// A ledger file that went missing where a journal shows one was kept: Init
// doesn't start an empty one.
func TestInitRefusesALostLedger(t *testing.T) {
	w := newWorld(t)
	l := w.open(ownerA, nil)
	if _, err := w.lifecycle(ctx, l, 0); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(w.dir, fileName))
	var ue *UnreadableError
	if _, err := Init(w.dir, w.opts(ownerA, nil)); !errors.As(err, &ue) {
		t.Fatalf("init over a lost ledger: %v", err)
	}
	if _, err := os.Stat(filepath.Join(w.dir, fileName)); err == nil {
		t.Fatal("an empty ledger was started")
	}
}

// A create the backend refused outright frees the lease at once; a runner the
// forge refused stops counting at once. A lost answer still waits.
func TestRefusedOutright(t *testing.T) {
	w := newWorld(t)
	l := w.open(ownerA, nil)
	a, err := l.Begin(spec, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.CreateFailed(a.ID, "no space for the clone"); err != nil {
		t.Fatal(err)
	}
	if n, _ := l.PoolUsage(spec.Pool); n != 0 {
		t.Fatalf("a refused create still holds its lease: %d", n)
	}
	if done, err := l.Settle(ctx, a.ID, "", w.settlers()); !done || err != nil {
		t.Fatalf("%v %v", done, err)
	}
	if w.b.finds != 0 {
		t.Fatal("the backend was asked about an instance it said it never made")
	}
	w.clean(l)
	if h, _, _ := l.History(1); !strings.Contains(h[0].Outcome, "no space") {
		t.Fatalf("%+v", h)
	}

	w.pool = 5
	if _, err := w.lifecycle(ctx, l, 4); err != nil { // runner requested
		t.Fatal(err)
	}
	b := mustOne(t, l)
	if _, err := l.RunnerRefused(b.ID, "repo has too many runners"); err != nil {
		t.Fatal(err)
	}
	if n, _ := l.Supply(b.Forge, b.Repo, b.Queue); n != 0 {
		t.Fatalf("a refused runner still counts: %d", n)
	}
	if done, _ := l.Settle(ctx, b.ID, "", w.settlers()); !done {
		t.Fatal("not settled")
	}
	w.clean(l)
	// Not after the step: a created instance can't be "refused".
	c, _ := l.Begin(spec, 5)
	l.Created(c.ID, "i-x")
	if _, err := l.CreateFailed(c.ID, "x"); !errors.Is(err, ErrStep) {
		t.Fatalf("refused after created: %v", err)
	}
}

// Settle and Recover of one process on the same attempt at once: one does the
// work, neither reports a failure that isn't one.
func TestSettleAndRecoverAtOnce(t *testing.T) {
	for round := range 50 {
		w := newWorld(t)
		l := w.open(ownerA, nil)
		if _, err := w.lifecycle(ctx, l, 9); err != nil {
			t.Fatal(err)
		}
		a := mustOne(t, l)
		l.mine(a.ID, func(x *Attempt) error { x.Settling = true; return nil }) // due for Recover too
		var wg sync.WaitGroup
		var sDone bool
		var sErr, rErr error
		wg.Add(2)
		go func() { defer wg.Done(); sDone, sErr = l.Settle(ctx, a.ID, "", w.settlers()) }()
		go func() { defer wg.Done(); _, rErr = l.Recover(ctx, w.live, w.settlers()) }()
		wg.Wait()
		if !sDone || sErr != nil || rErr != nil {
			t.Fatalf("round %d: settle %v %v, recover %v", round, sDone, sErr, rErr)
		}
		w.clean(l)
		if w.b.calls != 1 || w.f.removes != 1 {
			t.Fatalf("round %d: Destroy called %d times, RemoveRunner %d: the work was done twice", round, w.b.calls, w.f.removes)
		}
		if n := l.workHeld(); n != 0 {
			t.Fatalf("round %d: %d attempt locks kept", round, n)
		}
	}
}

// GiveUp and Recover at once on a runner that got no job: one does the work.
func TestGiveUpAndRecoverAtOnce(t *testing.T) {
	for round := range 50 {
		w := newWorld(t)
		l := w.open(ownerA, nil)
		if _, err := w.lifecycle(ctx, l, 7); err != nil { // listening
			t.Fatal(err)
		}
		a := mustOne(t, l)
		w.f.onFind = nil
		var wg sync.WaitGroup
		var gErr, rErr error
		var gDone bool
		wg.Add(2)
		go func() { defer wg.Done(); _, gDone, gErr = l.GiveUp(ctx, a.ID, "no job came", w.settlers()) }()
		go func() {
			defer wg.Done()
			for range 20 { // keep recovering while GiveUp runs
				if _, err := l.Recover(ctx, w.live, w.settlers()); err != nil {
					rErr = err
				}
			}
		}()
		wg.Wait()
		if !gDone || gErr != nil || rErr != nil {
			t.Fatalf("round %d: give up %v %v, recover %v", round, gDone, gErr, rErr)
		}
		w.clean(l)
		if w.b.calls != 1 || w.f.removes != 1 {
			t.Fatalf("round %d: Destroy %d, RemoveRunner %d", round, w.b.calls, w.f.removes)
		}
	}
}

// A Recover that runs while a Settle or GiveUp of the same process is in its
// backend call skips that attempt: deterministic, from inside the call.
func TestRecoverSkipsWorkInProgress(t *testing.T) {
	for _, giveUp := range []bool{false, true} {
		w := newWorld(t)
		l := w.open(ownerA, nil)
		stop := 9
		if giveUp {
			stop = 7
		}
		if _, err := w.lifecycle(ctx, l, stop); err != nil {
			t.Fatal(err)
		}
		a := mustOne(t, l)
		var rErr error
		w.b.onDestroy = func() { _, rErr = l.Recover(ctx, w.live, w.settlers()) }
		var done bool
		var err error
		if giveUp {
			_, done, err = l.GiveUp(ctx, a.ID, "no job came", w.settlers())
		} else {
			l.mine(a.ID, func(x *Attempt) error { x.Settling = true; return nil })
			done, err = l.Settle(ctx, a.ID, "", w.settlers())
		}
		if !done || err != nil || rErr != nil {
			t.Fatalf("giveUp=%v: %v %v, recover %v", giveUp, done, err, rErr)
		}
		if w.b.calls != 1 || w.f.removes != 1 {
			t.Fatalf("giveUp=%v: Recover did the work again: Destroy %d, RemoveRunner %d", giveUp, w.b.calls, w.f.removes)
		}
		w.clean(l)
	}
}

// A Settle waiting for an attempt's lock gives up when its context ends.
func TestSettleWaitHonoursContext(t *testing.T) {
	w := newWorld(t)
	l := w.open(ownerA, nil)
	w.lifecycle(ctx, l, 9)
	a := mustOne(t, l)
	release, err := l.work(ctx, a.ID) // held, as by a cleanup stuck in a backend call
	if err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := l.Settle(short, a.ID, "", w.settlers()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("settle behind a held lock: %v", err)
	}
	// The waiter that gave up must not have let go of the holder's lock.
	if r2, ok := l.tryWork(a.ID); ok {
		r2()
		t.Fatal("a second caller took the lock while its holder still held it")
	}
	// A waiter still waiting gets it when the holder lets go.
	got := make(chan error, 1)
	go func() {
		r, err := l.work(ctx, a.ID)
		if err == nil {
			r()
		}
		got <- err
	}()
	time.Sleep(20 * time.Millisecond)
	release()
	if err := <-got; err != nil {
		t.Fatal(err)
	}
	if done, err := l.Settle(ctx, a.ID, "", w.settlers()); !done || err != nil {
		t.Fatal(done, err)
	}
	if n := l.workHeld(); n != 0 {
		t.Fatalf("%d attempt locks kept", n)
	}
}

// A lookup asked before the create timeout and answered after it is not final.
func TestLookupStraddlingTheTimeout(t *testing.T) {
	w := newWorld(t)
	la := w.open(ownerA, nil)
	a, _ := la.Begin(spec, 1)
	w.live.kill(ownerA)
	lb := w.open(ownerB, nil)
	w.clock.advance(DefaultCreateTimeout - time.Second)
	w.b.onFind = func() { w.clock.advance(time.Minute) } // the answer comes after the deadline
	rep, err := lb.Recover(ctx, w.live, w.settlers())
	if err != nil || rep.Finished != 0 {
		t.Fatalf("a lookup asked before the deadline was taken as final: %+v %v", rep, err)
	}
	w.b.onFind = nil
	w.b.Create(a.Handle) // it landed meanwhile
	w.clock.advance(time.Minute)
	w.recoverAll(ctx, lb)
	w.clean(lb)
	if len(w.b.destroys) != 1 {
		t.Fatal("the late instance wasn't destroyed")
	}
}

// The runner half of the rule: a FindRunner asked before the register timeout
// and answered after it is not final.
func TestRunnerLookupStraddlingTheTimeout(t *testing.T) {
	w := newWorld(t)
	la := w.open(ownerA, nil)
	if _, err := w.lifecycle(ctx, la, 4); err != nil { // runner requested
		t.Fatal(err)
	}
	a := mustOne(t, la)
	w.live.kill(ownerA)
	lb := w.open(ownerB, nil)
	w.clock.advance(DefaultRegisterTimeout - time.Second)
	w.f.onFind = func() { w.clock.advance(time.Minute) }
	lb.Recover(ctx, w.live, w.settlers())
	if got := mustOne(t, lb); got.Runner != RunnerPending {
		t.Fatalf("a lookup asked before the deadline was taken as final: %+v", got)
	}
	w.f.onFind = nil
	w.f.NewRunner(a.Repo, a.RunnerName) // it landed meanwhile
	w.clock.advance(DefaultCreateTimeout)
	w.recoverAll(ctx, lb)
	w.clean(lb)
}

// RunnerRefused hands the attempt to Recover: no Settle call needed.
func TestRunnerRefusedIsRecovered(t *testing.T) {
	w := newWorld(t)
	l := w.open(ownerA, nil)
	if _, err := w.lifecycle(ctx, l, 4); err != nil {
		t.Fatal(err)
	}
	a := mustOne(t, l)
	if _, err := l.RunnerRefused(a.ID, "refused"); err != nil {
		t.Fatal(err)
	}
	if rep, err := l.Recover(ctx, w.live, w.settlers()); err != nil || rep.Finished != 1 {
		t.Fatalf("%+v %v", rep, err)
	}
	w.clean(l)
}

// Init where the ledger is gone and the journal can't be read: it stops.
func TestInitWithUnreadableJournal(t *testing.T) {
	w := newWorld(t)
	l := w.open(ownerA, nil)
	w.lifecycle(ctx, l, 0)
	os.Remove(filepath.Join(w.dir, fileName))
	jp := filepath.Join(w.dir, journalName)
	os.Chmod(jp, 0)
	defer os.Chmod(jp, 0o600)
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	var ue *UnreadableError
	if _, err := Init(w.dir, w.opts(ownerA, nil)); !errors.As(err, &ue) {
		t.Fatalf("init with an unreadable journal: %v", err)
	}
	if _, err := os.Stat(filepath.Join(w.dir, fileName)); err == nil {
		t.Fatal("an empty ledger was started")
	}
}

func mustOne(t *testing.T, l *Ledger) Attempt {
	t.Helper()
	all, err := l.Attempts()
	if err != nil || len(all) != 1 {
		t.Fatalf("want one attempt: %+v %v", all, err)
	}
	return all[0]
}

// A job a reconcile found over, then GitHub's word of it: GitHub's outcome is
// the one kept.
func TestForgeOutcomeReplacesReconcile(t *testing.T) {
	w := newWorld(t)
	l := w.open(ownerA, nil)
	id, err := w.lifecycle(ctx, l, 8) // the job runs
	if err != nil {
		t.Fatal(err)
	}
	a, _ := l.Get(id)
	w.f.setBusy(a.RunnerID, false)
	l.JobOver(a.Forge, a.Repo, a.RunnerName, "ended while burner wasn't listening")
	l.JobEnded(a.Forge, a.Repo, a.RunnerName, "succeeded")
	l.Settle(ctx, a.ID, "runner exited 0", w.settlers())
	w.clean(l)
	if h, _, _ := l.History(1); h[0].Outcome != "succeeded" || !h[0].Told {
		t.Fatalf("%+v", h)
	}
}

// The runner exits, its attempt is settled and leaves the ledger, then GitHub
// says the job succeeded: the journal's line says so.
func TestForgeOutcomeAfterSettled(t *testing.T) {
	w := newWorld(t)
	l := w.open(ownerA, nil)
	id, err := w.lifecycle(ctx, l, 8)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := l.Get(id)
	w.f.setBusy(a.RunnerID, false) // the runner exits before GitHub's word
	if done, err := l.Settle(ctx, a.ID, "runner exited 0", w.settlers()); err != nil {
		t.Fatal(done, err)
	}
	w.clean(l)
	if h, _, _ := l.History(1); h[0].Outcome != "runner exited 0" {
		t.Fatalf("before: %+v", h)
	}
	if found, err := l.JobEnded(a.Forge, a.Repo, a.RunnerName, "succeeded"); found || err != nil {
		t.Fatal(found, err)
	}
	if h, _, _ := l.History(1); h[0].Outcome != "succeeded" || h[0].Runner != a.RunnerName {
		t.Fatalf("after: %+v", h)
	}
	// A second word, or a later guess, changes nothing.
	l.JobEnded(a.Forge, a.Repo, a.RunnerName, "failed")
	if h, _, _ := l.History(1); h[0].Outcome != "succeeded" {
		t.Fatalf("again: %+v", h)
	}
}

// Cleanup interrupted after the journal's line and before the attempt left
// the ledger, then GitHub's word: the line says it.
func TestForgeOutcomeWithLineWritten(t *testing.T) {
	w := newWorld(t)
	l := w.open(ownerA, nil)
	id, err := w.lifecycle(ctx, l, 8)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := l.Get(id)
	a.Outcome = "runner exited 0"
	if err := l.locked(func() error { return l.appendJournal(entryOf(a, l.now().UTC())) }); err != nil {
		t.Fatal(err)
	}
	if found, err := l.JobEnded(a.Forge, a.Repo, a.RunnerName, "failed"); !found || err != nil {
		t.Fatal(found, err)
	}
	if h, _, _ := l.History(1); h[0].Outcome != "failed" || !h[0].Told {
		t.Fatalf("%+v", h)
	}
}

// awakeClock is a machine's awake clock: it advances only when told, however
// far the wall clock went (the machine slept).
type awakeClock struct {
	d    time.Duration
	boot string
}

func (c *awakeClock) read() (time.Duration, string, bool) { return c.d, c.boot, true }

// Time the machine slept doesn't count toward a create's timeout (section 12,
// step 6): a pending instance that isn't found is taken to be absent only
// once the machine was awake for the whole timeout since Begin.
func TestCreateTimeoutDoesntCountSleep(t *testing.T) {
	w := newWorld(t)
	ac := &awakeClock{d: time.Hour, boot: "boot-1"}
	o := w.opts(ownerA, nil)
	o.Awake = ac.read
	la, err := Open(w.dir, o)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := la.Begin(spec, 1)
	if a.Boot != "boot-1" || a.BeganAwake != int64(time.Hour) {
		t.Fatalf("the awake clock wasn't noted at Begin: %+v", a)
	}
	// One minute awake, then the Mac sleeps half an hour through the clone.
	ac.d += time.Minute
	w.clock.advance(31 * time.Minute)
	done, err := la.Settle(ctx, a.ID, "the create's answer was lost", w.settlers())
	var wait *waitError
	if done || !errors.As(err, &wait) {
		t.Fatalf("a create slept through was taken for absent: done %v, %v", done, err)
	}
	if got := mustOne(t, la); got.Instance != InstancePending {
		t.Fatalf("instance %s", got.Instance)
	}
	if left := wait.until.Sub(w.clock.now()); left != DefaultCreateTimeout-time.Minute {
		t.Fatalf("asked again in %v, not what is left of the timeout awake", left)
	}
	// The clone lands after the wake: it is found, and destroyed.
	w.b.Create(a.Handle)
	ac.d += time.Minute
	w.clock.advance(time.Minute)
	w.recoverAll(ctx, la)
	w.clean(la)
	if len(w.b.destroys) != 1 {
		t.Fatal("the instance that landed after the sleep wasn't destroyed")
	}
}

// Awake for the whole timeout, absent is final; and after a restart of the
// machine, or without the clock, the wall clock counts as before.
func TestCreateTimeoutAwake(t *testing.T) {
	for _, tc := range []struct {
		name          string
		awake, wall   time.Duration
		reboot, final bool
	}{
		{"awake the whole timeout", DefaultCreateTimeout, DefaultCreateTimeout, false, true},
		{"awake a second short of it", DefaultCreateTimeout - time.Second, time.Hour, false, false},
		{"restarted, the wall clock short of it", 0, DefaultCreateTimeout - time.Second, true, false},
		{"restarted, the wall clock past it", 0, DefaultCreateTimeout, true, true},
		// A clock that claims more awake time than passed isn't believed.
		{"awake longer than time passed", time.Hour, time.Minute, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			ac := &awakeClock{d: time.Hour, boot: "boot-1"}
			o := w.opts(ownerA, nil)
			o.Awake = ac.read
			la, err := Open(w.dir, o)
			if err != nil {
				t.Fatal(err)
			}
			a, _ := la.Begin(spec, 1)
			ac.d += tc.awake
			if tc.reboot {
				// Another boot's clock says nothing of this attempt's time,
				// whatever it reads: a minute more than at Begin, here.
				ac.d, ac.boot = time.Hour+time.Minute, "boot-2"
			}
			w.clock.advance(tc.wall)
			done, err := la.Settle(ctx, a.ID, "lost", w.settlers())
			if done != tc.final {
				t.Fatalf("done %v, want %v (%v)", done, tc.final, err)
			}
		})
	}
}

// The register timeout counts awake time too.
func TestRegisterTimeoutDoesntCountSleep(t *testing.T) {
	w := newWorld(t)
	ac := &awakeClock{d: time.Hour, boot: "boot-1"}
	o := w.opts(ownerA, nil)
	o.Awake = ac.read
	la, err := Open(w.dir, o)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.lifecycle(ctx, la, 4); err != nil { // runner requested
		t.Fatal(err)
	}
	a := mustOne(t, la)
	if a.RequestedAwake == 0 {
		t.Fatalf("the awake clock wasn't noted when the runner was asked for: %+v", a)
	}
	ac.d += 10 * time.Second
	w.clock.advance(time.Hour) // asleep
	la.Settle(ctx, a.ID, "lost", w.settlers())
	if got := mustOne(t, la); got.Runner != RunnerPending {
		t.Fatalf("a registration slept through was taken for absent: %+v", got)
	}
	ac.d += DefaultRegisterTimeout
	w.clock.advance(DefaultRegisterTimeout)
	w.recoverAll(ctx, la)
	w.clean(la)
}

// A lookup asked before the awake deadline and answered after it is not
// final: both clocks are read before the lookup.
func TestLookupStraddlingTheAwakeDeadline(t *testing.T) {
	w := newWorld(t)
	ac := &awakeClock{d: time.Hour, boot: "boot-1"}
	o := w.opts(ownerA, nil)
	o.Awake = ac.read
	la, err := Open(w.dir, o)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := la.Begin(spec, 1)
	// Asleep for an hour; awake a second short of the timeout when asked.
	ac.d += DefaultCreateTimeout - time.Second
	w.clock.advance(time.Hour)
	w.b.onFind = func() { ac.d += time.Minute; w.clock.advance(time.Minute) } // the answer comes after the deadline
	done, _ := la.Settle(ctx, a.ID, "lost", w.settlers())
	w.b.onFind = nil
	if done || mustOne(t, la).Instance != InstancePending {
		t.Fatal("a lookup asked before the awake deadline was taken as final")
	}
	w.b.Create(a.Handle) // it landed meanwhile
	ac.d += time.Minute
	w.clock.advance(time.Minute)
	w.recoverAll(ctx, la)
	w.clean(la)
	if len(w.b.destroys) != 1 {
		t.Fatal("the late instance wasn't destroyed")
	}
}
