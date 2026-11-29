package forgetest

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/burner-ci/burner/internal/forge"
	"github.com/burner-ci/burner/internal/ledger"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

var (
	repo  = forge.Repo{Owner: "octo", Name: "demo"}
	other = forge.Repo{Owner: "octo", Name: "other"}
)

func setup(t *testing.T) (*Fake, *clock) {
	c := &clock{t: time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)}
	f := New()
	f.Now = c.now
	f.AddRepo(forge.RepoInfo{ID: 1, Repo: repo, Visibility: forge.Private, Admin: true, ActionsEnabled: true})
	f.AddRepo(forge.RepoInfo{ID: 2, Repo: other, Visibility: forge.Private, Admin: true, ActionsEnabled: true})
	return f, c
}

// watch runs a watcher and returns its events.
func watch(t *testing.T, f *Fake, q forge.Queue, owner string, capacity int) (<-chan forge.Event, context.CancelFunc, <-chan error) {
	return watchFunc(t, f, q, owner, func() int { return capacity }, make(chan forge.Event, 1000))
}

func watchFunc(t *testing.T, f *Fake, q forge.Queue, owner string, capacity func() int, ev chan forge.Event) (<-chan forge.Event, context.CancelFunc, <-chan error) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.Watch(ctx, repo, q, owner, capacity, ev) }()
	t.Cleanup(cancel)
	return ev, cancel, done
}

func next(t *testing.T, ev <-chan forge.Event, kind forge.EventKind) forge.Event {
	t.Helper()
	timeout := time.After(3 * time.Second)
	for {
		select {
		case e := <-ev:
			if e.Kind == kind {
				return e
			}
		case <-timeout:
			t.Fatalf("no event of kind %d", kind)
		}
	}
}

// none fails if an event of kind comes within d.
func none(t *testing.T, ev <-chan forge.Event, kind forge.EventKind, d time.Duration) {
	t.Helper()
	timeout := time.After(d)
	for {
		select {
		case e := <-ev:
			if e.Kind == kind {
				t.Fatalf("an event of kind %d: %+v", kind, e)
			}
		case <-timeout:
			return
		}
	}
}

func TestOneSessionPerScaleSet(t *testing.T) {
	f, _ := setup(t)
	q, _ := f.Queue(context.Background(), repo, "burner-linux-a", []string{"burner-linux"})
	ev1, _, _ := watch(t, f, q, "a", 1)
	if e := next(t, ev1, forge.EventStats); !e.Fresh {
		t.Fatal("the first counts of a session aren't marked fresh")
	}
	ev2, _, _ := watch(t, f, q, "b", 1) // another name: refused all the same
	next(t, ev2, forge.EventSessionHeld)
}

func TestKilledSessionHolds(t *testing.T) {
	f, c := setup(t)
	q, _ := f.Queue(context.Background(), repo, "burner-linux-a", []string{"burner-linux"})
	ev, _, done := watch(t, f, q, "a", 1)
	next(t, ev, forge.EventStats)
	f.Kill(q.ID)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	ev2, _, _ := watch(t, f, q, "a", 1)
	next(t, ev2, forge.EventSessionHeld)
	c.add(74 * time.Second)
	next(t, ev2, forge.EventSessionHeld)
	c.add(2 * time.Second)
	if e := next(t, ev2, forge.EventStats); !e.Fresh {
		t.Fatal("not a fresh session")
	}
}

// Kill ends a watcher even while it is stuck handing over an event.
func TestKillUnblocksAWatcher(t *testing.T) {
	f, _ := setup(t)
	q, _ := f.Queue(context.Background(), repo, "burner-linux-a", []string{"burner-linux"})
	_, _, done := watchFunc(t, f, q, "a", func() int { return 1 }, make(chan forge.Event)) // nobody reads
	time.Sleep(20 * time.Millisecond)
	f.Kill(q.ID)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("a killed watcher still runs")
	}
}

// What a session didn't deliver, the next session does, after its fresh counts.
func TestUndeliveredGoToTheNextSession(t *testing.T) {
	f, c := setup(t)
	q, _ := f.Queue(context.Background(), repo, "burner-linux-a", []string{"burner-linux"})
	stuck := make(chan forge.Event)
	_, _, done := watchFunc(t, f, q, "a", func() int { return 1 }, stuck)
	<-stuck // the fresh counts
	j := f.AddJob(repo, "burner-linux")
	time.Sleep(20 * time.Millisecond) // assigned, and not taken
	f.Kill(q.ID)
	<-done
	c.add(76 * time.Second)
	ev, _, _ := watch(t, f, q, "a", 1)
	if e := next(t, ev, forge.EventStats); !e.Fresh || e.Stats.Assigned != 1 {
		t.Fatalf("%+v", e)
	}
	if e := next(t, ev, forge.EventJobAssigned); e.JobID != j.ID+".1" {
		t.Fatalf("%+v", e)
	}
}

func TestCleanStopFreesAtOnce(t *testing.T) {
	f, _ := setup(t)
	q, _ := f.Queue(context.Background(), repo, "burner-linux-a", []string{"burner-linux"})
	ev, cancel, done := watch(t, f, q, "a", 1)
	next(t, ev, forge.EventStats)
	cancel()
	<-done
	ev2, _, _ := watch(t, f, q, "a", 1)
	if e := next(t, ev2, forge.EventStats); !e.Fresh {
		t.Fatal("not fresh")
	}
}

// GitHub stopping answering ends the session, which then holds the scale set
// as a dead one does; the watcher says so and goes on.
func TestDownMidSession(t *testing.T) {
	f, c := setup(t)
	q, _ := f.Queue(context.Background(), repo, "burner-linux-a", []string{"burner-linux"})
	ev, _, done := watch(t, f, q, "a", 1)
	next(t, ev, forge.EventStats)
	f.SetDown(true)
	next(t, ev, forge.EventDisconnected)
	f.SetDown(false)
	next(t, ev, forge.EventSessionHeld)
	c.add(76 * time.Second)
	if e := next(t, ev, forge.EventStats); !e.Fresh {
		t.Fatal("not fresh")
	}
	select {
	case err := <-done:
		t.Fatalf("the watcher stopped: %v", err)
	default:
	}
}

// A scale set that is gone ends its watcher with forge.ErrNoQueue.
func TestQueueGoneEndsWatch(t *testing.T) {
	f, _ := setup(t)
	q, _ := f.Queue(context.Background(), repo, "burner-linux-a", []string{"burner-linux"})
	ev, _, done := watch(t, f, q, "a", 1)
	next(t, ev, forge.EventStats)
	f.DeleteQueue(context.Background(), repo, q.ID)
	select {
	case err := <-done:
		if !errors.Is(err, forge.ErrNoQueue) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the watcher goes on")
	}
	if err := f.DeleteQueue(context.Background(), repo, q.ID); err != nil {
		t.Fatalf("deleting it again: %v", err)
	}
}

// Capacity is the scale set's total, running jobs included: at 2, with one
// running, one more is assigned, and no third.
func TestCapacityIsTotal(t *testing.T) {
	f, _ := setup(t)
	q, _ := f.Queue(context.Background(), repo, "burner-linux-a", []string{"burner-linux"})
	ev, _, _ := watch(t, f, q, "a", 2)
	next(t, ev, forge.EventStats)
	j1 := f.AddJob(repo, "burner-linux")
	next(t, ev, forge.EventJobAssigned)
	r, _ := f.NewRunner(context.Background(), repo, q.ID, "r1")
	f.Online(r.Name)
	if f.Jobs()[0].State != Running {
		t.Fatal("not running")
	}
	f.AddJob(repo, "burner-linux")
	f.AddJob(repo, "burner-linux")
	next(t, ev, forge.EventJobAssigned)
	none(t, ev, forge.EventJobAssigned, 100*time.Millisecond)
	f.Finish(j1.ID, "succeeded")
	next(t, ev, forge.EventJobAssigned)
}

// The capacity callback can ask the fake things: it isn't called under its lock.
func TestCapacityAskedOutsideTheLock(t *testing.T) {
	f, _ := setup(t)
	q, _ := f.Queue(context.Background(), repo, "burner-linux-a", []string{"burner-linux"})
	ev, _, _ := watchFunc(t, f, q, "a", func() int { return len(f.Jobs()) + 1 }, make(chan forge.Event, 100))
	next(t, ev, forge.EventStats)
	f.AddJob(repo, "burner-linux")
	next(t, ev, forge.EventJobAssigned)
}

// Counts come with messages: none while nothing happens.
func TestCountsOnlyWithMessages(t *testing.T) {
	f, _ := setup(t)
	q, _ := f.Queue(context.Background(), repo, "burner-linux-a", []string{"burner-linux"})
	ev, _, _ := watch(t, f, q, "a", 1)
	next(t, ev, forge.EventStats)
	none(t, ev, forge.EventStats, 100*time.Millisecond)
	f.AddJob(repo, "burner-linux")
	next(t, ev, forge.EventJobAssigned)
	if e := next(t, ev, forge.EventStats); e.Stats.Assigned != 1 {
		t.Fatalf("%+v", e.Stats)
	}
}

// Demand counts running jobs, and "job started" comes late.
func TestDemandAndLateStart(t *testing.T) {
	f, c := setup(t)
	q, _ := f.Queue(context.Background(), repo, "burner-linux-a", []string{"burner-linux", "self-hosted", "Linux", "ARM64"})
	ev, _, _ := watch(t, f, q, "a", 2)
	next(t, ev, forge.EventStats)
	j := f.AddJob(repo, "burner-linux")
	next(t, ev, forge.EventJobAssigned)
	r, _ := f.NewRunner(context.Background(), repo, q.ID, "burner-linux-m-1")
	f.Online(r.Name)
	none(t, ev, forge.EventJobStarted, 100*time.Millisecond)
	c.add(50 * time.Second)
	if e := next(t, ev, forge.EventJobStarted); e.RunnerName != r.Name {
		t.Fatal(e)
	}
	if e := next(t, ev, forge.EventStats); e.Stats.Running != 1 || e.Stats.Assigned != 1 {
		t.Fatalf("a running job isn't counted in demand: %+v", e.Stats)
	}
	if err := f.RemoveRunner(context.Background(), repo, r.ID); !errors.Is(err, ledger.ErrRunnerBusy) {
		t.Fatalf("a busy runner removed: %v", err)
	}
	f.Finish(j.ID, "succeeded")
	if e := next(t, ev, forge.EventJobEnded); e.Result != "succeeded" || e.RunnerName != r.Name {
		t.Fatal(e)
	}
	if _, found, err := f.FindRunner(context.Background(), repo, r.Name); found || err != nil {
		t.Fatal("a one-job runner stayed registered", err)
	}
}

// A short job: started is told with the end, not before it.
func TestShortJobToldAtTheEnd(t *testing.T) {
	f, _ := setup(t)
	q, _ := f.Queue(context.Background(), repo, "burner-linux-a", []string{"burner-linux"})
	ev, _, _ := watch(t, f, q, "a", 1)
	j := f.AddJob(repo, "burner-linux")
	next(t, ev, forge.EventJobAssigned)
	r, _ := f.NewRunner(context.Background(), repo, q.ID, "r1")
	f.Online(r.Name)
	if f.Jobs()[0].State != Running {
		t.Fatal("not running")
	}
	none(t, ev, forge.EventJobStarted, 100*time.Millisecond)
	f.Finish(j.ID, "succeeded")
	next(t, ev, forge.EventJobStarted)
	next(t, ev, forge.EventJobEnded)
}

// A runner takes its job on GitHub's side: with no listener at all.
func TestRunnerTakesAJobWithoutAListener(t *testing.T) {
	f, _ := setup(t)
	q, _ := f.Queue(context.Background(), repo, "burner-linux-a", []string{"burner-linux"})
	ev, cancel, done := watch(t, f, q, "a", 1)
	f.AddJob(repo, "burner-linux")
	next(t, ev, forge.EventJobAssigned)
	cancel()
	<-done
	r, _ := f.NewRunner(context.Background(), repo, q.ID, "r1")
	f.Online(r.Name)
	if js := f.Jobs(); js[0].State != Running || js[0].Runner != "r1" {
		t.Fatalf("%+v", js[0])
	}
}

// An assignment no runner takes is withdrawn after five minutes, told as
// ended, canceled, with no runner; the job is assigned again under a new ID.
func TestAssignmentWithdrawnAfterFiveMinutes(t *testing.T) {
	f, c := setup(t)
	a, _ := f.Queue(context.Background(), repo, "burner-linux-a", []string{"burner-linux"})
	b, _ := f.Queue(context.Background(), repo, "burner-linux-b", []string{"burner-linux"})
	evA, _, _ := watch(t, f, a, "a", 1)
	f.AddJob(repo, "burner-linux")
	first := next(t, evA, forge.EventJobAssigned)
	evB, _, _ := watch(t, f, b, "b", 1)
	next(t, evB, forge.EventStats)
	c.add(4*time.Minute + 59*time.Second)
	none(t, evA, forge.EventJobEnded, 50*time.Millisecond)
	c.add(time.Second)
	end := next(t, evA, forge.EventJobEnded)
	if end.JobID != first.JobID || end.Result != "canceled" || end.RunnerName != "" {
		t.Fatalf("%+v", end)
	}
	again := next(t, evA, forge.EventJobAssigned) // A has room again, and comes first
	if again.JobID == first.JobID {
		t.Fatal("the same job ID")
	}
	if js := f.Jobs(); js[0].State != Waiting || js[0].QueueID != a.ID {
		t.Fatalf("%+v", js[0])
	}
}

// A scale set has no labels but its own: matched in any case, every label the
// job asks for must be one of them, and self-hosted isn't implied.
func TestLabels(t *testing.T) {
	f, _ := setup(t)
	q, _ := f.Queue(context.Background(), repo, "burner-linux-a", []string{"burner-linux", "self-hosted", "Linux", "ARM64"})
	bare, _ := f.Queue(context.Background(), repo, "bare", []string{"burner-bare"})
	watch(t, f, q, "a", 10)
	watch(t, f, bare, "b", 10)
	cases := []struct {
		labels []string
		queue  int
	}{
		{[]string{"burner-linux"}, q.ID},
		{[]string{"BURNER-LINUX", "self-hosted", "linux", "arm64"}, q.ID},
		{[]string{"burner-linux", "X64"}, 0},
		{[]string{"self-hosted", "burner-bare"}, 0}, // no implicit self-hosted
		{[]string{"burner-bare"}, bare.ID},
		{[]string{"ubuntu-latest"}, 0},
	}
	for _, c := range cases {
		f.AddJob(repo, c.labels...)
	}
	time.Sleep(50 * time.Millisecond)
	for i, j := range f.Jobs() {
		if j.QueueID != cases[i].queue {
			t.Errorf("%v: assigned to %d, want %d", j.Labels, j.QueueID, cases[i].queue)
		}
	}
}

// Two scale sets with one label: a job goes to one with room; with both full,
// the next waits in GitHub's queue until one has.
func TestTwoScaleSetsOneLabel(t *testing.T) {
	f, _ := setup(t)
	a, _ := f.Queue(context.Background(), repo, "burner-linux-a", []string{"burner-linux"})
	b, _ := f.Queue(context.Background(), repo, "burner-linux-b", []string{"burner-linux"})
	watch(t, f, a, "a", 1)
	watch(t, f, b, "b", 1)
	j1 := f.AddJob(repo, "burner-linux")
	f.AddJob(repo, "burner-linux")
	f.AddJob(repo, "burner-linux")
	time.Sleep(50 * time.Millisecond)
	js := f.Jobs()
	if js[0].QueueID == 0 || js[1].QueueID == 0 || js[0].QueueID == js[1].QueueID || js[2].QueueID != 0 {
		t.Fatalf("%+v", js)
	}
	f.Cancel(j1.ID)
	time.Sleep(50 * time.Millisecond)
	if got := f.Jobs()[2].QueueID; got != js[0].QueueID {
		t.Fatalf("the third job went to %d, want the one freed (%d)", got, js[0].QueueID)
	}
}

// A runner name is taken once per repo; another repo's queue or runner isn't
// this repo's.
func TestRunnersBelongToTheirRepo(t *testing.T) {
	f, _ := setup(t)
	q, _ := f.Queue(context.Background(), repo, "burner-linux-a", []string{"burner-linux"})
	r, err := f.NewRunner(context.Background(), repo, q.ID, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.NewRunner(context.Background(), repo, q.ID, "R1"); err == nil {
		t.Error("a name taken twice")
	}
	if _, err := f.NewRunner(context.Background(), other, q.ID, "r2"); !errors.Is(err, forge.ErrNoQueue) {
		t.Errorf("a runner on another repo's scale set: %v", err)
	}
	if err := f.RemoveRunner(context.Background(), other, r.ID); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := f.FindRunner(context.Background(), repo, "r1"); !found {
		t.Error("removed through another repo")
	}
	if err := f.Watch(context.Background(), other, q, "x", func() int { return 1 }, make(chan forge.Event, 1)); !errors.Is(err, forge.ErrNoQueue) {
		t.Errorf("watched through another repo: %v", err)
	}
}
