package engine

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
}

func newFakeEnv(t *testing.T, f *forgetest.Fake) *fakeEnv {
	return &fakeEnv{t: t, f: f, live: map[string]bool{}, kill: map[string]chan struct{}{}}
}

func (e *fakeEnv) Profile(string) (env.Profile, error) {
	return env.Profile{OS: "Linux", Arch: "ARM64", Pool: "linux", User: "runner", RunnerDir: "/home/runner", Shell: []string{"bash", "-lc"}}, nil
}
func (e *fakeEnv) Ready(context.Context, string) error { return nil }
func (e *fakeEnv) Create(_ context.Context, _, handle string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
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
func (e *fakeEnv) Start(context.Context, string) error { return nil }
func (e *fakeEnv) Destroy(_ context.Context, handle, _ string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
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
	hang, aloof := e.hang, e.aloof
	e.mu.Unlock()
	name := strings.TrimPrefix(secret, "jit-")
	if !hang {
		if !aloof {
			e.f.Online(repo, name)
		}
		fmt.Fprintln(out, "√ Connected to GitHub")
		fmt.Fprintln(out, lineListening)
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
			if j.State == forgetest.Done {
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
		NoJob: 2 * time.Second, Pause: 50 * time.Millisecond,
	}
	return r
}

var target1 = Target{Repo: repo, RepoID: 42, Queue: "burner-linux-m", Labels: []string{"burner-linux", "self-hosted", "Linux", "ARM64"},
	Pool: "containers", HandlePrefix: "burner-linux"}

func (r *rig) start() {
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel, r.done = cancel, make(chan struct{})
	en := New(r.cfg)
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
	h, _, _ := r.l.History(10)
	if len(h) != 1 || (h[0].Outcome != "succeeded" && h[0].Outcome != "runner exited 0") {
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
	if !strings.Contains(r.log.String(), "its scale set has no job for it") {
		t.Fatalf("log:\n%s", r.log.String())
	}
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
	r.start()
	r.f.AddJob(repo, "burner-linux")
	r.f.AddJob(repo, "burner-linux")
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
