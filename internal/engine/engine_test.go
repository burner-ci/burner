package engine

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/burner-ci/burner/internal/env"
	"github.com/burner-ci/burner/internal/forge"
	"github.com/burner-ci/burner/internal/forge/forgetest"
	"github.com/burner-ci/burner/internal/ledger"
)

var repo = forge.Repo{Owner: "octo", Name: "demo"}

// fakeEnv is an environment whose "runner" is the fake forge's: Exec reads
// the one-job secret from stdin, brings that runner online, says it listens,
// and runs until the forge ends its job, as a one-job runner does.
type fakeEnv struct {
	t     *testing.T
	f     *forgetest.Fake
	mu    sync.Mutex
	live  map[string]bool // handles that exist
	made  int             // instances ever made
	most  int             // most at once
	execs []env.Command
	stdin []string // what each Exec read on stdin
	kill  map[string]chan struct{}
	// hang: the runner never says it listens (a slow start)
	hang bool
	// aloof: the runner says it listens, and never takes a job
	aloof bool
	// readyErr: Ready fails; execErr: Exec fails at once; linger: the runner
	// doesn't exit after its job
	readyErr, execErr error
	linger            bool
	execCode          int // Exec returns it at once, after "listening", when not 0
	// destroyNeedsCtx: Destroy refuses an ended context, as a real backend's
	// commands do
	destroyNeedsCtx bool
	templates       []string // what each Create was given
	extraLines      []string // the runner prints these too, after listening
	// createWait: Create returns only once it is closed (a VM slow to make)
	createWait chan struct{}
	// startErr: Start fails with it, the instance made
	startErr error
	// createErr: Create fails with it, and makes nothing
	createErr error
	destroys  []string // the handles Destroy was asked for
	os        string   // the profile's OS; empty is Linux
}

func newFakeEnv(t *testing.T, f *forgetest.Fake) *fakeEnv {
	return &fakeEnv{t: t, f: f, live: map[string]bool{}, kill: map[string]chan struct{}{}}
}

func (e *fakeEnv) Profile(string) (env.Profile, error) {
	return env.Profile{OS: "Linux", Arch: "ARM64", Pool: "linux", User: "runner", RunnerDir: "/home/runner", Shell: []string{"bash", "-lc"}}, nil
}
func (e *fakeEnv) Ready(context.Context, string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.readyErr
}
func (e *fakeEnv) Create(ctx context.Context, template, handle string) (string, error) {
	e.mu.Lock()
	wait := e.createWait
	e.mu.Unlock()
	if wait != nil {
		select {
		case <-wait:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.createErr != nil {
		return "", e.createErr
	}
	e.templates = append(e.templates, template)
	e.live[handle] = true
	e.kill[handle] = make(chan struct{})
	e.made++
	e.most = max(e.most, len(e.live))
	return strings.Repeat("a", 64), nil
}
func (e *fakeEnv) Find(_ context.Context, handle string) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.live[handle], nil
}
func (e *fakeEnv) Start(context.Context, string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.startErr
}
func (e *fakeEnv) Destroy(ctx context.Context, handle, _ string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.destroyNeedsCtx && ctx.Err() != nil {
		return ctx.Err()
	}
	e.destroys = append(e.destroys, handle)
	if e.live[handle] {
		delete(e.live, handle)
		close(e.kill[handle])
	}
	return nil
}

func (e *fakeEnv) Exec(ctx context.Context, handle string, c env.Command, out io.Writer) (int, error) {
	secret, _ := bufio.NewReader(c.Stdin).ReadString('\n')
	secret = strings.TrimSpace(secret)
	e.mu.Lock()
	e.execs = append(e.execs, c)
	e.stdin = append(e.stdin, secret)
	kill := e.kill[handle]
	hang, aloof, execErr, linger, code := e.hang, e.aloof, e.execErr, e.linger, e.execCode
	e.mu.Unlock()
	if execErr != nil {
		return -1, execErr
	}
	if code != 0 {
		fmt.Fprintln(out, lineListening)
		return code, nil
	}
	name := strings.TrimPrefix(secret, "jit-")
	if !hang {
		if !aloof {
			e.f.Online(repo, name)
		}
		fmt.Fprintln(out, "√ Connected to GitHub")
		fmt.Fprintln(out, lineListening)
		e.mu.Lock()
		extra := e.extraLines
		e.mu.Unlock()
		for _, l := range extra {
			fmt.Fprintln(out, l)
		}
	}
	told := false
	for {
		for _, j := range e.f.Jobs() {
			if j.Runner != name {
				continue
			}
			if j.State == forgetest.Running && !told {
				told = true
				fmt.Fprintln(out, lineRunning+" job")
			}
			if j.State == forgetest.Done && !linger {
				return 0, nil // a one-job runner exits after its job
			}
		}
		select {
		case <-ctx.Done():
			e.lost(name)
			return -1, ctx.Err()
		case <-kill:
			e.lost(name)
			return -1, env.ErrNoExitCode
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// lost is GitHub noticing that a runner went with its instance: its job
// fails, and the runner can be removed.
func (e *fakeEnv) lost(name string) {
	for _, j := range e.f.Jobs() {
		if j.Runner == name && j.State != forgetest.Done {
			e.f.Finish(j.ID, "failed")
		}
	}
}

func (e *fakeEnv) counts() (live, made, most int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.live), e.made, e.most
}

type forgeRunners struct{ f *forgetest.Fake }

func (r forgeRunners) FindRunner(ctx context.Context, repo, name string) (int64, bool, error) {
	p, _ := forge.ParseRepo(repo)
	return r.f.FindRunner(ctx, p, name)
}
func (r forgeRunners) RemoveRunner(ctx context.Context, repo string, id int64) error {
	p, _ := forge.ParseRepo(repo)
	return r.f.RemoveRunner(ctx, p, id)
}

type rig struct {
	t      *testing.T
	f      *forgetest.Fake
	env    *fakeEnv
	l      *ledger.Ledger
	dir    string
	log    *syncBuf
	cancel context.CancelFunc
	done   chan struct{}
	cfg    Config
	en     *Engine
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func newRig(t *testing.T, poolSize int, targets ...Target) *rig {
	f := forgetest.New()
	f.Poll = 5 * time.Millisecond
	f.LagCounts = true // as GitHub's
	f.AddRepo(forge.RepoInfo{ID: 42, Repo: repo, Visibility: forge.Private, Admin: true, ActionsEnabled: true})
	dir := t.TempDir()
	self, err := ledger.Self()
	if err != nil {
		t.Fatal(err)
	}
	l, err := ledger.Init(dir, ledger.Options{Self: self})
	if err != nil {
		t.Fatal(err)
	}
	e := newFakeEnv(t, f)
	if len(targets) == 0 {
		targets = []Target{target1}
	}
	r := &rig{t: t, f: f, env: e, l: l, dir: dir, log: &syncBuf{}}
	r.cfg = Config{
		Targets:  targets,
		PoolSize: func(string) int { return poolSize },
		Forge:    f, Env: e, Backend: "docker", Template: "img@sha256:" + strings.Repeat("b", 64),
		Ledger: l,
		Settlers: ledger.Settlers{
			Instances: func(string) (ledger.Instances, error) { return e, nil },
			Runners:   func(string) (ledger.Runners, error) { return forgeRunners{f}, nil },
		},
		Owner: "test", Log: r.log, Tick: 10 * time.Millisecond, Excess: 100 * time.Millisecond,
		// NoJob: long, so that a slow CI runner doesn't make a runner look jobless.
		NoJob: 30 * time.Second, Pause: 50 * time.Millisecond, Retry: 50 * time.Millisecond,
	}
	return r
}

var target1 = Target{Repo: repo, RepoID: 42, Queue: "burner-linux-m", Labels: []string{"burner-linux", "self-hosted", "Linux", "ARM64"},
	Pool: "containers", HandlePrefix: "burner-linux"}

func (r *rig) start() {
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel, r.done = cancel, make(chan struct{})
	en := New(r.cfg)
	r.en = en
	go func() { en.Run(ctx); close(r.done) }()
	r.t.Cleanup(func() { r.stop() })
}

func (r *rig) stop() {
	if r.cancel == nil {
		return
	}
	r.cancel()
	select {
	case <-r.done:
	case <-time.After(10 * time.Second):
		r.t.Error("the engine didn't stop")
	}
	r.cancel = nil
}

func (r *rig) until(what string, cond func() bool) {
	r.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			r.t.Fatalf("never: %s\nlog:\n%s", what, r.log.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (r *rig) job(i int) forgetest.Job { return r.f.Jobs()[i] }

func (r *rig) ledgerEmpty() bool {
	all, err := r.l.Attempts()
	return err == nil && len(all) == 0
}

func (r *rig) noRunners() bool {
	all, _ := r.f.Runners(context.Background(), repo)
	return len(all) == 0
}

// A job: an instance and a runner come, the job runs, and everything goes.
func TestOneJob(t *testing.T) {
	r := newRig(t, 2)
	r.start()
	j := r.f.AddJob(repo, "burner-linux")
	r.until("the job runs", func() bool { return r.job(0).State == forgetest.Running })
	r.f.Finish(j.ID, "succeeded")
	r.until("everything goes", func() bool {
		live, _, _ := r.env.counts()
		return live == 0 && r.ledgerEmpty() && r.noRunners()
	})
	if _, made, _ := r.env.counts(); made != 1 {
		t.Fatalf("%d instances made", made)
	}
	// GitHub's word, whatever came first (the runner's exit, a reconcile),
	// and however late it comes.
	var h []ledger.Entry
	deadline := time.Now().Add(5 * time.Second)
	for {
		h, _, _ = r.l.History(10)
		if len(h) == 1 && h[0].Told || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(h) != 1 || h[0].Outcome != "succeeded" || !h[0].Told {
		t.Fatalf("journal: %+v", h)
	}
}

// The pool's places bound the instances: with two, three jobs run two at a
// time, and the third when a place frees.
func TestPoolBounds(t *testing.T) {
	r := newRig(t, 2)
	r.start()
	var jobs []forgetest.Job
	for range 3 {
		jobs = append(jobs, r.f.AddJob(repo, "burner-linux"))
	}
	r.until("two run", func() bool {
		n := 0
		for _, j := range r.f.Jobs() {
			if j.State == forgetest.Running {
				n++
			}
		}
		return n == 2
	})
	time.Sleep(100 * time.Millisecond)
	if _, _, most := r.env.counts(); most != 2 {
		t.Fatalf("%d instances at once", most)
	}
	for _, j := range r.f.Jobs() {
		if j.State == forgetest.Running {
			r.f.Finish(j.ID, "succeeded")
			break
		}
	}
	r.until("the third runs", func() bool { return r.job(2).State == forgetest.Running || r.job(2).State == forgetest.Done })
	for _, j := range r.f.Jobs() {
		if j.State == forgetest.Running {
			r.f.Finish(j.ID, "succeeded")
		}
	}
	r.until("everything goes", func() bool { live, _, _ := r.env.counts(); return live == 0 && r.ledgerEmpty() })
	if _, made, most := r.env.counts(); made != 3 || most != 2 {
		t.Fatalf("made %d, most at once %d", made, most)
	}
}

// A runner that never comes up is ended after StartTimeout, and nothing is
// left.
func TestRunnerNeverUp(t *testing.T) {
	r := newRig(t, 2)
	r.cfg.StartTimeout = 300 * time.Millisecond
	r.env.hang = true
	r.start()
	r.f.AddJob(repo, "burner-linux")
	r.until("an instance is made", func() bool { _, made, _ := r.env.counts(); return made >= 1 })
	r.until("it's ended", func() bool { return strings.Contains(r.log.String(), "didn't come up in time") })
	r.env.mu.Lock()
	r.env.hang = false
	r.env.mu.Unlock()
	r.until("the job runs on the next", func() bool { return r.job(0).State == forgetest.Running })
}

// A job cancelled before its runner takes it: the waiting runner is given up
// as soon as its scale set has no job for it, without waiting out NoJob, and
// nothing is left; no instance is made again for it.
func TestCancelledBeforeTheRunner(t *testing.T) {
	r := newRig(t, 2)
	r.cfg.NoJob = time.Hour
	r.env.aloof = true
	r.start()
	j := r.f.AddJob(repo, "burner-linux")
	r.until("the runner waits", func() bool { return strings.Contains(r.log.String(), "waits for a job") })
	r.f.Cancel(j.ID)
	r.until("nothing is left", func() bool {
		live, _, _ := r.env.counts()
		return live == 0 && r.ledgerEmpty() && r.noRunners()
	})
	// Said once the give-up is done, which is a moment after the ledger is
	// empty: waited for, not looked for at once (it wasn't there yet, once,
	// on a CI runner).
	r.until("the give-up is said", func() bool { return strings.Contains(r.log.String(), "its scale set has no job for it") })
	time.Sleep(300 * time.Millisecond)
	if _, made, _ := r.env.counts(); made != 1 {
		t.Fatalf("%d instances made for one cancelled job", made)
	}
}

// A runner that waits NoJob without a job is given up (section 6).
func TestNoJobGivenUp(t *testing.T) {
	r := newRig(t, 2)
	r.cfg.NoJob = 300 * time.Millisecond
	r.cfg.Excess = time.Hour
	r.env.aloof = true
	r.start()
	r.f.AddJob(repo, "burner-linux")
	r.until("given up", func() bool { return strings.Contains(r.log.String(), "no job came") })
}

// Two scale sets, one place, two jobs: one runs, the other waits (through
// GitHub withdrawing and assigning it again), then runs. No instance is made
// and destroyed in between.
func TestTwoScaleSetsOnePlace(t *testing.T) {
	t2 := target1
	t2.Queue = "burner-linux-n"
	r := newRig(t, 1, target1, t2)
	r.f.Reassign = 300 * time.Millisecond
	// Both queued before burner starts: each scale set is told 1 at once,
	// and each gets a job (as on the real repo, case 6).
	r.f.AddJob(repo, "burner-linux")
	r.f.AddJob(repo, "burner-linux")
	r.start()
	r.until("one runs", func() bool {
		n := 0
		for _, j := range r.f.Jobs() {
			if j.State == forgetest.Running {
				n++
			}
		}
		return n == 1
	})
	time.Sleep(time.Second) // three withdrawals of the waiting one
	if _, made, most := r.env.counts(); made != 1 || most != 1 {
		t.Fatalf("while one waited: made %d, most at once %d\n%s", made, most, r.log.String())
	}
	// Whether GitHub withdrew the waiting one in this time depends on
	// whether both were assigned before the place was taken (the real
	// repo's case 6 shows it): logged, not required.
	t.Logf("withdrawals: %d", strings.Count(r.log.String(), "an assignment ended without a runner"))
	for _, j := range r.f.Jobs() {
		if j.State == forgetest.Running {
			r.f.Finish(j.ID, "succeeded")
		}
	}
	r.until("the second runs", func() bool {
		for _, j := range r.f.Jobs() {
			if j.State == forgetest.Running {
				return true
			}
		}
		return false
	})
	for _, j := range r.f.Jobs() {
		if j.State == forgetest.Running {
			r.f.Finish(j.ID, "succeeded")
		}
	}
	r.until("everything goes", func() bool { live, _, _ := r.env.counts(); return live == 0 && r.ledgerEmpty() })
	if _, made, most := r.env.counts(); made != 2 || most != 1 {
		t.Fatalf("made %d, most at once %d\n%s", made, most, r.log.String())
	}
}

// A job cancelled while it runs: the runner exits, the instance goes, the
// place frees.
func TestCancelledWhileRunning(t *testing.T) {
	r := newRig(t, 1)
	r.start()
	j := r.f.AddJob(repo, "burner-linux")
	r.until("runs", func() bool { return r.job(0).State == forgetest.Running })
	r.f.Cancel(j.ID)
	r.until("everything goes", func() bool { live, _, _ := r.env.counts(); return live == 0 && r.ledgerEmpty() && r.noRunners() })
	r.f.AddJob(repo, "burner-linux")
	r.until("the place serves the next", func() bool { return r.job(1).State == forgetest.Running })
}

// Stopping ends the job under way: its instance, its runner (once GitHub
// lets it go), within StopWait.
func TestStopEndsTheJob(t *testing.T) {
	r := newRig(t, 1)
	r.env.destroyNeedsCtx = true
	r.start()
	r.f.AddJob(repo, "burner-linux")
	r.until("runs", func() bool { return r.job(0).State == forgetest.Running })
	r.stop()
	if live, _, _ := r.env.counts(); live != 0 {
		t.Fatal("the instance was left")
	}
	if !r.ledgerEmpty() || !r.noRunners() {
		all, _ := r.l.Attempts()
		t.Fatalf("left: %+v", all)
	}
}

// A repo whose name now belongs to another repository is refused: no
// instance.
func TestRefusedRepo(t *testing.T) {
	tg := target1
	tg.RepoID = 7 // not the ID GitHub gives the name now
	r := newRig(t, 1, tg)
	r.start()
	r.f.AddJob(repo, "burner-linux")
	time.Sleep(300 * time.Millisecond)
	if _, made, _ := r.env.counts(); made != 0 {
		t.Fatal("an instance for a refused repo")
	}
	if !strings.Contains(r.log.String(), "refused") {
		t.Fatalf("log:\n%s", r.log.String())
	}
}

// After a reconnect, a running attempt whose runner GitHub no longer counts as
// busy is marked ended: its demand doesn't stay stuck.
func TestReconcileAfterReconnect(t *testing.T) {
	r := newRig(t, 1)
	en := New(r.cfg)
	tg := en.targets[0]
	a, err := r.l.Begin(ledger.Spec{Forge: ForgeName, Repo: repo.String(), Queue: tg.Queue, Label: "burner-linux",
		Pool: "containers", Backend: "docker", Template: r.cfg.Template, HandlePrefix: "burner-linux"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	r.l.Created(a.ID, strings.Repeat("a", 64))
	r.l.RunnerRequested(a.ID, tg.Queue+"-abcdefghij")
	r.l.RunnerRegistered(a.ID, 99)
	r.l.Listening(a.ID)
	r.l.Running(a.ID)
	if n, _ := r.l.Supply(ForgeName, repo.String(), tg.Queue); n != 1 {
		t.Fatal(n)
	}
	en.handle(context.Background(), tg, forge.Event{Kind: forge.EventStats, Fresh: true})
	en.wg.Wait() // the reconcile a new session owes, in the background
	if n, _ := r.l.Supply(ForgeName, repo.String(), tg.Queue); n != 0 {
		t.Fatalf("still supplying %d after GitHub said the runner is gone", n)
	}
}

// The one-job secret: on stdin only; not in the command, its environment, the
// ledger, the journal or the log.
func TestSecretOnStdinOnly(t *testing.T) {
	r := newRig(t, 1)
	r.start()
	j := r.f.AddJob(repo, "burner-linux")
	r.until("runs", func() bool { return r.job(0).State == forgetest.Running })
	r.f.Finish(j.ID, "succeeded")
	r.until("everything goes", func() bool { live, _, _ := r.env.counts(); return live == 0 && r.ledgerEmpty() })
	r.env.mu.Lock()
	c, secret := r.env.execs[0], r.env.stdin[0]
	r.env.mu.Unlock()
	if !strings.HasPrefix(secret, "jit-burner-linux-m-") {
		t.Fatalf("stdin: %q", secret)
	}
	if strings.Contains(strings.Join(c.Args, " "), secret) || len(c.Env) != 0 {
		t.Fatalf("the secret or an environment in the command: %+v", c)
	}
	if strings.Contains(r.log.String(), secret) {
		t.Fatal("the secret is in the log")
	}
	filepath.Walk(r.dir, func(p string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			if b, _ := os.ReadFile(p); bytes.Contains(b, []byte(secret)) {
				t.Errorf("the secret is in %s", p)
			}
		}
		return nil
	})
}

func TestRunnerCommand(t *testing.T) {
	p := env.Profile{Shell: []string{"bash", "-lc"}, RunnerDir: "/home/runner"}
	c := RunnerCommand(p, "SECRET")
	if c.Env != nil || strings.Contains(strings.Join(c.Args, " "), "SECRET") || c.Dir != "/home/runner" || c.Args[0] != "bash" || c.Args[1] != "-lc" {
		t.Fatalf("%+v", c)
	}
	b, _ := io.ReadAll(c.Stdin)
	if string(b) != "SECRET\n" {
		t.Fatalf("stdin %q", b)
	}
}

func TestPrintable(t *testing.T) {
	if got := printable("a\x1b[2Jb\x07c", 100); got != "a[2Jbc" {
		t.Fatal(got)
	}
	if got := printable(strings.Repeat("x", 10)+"END", 3); got != "END" {
		t.Fatal(got)
	}
}

// GitHub's counts lag its "job ended" by a message: no instance is made for a
// job that is over (seen on 2026-11-29: made, then given up).
func TestNoInstanceForAJobThatIsOver(t *testing.T) {
	r := newRig(t, 2)
	r.f.LagCounts = true
	r.start()
	var jobs []forgetest.Job
	for range 3 {
		jobs = append(jobs, r.f.AddJob(repo, "burner-linux"))
	}
	r.until("two run", func() bool {
		n := 0
		for _, j := range r.f.Jobs() {
			if j.State == forgetest.Running {
				n++
			}
		}
		return n == 2
	})
	for _, j := range r.f.Jobs() {
		if j.State == forgetest.Running {
			r.f.Finish(j.ID, "succeeded")
		}
	}
	r.until("the third runs", func() bool { return r.job(2).State == forgetest.Running })
	r.f.Finish(jobs[2].ID, "succeeded")
	r.until("everything goes", func() bool { live, _, _ := r.env.counts(); return live == 0 && r.ledgerEmpty() })
	time.Sleep(500 * time.Millisecond)
	if _, made, _ := r.env.counts(); made != 3 {
		t.Fatalf("%d instances made for three jobs\n%s", made, r.log.String())
	}
}

// A check that fails before a job, or a template that isn't ready, takes no
// place: the pool stays free for other targets.
func TestNoPlaceBeforeTheChecks(t *testing.T) {
	r := newRig(t, 1)
	r.env.readyErr = errors.New("disk full")
	r.cfg.Pause = time.Hour
	r.start()
	r.f.AddJob(repo, "burner-linux")
	r.until("told", func() bool { return strings.Contains(r.log.String(), "environment isn't ready: disk full") })
	if n, _ := r.l.PoolUsage("containers"); n != 0 {
		t.Fatalf("%d places held for an attempt that never made an instance", n)
	}
	if all, _ := r.l.Attempts(); len(all) != 0 {
		t.Fatalf("attempts: %+v", all)
	}
}

// GitHub down at start: the target is made and watched once it answers.
func TestPreparedOnceGitHubAnswers(t *testing.T) {
	r := newRig(t, 1)
	r.f.SetDown(true)
	r.start()
	time.Sleep(100 * time.Millisecond)
	r.f.SetDown(false)
	r.f.AddJob(repo, "burner-linux")
	r.until("the job runs", func() bool { return r.job(0).State == forgetest.Running })
}

// A repo refused at start is checked again, and served once admitted.
func TestRefusedThenAdmitted(t *testing.T) {
	r := newRig(t, 1)
	r.cfg.RecheckRefused = 100 * time.Millisecond
	r.f.AddRepo(forge.RepoInfo{ID: 42, Repo: repo, Visibility: forge.Public, Admin: true, ActionsEnabled: true})
	r.start()
	r.until("refused", func() bool { return strings.Contains(r.log.String(), "refused") })
	r.f.AddRepo(forge.RepoInfo{ID: 42, Repo: repo, Visibility: forge.Private, Admin: true, ActionsEnabled: true})
	r.f.AddJob(repo, "burner-linux")
	r.until("the job runs", func() bool { return r.job(0).State == forgetest.Running })
}

// The repo is checked before each job: one whose name now belongs to another
// repository gets no instance, though its scale set was made.
func TestCheckedBeforeEachJob(t *testing.T) {
	r := newRig(t, 1)
	r.start()
	r.until("serving", func() bool { return strings.Contains(r.log.String(), "serving scale set") })
	r.f.AddRepo(forge.RepoInfo{ID: 99, Repo: repo, Visibility: forge.Private, Admin: true, ActionsEnabled: true})
	r.f.AddJob(repo, "burner-linux")
	r.until("refused", func() bool { return strings.Contains(r.log.String(), "refused") })
	time.Sleep(200 * time.Millisecond)
	if _, made, _ := r.env.counts(); made != 0 {
		t.Fatal("an instance for a repo whose name now belongs to another")
	}
}

// An Exec that fails before any job pauses the target: no instance after
// instance.
func TestFailingRunnerPauses(t *testing.T) {
	r := newRig(t, 1)
	r.cfg.Pause = time.Hour
	r.env.execErr = env.ErrNoExitCode
	r.start()
	r.f.AddJob(repo, "burner-linux")
	r.until("one made", func() bool { _, made, _ := r.env.counts(); return made >= 1 })
	time.Sleep(500 * time.Millisecond)
	if _, made, _ := r.env.counts(); made != 1 {
		t.Fatalf("%d instances for one job, with the target to pause", made)
	}
}

// A give-up that fails is tried again later, not at once.
func TestFailedGiveUpBacksOff(t *testing.T) {
	r := newRig(t, 1)
	r.cfg.NoJob = 100 * time.Millisecond
	r.cfg.Retry = time.Hour
	var removes atomic.Int64
	r.cfg.Settlers.Runners = func(string) (ledger.Runners, error) {
		return failingRunners{forgeRunners{r.f}, &removes}, nil
	}
	r.env.aloof = true
	r.start()
	r.f.AddJob(repo, "burner-linux")
	r.until("a give-up tried", func() bool { return removes.Load() >= 1 })
	time.Sleep(500 * time.Millisecond)
	if n := removes.Load(); n > 2 {
		t.Fatalf("%d removals tried in half a second", n)
	}
}

type failingRunners struct {
	forgeRunners
	n *atomic.Int64
}

func (f failingRunners) RemoveRunner(context.Context, string, int64) error {
	f.n.Add(1)
	return errors.New("GitHub answered 500")
}

// A runner still running after GitHub said its job ended is ended, and its
// place freed.
func TestLingeringRunnerEnded(t *testing.T) {
	r := newRig(t, 1)
	r.cfg.Linger = 200 * time.Millisecond
	r.env.linger = true
	r.start()
	j := r.f.AddJob(repo, "burner-linux")
	r.until("runs", func() bool { return r.job(0).State == forgetest.Running })
	r.f.Finish(j.ID, "succeeded")
	r.until("ended and gone", func() bool { live, _, _ := r.env.counts(); return live == 0 && r.ledgerEmpty() })
}

// Nothing is given up on counts GitHub isn't giving: while its session is
// down, a waiting runner whose job went is kept, until GitHub answers again.
func TestNothingGivenUpWhileDown(t *testing.T) {
	r := newRig(t, 1)
	r.f.HoldFor = time.Millisecond
	r.cfg.NoJob = time.Hour
	r.env.aloof = true
	r.start()
	j := r.f.AddJob(repo, "burner-linux")
	r.until("waits", func() bool { return strings.Contains(r.log.String(), "waits for a job") })
	r.f.SetDown(true)
	r.until("told down", func() bool { return strings.Contains(r.log.String(), "doesn't answer") })
	r.f.Cancel(j.ID)
	time.Sleep(400 * time.Millisecond)
	if strings.Contains(r.log.String(), ": given up,") {
		t.Fatalf("given up on counts from before the outage\n%s", r.log.String())
	}
	r.f.SetDown(false)
	r.until("given up once GitHub answers", func() bool { return strings.Contains(r.log.String(), ": given up,") })
}

// Reconcile: a running attempt whose runner GitHub has but no longer counts
// busy is ended; a waiting one GitHub counts busy is running.
func TestReconcileBusyAndNot(t *testing.T) {
	r := newRig(t, 2)
	en := New(r.cfg)
	tg := en.targets[0]
	q, _ := r.f.Queue(context.Background(), repo, tg.Queue, tg.Labels)
	tg.q = q
	mk := func(name string, running bool) ledger.Attempt {
		a, err := r.l.Begin(ledger.Spec{Forge: ForgeName, Repo: repo.String(), Queue: tg.Queue, Label: "burner-linux",
			Pool: "containers", Backend: "docker", Template: r.cfg.Template, HandlePrefix: "burner-linux"}, 2)
		if err != nil {
			t.Fatal(err)
		}
		one, _ := r.f.NewRunner(context.Background(), repo, q.ID, name)
		r.l.Created(a.ID, strings.Repeat("a", 64))
		r.l.RunnerRequested(a.ID, name)
		r.l.RunnerRegistered(a.ID, one.ID)
		r.l.Listening(a.ID)
		if running {
			r.l.Running(a.ID)
		}
		return a
	}
	idle := mk(tg.Queue+"-aaaaaaaaaa", true) // the ledger says running; GitHub: registered, not busy
	j := r.f.AddJob(repo, "burner-linux")
	_ = j
	busy := mk(tg.Queue+"-bbbbbbbbbb", false) // the ledger says waiting; GitHub: has a job
	ev := make(chan forge.Event, 10)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.f.Watch(ctx, repo, q, "x", func() int { return 2 }, ev)
	r.f.Online(repo, tg.Queue+"-bbbbbbbbbb")
	r.until("busy", func() bool { return r.job(0).State == forgetest.Running })
	if !en.reconcile(context.Background(), tg) {
		t.Fatal("not reconciled")
	}
	a1, _ := r.l.Get(idle.ID)
	a2, _ := r.l.Get(busy.ID)
	if !a1.JobEnded || a2.Phase != ledger.PhaseRunning {
		t.Fatalf("idle %+v\nbusy %+v", a1, a2)
	}
}

// A failed reconcile is tried again.
func TestReconcileRetried(t *testing.T) {
	r := newRig(t, 1)
	en := New(r.cfg)
	tg := en.targets[0]
	a, _ := r.l.Begin(ledger.Spec{Forge: ForgeName, Repo: repo.String(), Queue: tg.Queue, Label: "burner-linux",
		Pool: "containers", Backend: "docker", Template: r.cfg.Template, HandlePrefix: "burner-linux"}, 1)
	r.l.Created(a.ID, strings.Repeat("a", 64))
	r.l.RunnerRequested(a.ID, tg.Queue+"-abcdefghij")
	r.l.RunnerRegistered(a.ID, 99)
	r.l.Listening(a.ID)
	r.l.Running(a.ID)
	r.f.SetDown(true)
	tg.reconcile = true
	en.reconcileOwed(context.Background())
	en.wg.Wait()
	if !tg.reconcile {
		t.Fatal("a failed reconcile isn't owed any more")
	}
	r.f.SetDown(false)
	en.reconcileOwed(context.Background())
	en.wg.Wait()
	if got, _ := r.l.Get(a.ID); !got.JobEnded || tg.reconcile {
		t.Fatalf("%+v owed %v", got, tg.reconcile)
	}
}

// The capacity told: the target's own supply plus the pool's free places.
func TestCapacity(t *testing.T) {
	r := newRig(t, 3)
	en := New(r.cfg)
	tg := en.targets[0]
	if c := en.capacity(tg); c != 3 {
		t.Fatalf("an empty pool of three: %d", c)
	}
	a, _ := r.l.Begin(ledger.Spec{Forge: ForgeName, Repo: repo.String(), Queue: tg.Queue, Label: "burner-linux",
		Pool: "containers", Backend: "docker", Template: r.cfg.Template, HandlePrefix: "burner-linux"}, 3)
	other, _ := r.l.Begin(ledger.Spec{Forge: ForgeName, Repo: repo.String(), Queue: "another", Label: "burner-linux",
		Pool: "containers", Backend: "docker", Template: r.cfg.Template, HandlePrefix: "burner-linux"}, 3)
	_, _ = a, other
	if c := en.capacity(tg); c != 2 {
		t.Fatalf("own 1, another's 1, of 3: %d, want 1 + 1 free", c)
	}
}

// At start: a dead burner's attempts are settled, and leftover runners of our
// name that the ledger doesn't know are removed.
func TestStartSettlesAndCleans(t *testing.T) {
	r := newRig(t, 1)
	dead, err := ledger.Open(r.dir, ledger.Options{Self: ledger.ProcessOwner(999999, "gone")})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := dead.Begin(ledger.Spec{Forge: ForgeName, Repo: repo.String(), Queue: target1.Queue, Label: "burner-linux",
		Pool: "containers", Backend: "docker", Template: r.cfg.Template, HandlePrefix: "burner-linux"}, 1)
	r.env.Create(context.Background(), "", a.Handle)
	dead.Created(a.ID, strings.Repeat("a", 64))
	q, _ := r.f.Queue(context.Background(), repo, target1.Queue, target1.Labels)
	r.f.NewRunner(context.Background(), repo, q.ID, target1.Queue+"-leftover00")
	r.f.NewRunner(context.Background(), repo, q.ID, "someone-elses")
	r.start()
	r.until("settled", func() bool { live, _, _ := r.env.counts(); return live == 0 && r.ledgerEmpty() })
	r.until("leftover removed", func() bool {
		all, _ := r.f.Runners(context.Background(), repo)
		return len(all) == 1 && all[0].Name == "someone-elses"
	})
}

// The runner's command, run: the shell reads the secret from stdin and gives
// it to run.sh in its environment, on no command line.
func TestRunnerCommandRuns(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "run.sh"), []byte("#!/bin/sh\necho \"got=$ACTIONS_RUNNER_INPUT_JITCONFIG args=$*\"\n"), 0o755)
	c := RunnerCommand(env.Profile{Shell: []string{"bash", "-c"}, RunnerDir: dir}, "s3cr3t")
	cmd := exec.Command(c.Args[0], c.Args[1:]...)
	cmd.Dir, cmd.Stdin = c.Dir, c.Stdin
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "got=s3cr3t args=" {
		t.Fatalf("%v %q", err, out)
	}
}

// A runner that exits non-zero before any job is a job that didn't run: the
// target pauses.
func TestRunnerExitingEarlyPauses(t *testing.T) {
	r := newRig(t, 1)
	r.cfg.Pause = time.Hour
	r.env.execCode = 1
	r.start()
	r.f.AddJob(repo, "burner-linux")
	r.until("one made", func() bool { _, made, _ := r.env.counts(); return made >= 1 })
	r.until("paused", func() bool {
		r.en.mu.Lock()
		defer r.en.mu.Unlock()
		return time.Now().Before(r.en.targets[0].pauseUntil)
	})
	if _, made, _ := r.env.counts(); made != 1 {
		t.Fatalf("%d instances for one job, with the target to pause", made)
	}
}

// Reconcile, finding the job of a live runner ended, sets it to be ended if it
// lingers.
func TestReconcileSetsLinger(t *testing.T) {
	r := newRig(t, 1)
	en := New(r.cfg)
	tg := en.targets[0]
	a, _ := r.l.Begin(ledger.Spec{Forge: ForgeName, Repo: repo.String(), Queue: tg.Queue, Label: "burner-linux",
		Pool: "containers", Backend: "docker", Template: r.cfg.Template, HandlePrefix: "burner-linux"}, 1)
	r.l.Created(a.ID, strings.Repeat("a", 64))
	r.l.RunnerRequested(a.ID, tg.Queue+"-abcdefghij")
	r.l.RunnerRegistered(a.ID, 99)
	r.l.Listening(a.ID)
	r.l.Running(a.ID)
	en.cancels[a.ID] = func() {}
	if !en.reconcile(context.Background(), tg) {
		t.Fatal("not reconciled")
	}
	if _, ok := en.lingers[a.ID]; !ok {
		t.Fatal("a live runner whose job ended isn't set to be ended")
	}
}

// A job found ended at a reconnect, whose runner lingers, is ended after
// Linger and its place freed.
func TestReconciledEndEndsALingeringRunner(t *testing.T) {
	r := newRig(t, 1)
	r.cfg.Linger = 100 * time.Millisecond
	r.env.linger = true
	r.f.HoldFor = time.Millisecond
	r.start()
	j := r.f.AddJob(repo, "burner-linux")
	r.until("runs", func() bool { return r.job(0).State == forgetest.Running })
	q := r.f.Jobs()[0].QueueID
	r.f.Kill(q) // the listener goes; the job ends while it is away
	r.f.Finish(j.ID, "succeeded")
	r.until("ended and gone", func() bool { live, _, _ := r.env.counts(); return live == 0 && r.ledgerEmpty() })
}

// A job of ours ends and, in the same message, GitHub assigns the scale set
// the next: the counts are demand, though they may still have the job that
// ended, and no other message may come for five minutes (seen on
// 2026-11-29). The next job starts at once.
func TestNextJobInTheSameMessage(t *testing.T) {
	r := newRig(t, 1)
	r.f.NoFollowUp = true
	r.start()
	j1 := r.f.AddJob(repo, "burner-linux")
	r.f.AddJob(repo, "burner-linux")
	r.until("the first runs", func() bool { return r.job(0).State == forgetest.Running })
	r.f.Finish(j1.ID, "succeeded")
	r.until("the second runs", func() bool { return r.job(1).State == forgetest.Running })
}

// GitHub's counts right at once (as often on 2026-11-29): a job of ours ends,
// the counts in the same message have it gone and the next job assigned; no
// other message comes. The next job starts at once.
func TestCountsRightAtOnce(t *testing.T) {
	r := newRig(t, 2)
	r.f.LagCounts = false
	r.start()
	j1 := r.f.AddJob(repo, "burner-linux")
	j2 := r.f.AddJob(repo, "burner-linux")
	r.until("two run", func() bool { return r.job(0).State == forgetest.Running && r.job(1).State == forgetest.Running })
	r.f.AddJob(repo, "burner-linux") // waits for a place
	r.f.Finish(j1.ID, "succeeded")
	r.f.Finish(j2.ID, "succeeded")
	r.until("the third runs", func() bool { return r.job(2).State == forgetest.Running })
}

type fakeAttention struct {
	mu       sync.Mutex
	items    map[string]string
	remedies map[string]string
	log      []string
}

func (a *fakeAttention) Raise(key, cause, remedy string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.items == nil {
		a.items, a.remedies = map[string]string{}, map[string]string{}
	}
	if _, ok := a.items[key]; !ok {
		a.log = append(a.log, "+"+key)
	}
	a.items[key], a.remedies[key] = cause, remedy
}

func (a *fakeAttention) item(key string) (cause, remedy string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.items[key], a.remedies[key]
}

func (a *fakeAttention) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.items)
}

func (a *fakeAttention) keys() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var ks []string
	for k := range a.items {
		ks = append(ks, k)
	}
	return ks
}

func (a *fakeAttention) Clear(key string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.items[key]; ok {
		a.log = append(a.log, "-"+key)
		delete(a.items, key)
	}
}

func (a *fakeAttention) has(key string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.items[key]
	return ok
}

// A template that isn't ready, and a repo refused, are on the attention list
// while they last.
func TestAttentionItems(t *testing.T) {
	r := newRig(t, 1)
	att := &fakeAttention{}
	r.cfg.Attention = att
	r.cfg.Pause = 50 * time.Millisecond
	r.env.readyErr = errors.New("Docker doesn't answer")
	r.start()
	r.f.AddJob(repo, "burner-linux")
	r.until("raised", func() bool { return att.has("ready:docker") })
	r.env.mu.Lock()
	r.env.readyErr = nil
	r.env.mu.Unlock()
	r.until("cleared and running", func() bool { return !att.has("ready:docker") && r.job(0).State == forgetest.Running })

	r2 := newRig(t, 1)
	att2 := &fakeAttention{}
	r2.cfg.Attention = att2
	r2.cfg.RecheckRefused = 50 * time.Millisecond
	r2.f.AddRepo(forge.RepoInfo{ID: 42, Repo: repo, Visibility: forge.Public, Admin: true, ActionsEnabled: true})
	r2.start()
	r2.until("refused", func() bool { return att2.has("refused:octo/demo") })
	r2.f.AddRepo(forge.RepoInfo{ID: 42, Repo: repo, Visibility: forge.Private, Admin: true, ActionsEnabled: true})
	r2.until("admitted", func() bool { return !att2.has("refused:octo/demo") })
}

type countAwake struct {
	mu   sync.Mutex
	n    int
	most int
}

func (c *countAwake) Hold()     { c.mu.Lock(); c.n++; c.most = max(c.most, c.n); c.mu.Unlock() }
func (c *countAwake) Release()  { c.mu.Lock(); c.n--; c.mu.Unlock() }
func (c *countAwake) held() int { c.mu.Lock(); defer c.mu.Unlock(); return c.n }

// The host is held awake while a job runs, and no longer.
func TestAwakeWhileAJobRuns(t *testing.T) {
	r := newRig(t, 1)
	aw := &countAwake{}
	r.cfg.Awake = aw
	r.start()
	if aw.held() != 0 {
		t.Fatal("held with no job")
	}
	j := r.f.AddJob(repo, "burner-linux")
	r.until("held while it runs", func() bool { return r.job(0).State == forgetest.Running && aw.held() == 1 })
	r.f.Finish(j.ID, "succeeded")
	r.until("let go after", func() bool { live, _, _ := r.env.counts(); return live == 0 && aw.held() == 0 })
}

// A new runner image is used by the next attempt; the line a runner prints
// goes to the job's log, not burner's.
func TestNewTemplateAndJobLines(t *testing.T) {
	r := newRig(t, 1)
	var mu sync.Mutex
	var jobLines []string
	r.cfg.JobLog = func(handle, l string) { mu.Lock(); jobLines = append(jobLines, handle+" "+l); mu.Unlock() }
	r.start()
	j := r.f.AddJob(repo, "burner-linux")
	r.until("runs", func() bool { return r.job(0).State == forgetest.Running })
	r.en.SetTemplate("", "img@sha256:"+strings.Repeat("c", 64))
	r.f.Finish(j.ID, "succeeded")
	r.until("gone", func() bool { return r.ledgerEmpty() })
	r.f.AddJob(repo, "burner-linux")
	r.until("the next runs", func() bool { return r.job(1).State == forgetest.Running })
	all, _ := r.l.Attempts()
	if len(all) != 1 || !strings.HasSuffix(all[0].Template, strings.Repeat("c", 64)) {
		t.Fatalf("the next attempt's template: %+v", all)
	}
	r.env.mu.Lock()
	used := slices.Clone(r.env.templates)
	r.env.mu.Unlock()
	if len(used) != 2 || !strings.HasSuffix(used[0], strings.Repeat("b", 64)) || !strings.HasSuffix(used[1], strings.Repeat("c", 64)) {
		t.Fatalf("the images instances were made of: %q", used)
	}
	h, _, _ := r.l.History(5)
	if len(h) != 1 || !strings.HasSuffix(h[0].Template, strings.Repeat("b", 64)) {
		t.Fatalf("the first kept its own: %+v", h)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(jobLines) == 0 || !strings.Contains(strings.Join(jobLines, "\n"), lineListening) {
		t.Fatalf("job lines: %q", jobLines)
	}
}

func TestSnapshot(t *testing.T) {
	r := newRig(t, 1)
	r.start()
	r.until("watched", func() bool {
		s := r.en.Snapshot()
		return len(s) == 1 && s[0].Watched && s[0].Connected
	})
	if s := r.en.Snapshot()[0]; s.Repo != "octo/demo" || s.Queue != "burner-linux-m" || s.ScaleSet == 0 {
		t.Fatalf("%+v", s)
	}
}

// The runner's trace stays out of the job log, and the job log is bounded.
func TestJobLogFilteredAndBounded(t *testing.T) {
	r := newRig(t, 1)
	var mu sync.Mutex
	var got []string
	r.cfg.JobLog = func(_, l string) { mu.Lock(); got = append(got, l); mu.Unlock() }
	extra := []string{"[RUNNER 2026-11-30 INFO Terminal] WRITE LINE: x", "[WORKER 2026-11-30 INFO x] y"}
	for i := 0; i < 400; i++ {
		extra = append(extra, fmt.Sprintf("line %d", i))
	}
	r.env.extraLines = extra
	r.start()
	j := r.f.AddJob(repo, "burner-linux")
	r.until("runs", func() bool { return r.job(0).State == forgetest.Running })
	r.f.Finish(j.ID, "succeeded")
	r.until("gone", func() bool { return r.ledgerEmpty() })
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 300 {
		t.Fatalf("%d job lines\n%s", len(got), r.log.String())
	}
	for _, l := range got {
		if strings.HasPrefix(l, "[RUNNER") || strings.HasPrefix(l, "[WORKER") {
			t.Fatalf("the runner's trace in the job log: %q", l)
		}
	}
}

// An item clears when its cause is put right, though no job comes to check it.
func TestAttentionClearsWithoutAJob(t *testing.T) {
	r := newRig(t, 1)
	att := &fakeAttention{}
	r.cfg.Attention = att
	r.cfg.Retry = 50 * time.Millisecond
	r.cfg.RecheckRefused = 50 * time.Millisecond
	r.cfg.Pause = time.Hour
	r.env.readyErr = errors.New("Docker doesn't answer")
	r.start()
	j := r.f.AddJob(repo, "burner-linux")
	r.until("raised", func() bool { return att.has("ready:docker") })
	r.f.Cancel(j.ID) // no job any more
	r.env.mu.Lock()
	r.env.readyErr = nil
	r.env.mu.Unlock()
	r.until("cleared, no job", func() bool { return !att.has("ready:docker") })

	r.until("serving", func() bool { return strings.Contains(r.log.String(), "serving scale set") })
	r.f.AddRepo(forge.RepoInfo{ID: 99, Repo: repo, Visibility: forge.Private, Admin: true, ActionsEnabled: true})
	r.en.admit(context.Background(), r.en.targets[0])
	if !att.has("refused:octo/demo") {
		t.Fatal("not refused")
	}
	r.f.AddRepo(forge.RepoInfo{ID: 42, Repo: repo, Visibility: forge.Private, Admin: true, ActionsEnabled: true})
	r.until("admitted again, no job", func() bool { return !att.has("refused:octo/demo") })
}

func TestSnapshotDoesntShare(t *testing.T) {
	r := newRig(t, 1)
	en := New(r.cfg)
	s := en.Snapshot()
	s[0].Labels[0] = "changed"
	if en.targets[0].Labels[0] != "burner-linux" {
		t.Fatal("a snapshot changed the engine's labels")
	}
}

// The host is held from the runner's "Running job", not before: a runner
// that waits holds nothing.
func TestAwakeOnlyWithAJob(t *testing.T) {
	r := newRig(t, 1)
	aw := &countAwake{}
	r.cfg.Awake = aw
	r.cfg.NoJob = time.Hour
	r.env.aloof = true
	r.start()
	r.f.AddJob(repo, "burner-linux")
	r.until("waits", func() bool { return strings.Contains(r.log.String(), "waits for a job") })
	time.Sleep(100 * time.Millisecond)
	if aw.held() != 0 {
		t.Fatal("held for a runner without a job")
	}
}

type refusingForge struct {
	*forgetest.Fake
	err error
}

func (f refusingForge) Check(ctx context.Context, r forge.Repo) (forge.RepoInfo, error) {
	if f.err != nil {
		return forge.RepoInfo{}, f.err
	}
	return f.Fake.Check(ctx, r)
}

var errSignIn = errors.New("GitHub doesn't accept the token")

// burner's sign-in failing is on the list; it clears once GitHub takes it.
func TestSignInAttention(t *testing.T) {
	r := newRig(t, 1)
	att := &fakeAttention{}
	r.cfg.Attention = att
	r.cfg.SignIn = func(err error) bool { return errors.Is(err, errSignIn) }
	r.cfg.Forge = refusingForge{r.f, errSignIn}
	en := New(r.cfg)
	en.admit(context.Background(), en.targets[0])
	if !att.has("sign-in") {
		t.Fatal("not raised")
	}
	en.c.Forge = refusingForge{r.f, nil}
	en.admit(context.Background(), en.targets[0])
	if att.has("sign-in") {
		t.Fatal("not cleared")
	}
}

// Cleanup that failed three times is on the list.
func TestCleanupAttention(t *testing.T) {
	r := newRig(t, 1)
	att := &fakeAttention{}
	r.cfg.Attention = att
	r.cfg.Settlers.Instances = func(string) (ledger.Instances, error) { return brokenInstances{}, nil }
	en := New(r.cfg)
	a, _ := r.l.Begin(ledger.Spec{Forge: ForgeName, Repo: repo.String(), Queue: "q", Label: "burner-linux",
		Pool: "containers", Backend: "docker", Template: r.cfg.Template, HandlePrefix: "burner-linux"}, 1)
	r.l.Created(a.ID, strings.Repeat("a", 64))
	for i := 0; i < 4; i++ {
		r.l.Settle(context.Background(), a.ID, "x", r.cfg.Settlers)
	}
	en.recover(context.Background(), false)
	if !att.has("cleanup") {
		got, _ := r.l.Get(a.ID)
		t.Fatalf("not raised: tries %d", got.Tries)
	}
}

type brokenInstances struct{}

func (brokenInstances) Find(context.Context, string) (bool, error) { return true, nil }
func (brokenInstances) Destroy(context.Context, string, string) error {
	return errors.New("Docker doesn't answer")
}

// A job the reconcile finds over counts as over: GitHub's counts may still
// have it, and no instance is made for it (seen on a slow CI runner, where the
// reconcile of a session's first counts came after the job's end).
func TestReconciledEndNotRemade(t *testing.T) {
	r := newRig(t, 1)
	en := New(r.cfg)
	tg := en.targets[0]
	a, _ := r.l.Begin(ledger.Spec{Forge: ForgeName, Repo: repo.String(), Queue: tg.Queue, Label: "burner-linux",
		Pool: "containers", Backend: "docker", Template: r.cfg.Template, HandlePrefix: "burner-linux"}, 1)
	r.l.Created(a.ID, strings.Repeat("a", 64))
	r.l.RunnerRequested(a.ID, tg.Queue+"-abcdefghij")
	r.l.RunnerRegistered(a.ID, 99)
	r.l.Listening(a.ID)
	r.l.Running(a.ID)
	tg.stats = forge.Stats{Assigned: 1}
	en.reconcile(context.Background(), tg)
	if n, _ := r.l.Supply(ForgeName, repo.String(), tg.Queue); n != 0 {
		t.Fatal(n)
	}
	if c := tg.endingCount(time.Now()); c != 1 {
		t.Fatalf("the job found over isn't counted: %d", c)
	}
}

// burner down --wait: a waiting runner is given up, the job under way
// finishes, no new job is taken, and Run returns.
func TestDrain(t *testing.T) {
	r := newRig(t, 2)
	r.start()
	j := r.f.AddJob(repo, "burner-linux")
	r.until("the ledger has the job running", func() bool {
		all, _ := r.l.Attempts()
		return len(all) == 1 && all[0].Phase == ledger.PhaseRunning
	})
	if err := r.en.Drain(true); !errors.Is(err, ErrBusy) {
		t.Fatalf("idle-only drain with a job under way: %v", err)
	}
	if r.en.Draining() {
		t.Fatal("a refused drain drains")
	}
	if err := r.en.Drain(false); err != nil {
		t.Fatal(err)
	}
	r.f.AddJob(repo, "burner-linux") // comes while draining: not taken
	time.Sleep(200 * time.Millisecond)
	select {
	case <-r.done:
		t.Fatal("returned with a job under way")
	default:
	}
	r.f.Finish(j.ID, "succeeded")
	select {
	case <-r.done:
	case <-time.After(10 * time.Second):
		t.Fatalf("Run didn't return\n%s", r.log.String())
	}
	r.cancel = nil
	if _, made, _ := r.env.counts(); made != 1 {
		t.Fatalf("%d instances made", made)
	}
	if r.job(1).State != forgetest.Waiting {
		t.Fatalf("the second job: %v", r.job(1).State)
	}
}

// A drain with only a runner waiting gives it up and returns.
func TestDrainWaiting(t *testing.T) {
	r := newRig(t, 1)
	r.cfg.NoJob = time.Hour
	r.env.aloof = true // a runner that waits and takes no job
	r.start()
	r.f.AddJob(repo, "burner-linux")
	r.until("waits", func() bool { return strings.Contains(r.log.String(), "waits for a job") })
	if err := r.en.Drain(true); err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.done:
	case <-time.After(10 * time.Second):
		t.Fatalf("Run didn't return\n%s", r.log.String())
	}
	r.cancel = nil
	if !strings.Contains(r.log.String(), "burner is stopping") {
		t.Fatal(r.log.String())
	}
	r.until("nothing left", func() bool {
		live, _, _ := r.env.counts()
		return live == 0 && r.ledgerEmpty() && r.noRunners()
	})
}

// rigKinds is a rig with two kinds, each with its own fake environment and
// pool: containers and macOS VMs.
func rigKinds(t *testing.T) (*rig, *fakeEnv, *fakeEnv) {
	mac := Target{Repo: repo, RepoID: 42, Queue: "burner-macos-m", Labels: []string{"burner-macos", "self-hosted", "macOS", "ARM64"},
		Pool: "macos", HandlePrefix: "burner-macos", Kind: "macos"}
	lin := target1
	lin.Kind = "linux"
	r := newRig(t, 1, lin, mac)
	vm := newFakeEnv(t, r.f)
	r.cfg.Kinds = map[string]Kind{
		"linux": {Env: r.env, Backend: "docker", Template: r.cfg.Template},
		"macos": {Env: vm, Backend: "vmpal", Template: "golden-mac"},
	}
	r.cfg.Env, r.cfg.Backend, r.cfg.Template = nil, "", ""
	r.cfg.Settlers.Instances = func(b string) (ledger.Instances, error) {
		switch b {
		case "docker":
			return r.env, nil
		case "vmpal":
			return vm, nil
		}
		return nil, fmt.Errorf("no backend %q", b)
	}
	return r, r.env, vm
}

// A container job and a VM job at the same time, each in its own
// environment and its own pool (step 6, case 6).
func TestTwoKindsAtOnce(t *testing.T) {
	r, docker, vm := rigKinds(t)
	r.start()
	jl := r.f.AddJob(repo, "burner-linux")
	jm := r.f.AddJob(repo, "burner-macos")
	r.until("both run", func() bool { return r.job(0).State == forgetest.Running && r.job(1).State == forgetest.Running })
	if l, _, _ := docker.counts(); l != 1 {
		t.Fatalf("%d containers", l)
	}
	if l, _, _ := vm.counts(); l != 1 {
		t.Fatalf("%d VMs", l)
	}
	all, _ := r.l.Attempts()
	backends := map[string]string{}
	for _, a := range all {
		backends[a.Pool] = a.Backend + " " + a.Template
	}
	if backends["containers"] != "docker "+r.cfg.Kinds["linux"].Template || backends["macos"] != "vmpal golden-mac" {
		t.Fatalf("attempts: %v", backends)
	}
	vm.mu.Lock()
	tm := slices.Clone(vm.templates)
	vm.mu.Unlock()
	if !slices.Equal(tm, []string{"golden-mac"}) {
		t.Fatalf("the VM was made from %v", tm)
	}
	r.f.Finish(jl.ID, "succeeded")
	r.f.Finish(jm.ID, "succeeded")
	r.until("all gone", func() bool { return r.ledgerEmpty() && r.noRunners() })
}

// A template that isn't ready: jobs of that kind wait, the attention item
// says why with its remedy, the other kinds go on, and it clears when the
// template is back, without waiting out a pause (step 6, case 8).
func TestOneKindNotReady(t *testing.T) {
	r, _, vm := rigKinds(t)
	att := &fakeAttention{}
	r.cfg.Attention = att
	r.cfg.Pause = time.Hour // the job runs when the template is back, not when a pause ends
	vm.readyErr = &env.NotReady{Key: "template", Cause: `VMPal has no VM named "golden-mac"`, Remedy: "make it"}
	r.start()
	r.f.AddJob(repo, "burner-macos")
	jl := r.f.AddJob(repo, "burner-linux")
	r.until("the linux job runs", func() bool { return r.job(1).State == forgetest.Running })
	r.until("raised", func() bool { return att.has("ready:macos") })
	if c, rem := att.item("ready:macos"); !strings.Contains(c, "the macos environment can't take a job") || !strings.Contains(c, "no VM named") ||
		!strings.Contains(rem, "make it") {
		t.Fatalf("cause %q, remedy %q", c, rem)
	}
	if att.has("ready:linux") || att.has("ready:docker") {
		t.Fatal("the other kind was put on the list")
	}
	if r.job(0).State != forgetest.Waiting {
		t.Fatal("the macOS job ran without its template")
	}
	if _, made, _ := vm.counts(); made != 0 {
		t.Fatal("a VM was made")
	}
	if n, _ := r.l.PoolUsage("macos"); n != 0 {
		t.Fatal("a place was taken")
	}
	// A full disk is its own item. The first isn't cleared for it: Ready
	// names the first thing wrong, which says nothing of the rest.
	vm.mu.Lock()
	vm.readyErr = &env.NotReady{Key: "disk", Cause: "the disk has 1.0 GB left", Remedy: "free some room"}
	vm.mu.Unlock()
	r.until("the disk's item", func() bool { return att.has("disk:macos") })
	if !att.has("ready:macos") {
		t.Fatal("the template's item was cleared with the template still not seen ready")
	}
	// Said just after the item is raised: waited for.
	r.until("the changed reason is said", func() bool {
		return strings.Contains(r.log.String(), "the macos environment isn't ready: the disk has 1.0 GB left")
	})
	vm.mu.Lock()
	vm.readyErr = nil
	vm.mu.Unlock()
	r.until("cleared, and the job runs", func() bool {
		return !att.has("disk:macos") && !att.has("ready:macos") && r.job(0).State == forgetest.Running
	})
	r.f.Finish(jl.ID, "succeeded")
	r.f.Finish(r.job(0).ID, "succeeded")
	r.until("all gone", func() bool { return r.ledgerEmpty() })
}

// "No room now" (two macOS VMs run already) is nothing made and tried again
// later: no attention item, no place held, and the job runs when there is
// room (step 6).
func TestNoRoomIsNotAnError(t *testing.T) {
	r, _, vm := rigKinds(t)
	att := &fakeAttention{}
	r.cfg.Attention = att
	vm.readyErr = fmt.Errorf("%w: this Mac runs 2 macOS VMs already", env.ErrNoRoom)
	r.start()
	r.f.AddJob(repo, "burner-macos")
	r.until("said", func() bool { return strings.Contains(r.log.String(), "nothing is made, and it is tried again") })
	time.Sleep(200 * time.Millisecond) // several tries
	if att.count() != 0 {
		t.Fatalf("an attention item for no room: %v", att.keys())
	}
	if n := strings.Count(r.log.String(), "nothing is made"); n != 1 {
		t.Fatalf("said %d times", n)
	}
	if all, _ := r.l.Attempts(); len(all) != 0 {
		t.Fatal("an attempt was begun")
	}
	if h, _, _ := r.l.History(10); len(h) != 0 {
		t.Fatalf("the history has %d lines for tries that made nothing", len(h))
	}
	// The start itself refused (VMs burner can't see): the clone that was
	// made is destroyed, nothing is left, and it is tried again.
	vm.mu.Lock()
	vm.readyErr, vm.startErr = nil, fmt.Errorf("%w: this Mac runs two macOS VMs already", env.ErrNoRoom)
	vm.mu.Unlock()
	r.until("made and destroyed", func() bool {
		l, made, _ := vm.counts()
		return made >= 1 && l == 0 && r.ledgerEmpty()
	})
	if att.count() != 0 {
		t.Fatalf("an attention item for no room: %v", att.keys())
	}
	if !strings.Contains(r.log.String(), "nothing is kept of it, and it is tried again later") {
		t.Fatalf("log:\n%s", r.log.String())
	}
	vm.mu.Lock()
	vm.startErr = nil
	vm.mu.Unlock()
	r.until("the job runs", func() bool { return r.job(0).State == forgetest.Running })
	if n, _ := r.l.PoolUsage("macos"); n != 1 {
		t.Fatalf("%d places", n)
	}
	r.f.Finish(r.job(0).ID, "succeeded")
	r.until("all gone", func() bool { return r.ledgerEmpty() })
}

// A VM can take longer to make than GitHub keeps an assignment without a
// runner. The withdrawal alone changes nothing: the instance being made
// isn't given up, no second one is made for the job assigned again, and the
// runner, when it comes up, takes it (section 12, step 6).
func TestRunnerUpAfterWithdrawal(t *testing.T) {
	r, _, vm := rigKinds(t)
	r.f.Reassign = 150 * time.Millisecond // GitHub's five minutes
	vm.createWait = make(chan struct{})
	r.start()
	r.f.AddJob(repo, "burner-macos")
	r.until("withdrawn, and assigned again", func() bool {
		return strings.Count(r.log.String(), "an assignment ended without a runner") >= 2
	})
	if all, _ := r.l.Attempts(); len(all) != 1 || all[0].Settling {
		t.Fatalf("the attempt whose VM is being made: %+v", all)
	}
	close(vm.createWait)
	r.until("the job runs", func() bool { return r.job(0).State == forgetest.Running })
	if _, made, _ := vm.counts(); made != 1 {
		t.Fatalf("%d VMs were made for one job", made)
	}
	if strings.Contains(r.log.String(), "given up") {
		t.Fatalf("the runner was given up:\n%s", r.log.String())
	}
	r.f.Finish(r.job(0).ID, "succeeded")
	r.until("all gone", func() bool { return r.ledgerEmpty() && r.noRunners() })
}

// Two macOS jobs with the pool at one: the second waits, then runs (step 6,
// case 5).
func TestTwoVMJobsOnePlace(t *testing.T) {
	r, _, vm := rigKinds(t)
	r.start()
	j1 := r.f.AddJob(repo, "burner-macos")
	r.f.AddJob(repo, "burner-macos")
	r.until("one runs", func() bool { return r.job(0).State == forgetest.Running || r.job(1).State == forgetest.Running })
	time.Sleep(150 * time.Millisecond)
	if _, _, most := vm.counts(); most != 1 {
		t.Fatalf("%d VMs at once with a pool of one", most)
	}
	first, second := 0, 1
	if r.job(1).State == forgetest.Running {
		first, second = 1, 0
	}
	_ = j1
	if r.job(second).State != forgetest.Waiting {
		t.Fatal("the second job didn't wait")
	}
	r.f.Finish(r.job(first).ID, "succeeded")
	r.until("the second runs", func() bool { return r.job(second).State == forgetest.Running })
	r.f.Finish(r.job(second).ID, "succeeded")
	r.until("all gone", func() bool { return r.ledgerEmpty() && r.noRunners() })
	if _, made, most := vm.counts(); made != 2 || most != 1 {
		t.Fatalf("made %d, most %d", made, most)
	}
}

// A create that says it made nothing (the handle is the name of a VM that
// was there already) is never settled by its handle: Destroy isn't asked for
// it, which by that name would delete a VM burner didn't make.
func TestNothingMadeIsNeverDestroyed(t *testing.T) {
	r, _, vm := rigKinds(t)
	vm.createErr = fmt.Errorf("%w: a VM of that name exists already", env.ErrNothingMade)
	r.start()
	r.f.AddJob(repo, "burner-macos")
	r.until("tried", func() bool { return strings.Contains(r.log.String(), "making the instance") })
	r.until("settled", func() bool { return r.ledgerEmpty() })
	vm.mu.Lock()
	defer vm.mu.Unlock()
	if len(vm.destroys) != 0 {
		t.Fatalf("Destroy was asked for %v", vm.destroys)
	}
}

// A target whose kind this machine doesn't have (a config naming one) holds
// nothing up and makes nothing.
func TestUnknownKind(t *testing.T) {
	odd := Target{Repo: repo, RepoID: 42, Queue: "burner-odd-m", Labels: []string{"burner-odd"}, Pool: "odd", HandlePrefix: "burner-odd", Kind: "odd"}
	lin := target1
	lin.Kind = "linux"
	r := newRig(t, 1, lin, odd)
	r.cfg.Kinds = map[string]Kind{"linux": {Env: r.env, Backend: "docker", Template: r.cfg.Template}}
	r.cfg.Env, r.cfg.Backend, r.cfg.Template = nil, "", ""
	r.start()
	r.f.AddJob(repo, "burner-odd")
	jl := r.f.AddJob(repo, "burner-linux")
	r.until("the linux job runs", func() bool { return r.job(1).State == forgetest.Running })
	r.until("said", func() bool { return strings.Contains(r.log.String(), `no "odd" environment on this machine`) })
	if n, _ := r.l.PoolUsage("odd"); n != 0 {
		t.Fatal("a place was taken")
	}
	r.f.Finish(jl.ID, "succeeded")
	r.until("gone", func() bool { return r.ledgerEmpty() })
}
