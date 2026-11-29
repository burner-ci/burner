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

var repo = forge.Repo{Owner: "octo", Name: "demo"}

func setup(t *testing.T) (*Fake, *clock) {
	c := &clock{t: time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)}
	f := New()
	f.Now = c.now
	f.AddRepo(forge.RepoInfo{ID: 1, Repo: repo, Visibility: forge.Private, Admin: true, ActionsEnabled: true})
	return f, c
}

// watch runs a watcher and returns its events.
func watch(t *testing.T, f *Fake, q forge.Queue, owner string, capacity int) (<-chan forge.Event, context.CancelFunc, <-chan error) {
	ctx, cancel := context.WithCancel(context.Background())
	ev := make(chan forge.Event, 1000)
	done := make(chan error, 1)
	go func() { done <- f.Watch(ctx, repo, q, owner, func() int { return capacity }, ev) }()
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
	for {
		e := next(t, ev, forge.EventStats)
		if e.Stats.Running == 1 {
			if e.Stats.Assigned != 1 {
				t.Fatalf("a running job isn't counted in demand: %+v", e.Stats)
			}
			break
		}
	}
	select {
	case e := <-drain(ev, forge.EventJobStarted, 100*time.Millisecond):
		t.Fatalf("job started told at once: %+v", e)
	default:
	}
	c.add(50 * time.Second)
	if e := next(t, ev, forge.EventJobStarted); e.RunnerName != r.Name {
		t.Fatal(e)
	}
	if err := f.RemoveRunner(context.Background(), repo, r.ID); !errors.Is(err, ledger.ErrRunnerBusy) {
		t.Fatalf("a busy runner removed: %v", err)
	}
	f.Finish(j.ID, "succeeded")
	if e := next(t, ev, forge.EventJobEnded); e.Result != "succeeded" || e.RunnerName != r.Name {
		t.Fatal(e)
	}
	if _, found, _ := f.FindRunner(context.Background(), repo, r.Name); found {
		t.Fatal("a one-job runner stayed registered")
	}
}

// A short job: started and ended are told together.
func TestShortJobToldAtTheEnd(t *testing.T) {
	f, _ := setup(t)
	q, _ := f.Queue(context.Background(), repo, "burner-linux-a", []string{"burner-linux"})
	ev, _, _ := watch(t, f, q, "a", 1)
	j := f.AddJob(repo, "burner-linux")
	r, _ := f.NewRunner(context.Background(), repo, q.ID, "r1")
	f.Online(r.Name)
	for f.Jobs()[0].State != Running {
		time.Sleep(time.Millisecond)
	}
	f.Finish(j.ID, "succeeded")
	next(t, ev, forge.EventJobStarted)
	next(t, ev, forge.EventJobEnded)
}

// drain returns the first event of kind within d, or a closed channel.
func drain(ev <-chan forge.Event, kind forge.EventKind, d time.Duration) <-chan forge.Event {
	out := make(chan forge.Event, 1)
	timeout := time.After(d)
	for {
		select {
		case e := <-ev:
			if e.Kind == kind {
				out <- e
				return out
			}
		case <-timeout:
			return make(chan forge.Event)
		}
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
	var jobs []*Job
	for _, c := range cases {
		jobs = append(jobs, f.AddJob(repo, c.labels...))
	}
	time.Sleep(50 * time.Millisecond)
	for i, j := range f.Jobs() {
		if j.QueueID != cases[i].queue {
			t.Errorf("%v: assigned to %d, want %d", jobs[i].Labels, j.QueueID, cases[i].queue)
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
	j1, j2, j3 := f.AddJob(repo, "burner-linux"), f.AddJob(repo, "burner-linux"), f.AddJob(repo, "burner-linux")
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
	_, _ = j2, j3
}
