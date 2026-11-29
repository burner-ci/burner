// Package forgetest has a fake forge that behaves as GitHub's scale sets were
// seen to on 2026-11-29 (section 7): one session per scale set, and a killed
// listener's session holding it for a while; "job started" told late; demand
// that counts running jobs; jobs matched on a scale set's own labels only, in
// any case. Tests drive jobs and runners through it.
package forgetest

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/burner-ci/burner/internal/forge"
	"github.com/burner-ci/burner/internal/ledger"
)

// Fake is the forge. Zero values take GitHub's observed behaviour.
type Fake struct {
	// HoldFor is how long a killed listener's session keeps holding its scale
	// set (GitHub: about 75 seconds).
	HoldFor time.Duration
	// StartedLate is how long "job started" waits after the job started
	// (GitHub: up to one long poll, about 50 seconds).
	StartedLate time.Duration
	// Poll is the watcher's tick.
	Poll time.Duration
	Now  func() time.Time

	mu      sync.Mutex
	repos   map[string]forge.RepoInfo
	queues  map[int]*queue
	runners map[int64]*runner
	jobs    []*Job
	nextID  int64
	down    bool
}

type queue struct {
	q        forge.Queue
	repo     string
	session  *session
	capacity func() int
}

type session struct {
	owner  string
	killed time.Time // zero: alive
	events []forge.Event
	kill   chan struct{}
}

type runner struct {
	id      int64
	name    string
	repo    string
	queueID int
	online  bool
	job     *Job
}

// Job is a job as the fake holds it.
type Job struct {
	ID        string
	Repo      string
	Labels    []string
	QueueID   int // 0: not assigned to any scale set
	State     string
	Runner    string
	Result    string
	started   time.Time
	toldBegin bool
}

// Job states.
const (
	Waiting = "waiting" // queued on GitHub, maybe assigned to a scale set
	Running = "running"
	Done    = "done"
)

// New is a fake with GitHub's timings and a real clock.
func New() *Fake {
	return &Fake{HoldFor: 75 * time.Second, StartedLate: 50 * time.Second, Poll: 10 * time.Millisecond, Now: time.Now,
		repos: map[string]forge.RepoInfo{}, queues: map[int]*queue{}, runners: map[int64]*runner{}}
}

var _ forge.Forge = (*Fake)(nil)

func key(r forge.Repo) string { return strings.ToLower(r.String()) }

// AddRepo makes a repo the fake knows.
func (f *Fake) AddRepo(info forge.RepoInfo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.repos[key(info.Repo)] = info
}

// SetDown makes every call fail, as when GitHub doesn't answer.
func (f *Fake) SetDown(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
}

func (f *Fake) check() error {
	if f.down {
		return fmt.Errorf("fake: GitHub doesn't answer")
	}
	return nil
}

func (f *Fake) Check(_ context.Context, r forge.Repo) (forge.RepoInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.check(); err != nil {
		return forge.RepoInfo{}, err
	}
	info, ok := f.repos[key(r)]
	if !ok {
		return forge.RepoInfo{}, forge.ErrNoRepo
	}
	return info, nil
}

func (f *Fake) Queue(_ context.Context, r forge.Repo, name string, labels []string) (forge.Queue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.check(); err != nil {
		return forge.Queue{}, err
	}
	for _, q := range f.queues {
		if q.repo == key(r) && q.q.Name == name {
			q.q.Labels = slices.Clone(labels)
			return q.q, nil
		}
	}
	f.nextID++
	q := &queue{q: forge.Queue{ID: int(f.nextID), Name: name, Labels: slices.Clone(labels)}, repo: key(r)}
	f.queues[q.q.ID] = q
	return q.q, nil
}

func (f *Fake) DeleteQueue(_ context.Context, r forge.Repo, id int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.check(); err != nil {
		return err
	}
	delete(f.queues, id)
	for rid, x := range f.runners {
		if x.queueID == id {
			delete(f.runners, rid)
		}
	}
	return nil
}

// Watch holds the queue's one session and tells its events at every poll.
func (f *Fake) Watch(ctx context.Context, r forge.Repo, q forge.Queue, owner string, capacity func() int, events chan<- forge.Event) error {
	send := func(e forge.Event) bool {
		select {
		case events <- e:
			return true
		case <-ctx.Done():
			return false
		}
	}
	for {
		f.mu.Lock()
		qq, ok := f.queues[q.ID]
		var held bool
		var s *session
		switch {
		case f.down:
		case !ok:
			f.mu.Unlock()
			return fmt.Errorf("fake: no scale set %d", q.ID)
		case qq.session != nil && (qq.session.killed.IsZero() || f.Now().Before(qq.session.killed.Add(f.HoldFor))):
			held = true
		default:
			s = &session{owner: owner, kill: make(chan struct{})}
			qq.session, qq.capacity = s, capacity
			f.assign()
			s.events = append(s.events, forge.Event{Kind: forge.EventStats, Stats: f.stats(q.ID), Fresh: true})
		}
		down := f.down
		f.mu.Unlock()
		if s != nil {
			err := f.serve(ctx, q.ID, s, send)
			f.mu.Lock()
			killed := !s.killed.IsZero()
			if qq.session == s && !killed {
				qq.session = nil // closed, as a listener that stops cleanly closes it
			}
			f.mu.Unlock()
			if killed {
				return nil // the listener died: nothing more of it, and its session stays
			}
			return err
		}
		kind := forge.EventSessionHeld
		if down {
			kind = forge.EventDisconnected
		}
		if !held && !down {
			continue
		}
		if !send(forge.Event{Kind: kind, Err: fmt.Errorf("fake: scale set %d already has an active session", q.ID)}) {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(f.Poll):
		}
	}
}

// serve tells a session's events until ctx ends (nil after a kill).
func (f *Fake) serve(ctx context.Context, queueID int, s *session, send func(forge.Event) bool) error {
	for {
		f.mu.Lock()
		f.assign()
		f.tell()
		if q, ok := f.queues[queueID]; ok && q.session == s {
			s.events = append(s.events, forge.Event{Kind: forge.EventStats, Stats: f.stats(queueID)})
		}
		evs := s.events
		s.events = nil
		f.mu.Unlock()
		for _, e := range evs {
			if !send(e) {
				return ctx.Err()
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.kill:
			return nil
		case <-time.After(f.Poll):
		}
	}
}

// Kill is the listener of a queue dying without closing its session: its Watch
// returns and the session keeps holding the scale set for HoldFor.
func (f *Fake) Kill(queueID int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if q, ok := f.queues[queueID]; ok && q.session != nil {
		q.session.killed = f.Now()
		close(q.session.kill)
	}
}

func (f *Fake) emit(queueID int, e forge.Event) {
	if q, ok := f.queues[queueID]; ok && q.session != nil && q.session.killed.IsZero() {
		q.session.events = append(q.session.events, e)
	}
}

// matches is GitHub's rule: every label the job asks for is one of the scale
// set's, in any case. A scale set has no label but its own.
func matches(job, queue []string) bool {
	for _, l := range job {
		if !slices.ContainsFunc(queue, func(q string) bool { return strings.EqualFold(q, l) }) {
			return false
		}
	}
	return true
}

func (f *Fake) assigned(queueID int) int {
	n := 0
	for _, j := range f.jobs {
		if j.QueueID == queueID && j.State != Done {
			n++
		}
	}
	return n
}

// assign gives waiting jobs to a matching scale set that has room (by its
// watcher's capacity), as GitHub does; a job no scale set with room matches
// waits in GitHub's own queue.
func (f *Fake) assign() {
	for _, j := range f.jobs {
		if j.State != Waiting || j.QueueID != 0 {
			continue
		}
		for _, id := range f.queueIDs() {
			q := f.queues[id]
			if q.repo != j.Repo || !matches(j.Labels, q.q.Labels) || q.session == nil || !q.session.killed.IsZero() {
				continue
			}
			room := 0
			if q.capacity != nil {
				room = q.capacity()
			}
			if f.assigned(id) >= room+f.running(id) {
				continue
			}
			j.QueueID = id
			f.emit(id, forge.Event{Kind: forge.EventJobAssigned, JobID: j.ID, Labels: j.Labels})
			break
		}
	}
	// An idle online runner of the scale set takes any of its assigned jobs.
	for _, j := range f.jobs {
		if j.State != Waiting || j.QueueID == 0 {
			continue
		}
		for _, x := range f.runnerList() {
			if x.queueID == j.QueueID && x.online && x.job == nil {
				x.job, j.State, j.Runner, j.started = j, Running, x.name, f.Now()
				break
			}
		}
	}
}

func (f *Fake) running(queueID int) int {
	n := 0
	for _, j := range f.jobs {
		if j.QueueID == queueID && j.State == Running {
			n++
		}
	}
	return n
}

// tell sends "job started" once it is StartedLate old.
func (f *Fake) tell() {
	for _, j := range f.jobs {
		if j.State == Running && !j.toldBegin && !f.Now().Before(j.started.Add(f.StartedLate)) {
			j.toldBegin = true
			f.emit(j.QueueID, forge.Event{Kind: forge.EventJobStarted, JobID: j.ID, RunnerName: j.Runner})
		}
	}
}

func (f *Fake) stats(queueID int) forge.Stats {
	s := forge.Stats{Assigned: f.assigned(queueID), Running: f.running(queueID)}
	for _, x := range f.runners {
		if x.queueID == queueID {
			s.Registered++
			if x.job != nil {
				s.Busy++
			} else if x.online {
				s.Idle++
			}
		}
	}
	return s
}

func (f *Fake) queueIDs() []int {
	ids := make([]int, 0, len(f.queues))
	for id := range f.queues {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func (f *Fake) runnerList() []*runner {
	out := make([]*runner, 0, len(f.runners))
	for _, x := range f.runners {
		out = append(out, x)
	}
	slices.SortFunc(out, func(a, b *runner) int { return int(a.id - b.id) })
	return out
}

// AddJob queues a job on a repo with the labels it asks for.
func (f *Fake) AddJob(r forge.Repo, labels ...string) *Job {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	j := &Job{ID: fmt.Sprintf("job-%d", f.nextID), Repo: key(r), Labels: labels, State: Waiting}
	f.jobs = append(f.jobs, j)
	return j
}

// Online is a runner starting: it listens, and takes a job of its scale set.
func (f *Fake) Online(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, x := range f.runners {
		if x.name == name {
			x.online = true
		}
	}
}

// Finish ends a running job; the one-job runner removes its own registration.
func (f *Fake) Finish(jobID, result string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, j := range f.jobs {
		if j.ID != jobID || j.State == Done {
			continue
		}
		wasRunning := j.State == Running
		j.State, j.Result = Done, result
		if wasRunning {
			if !j.toldBegin {
				j.toldBegin = true // told with its end, as GitHub does for a short job
				f.emit(j.QueueID, forge.Event{Kind: forge.EventJobStarted, JobID: j.ID, RunnerName: j.Runner})
			}
			for id, x := range f.runners {
				if x.job == j {
					delete(f.runners, id)
				}
			}
		}
		if j.QueueID != 0 {
			f.emit(j.QueueID, forge.Event{Kind: forge.EventJobEnded, JobID: j.ID, RunnerName: j.Runner, Result: result})
		}
	}
}

// Cancel cancels a job: one not yet running ends canceled, with no runner.
func (f *Fake) Cancel(jobID string) { f.Finish(jobID, "canceled") }

// Jobs returns a copy of the jobs.
func (f *Fake) Jobs() []Job {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Job, len(f.jobs))
	for i, j := range f.jobs {
		out[i] = *j
	}
	return out
}

func (f *Fake) NewRunner(_ context.Context, r forge.Repo, queueID int, name string) (forge.OneJobRunner, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.check(); err != nil {
		return forge.OneJobRunner{}, err
	}
	if _, ok := f.queues[queueID]; !ok {
		return forge.OneJobRunner{}, fmt.Errorf("fake: no scale set %d", queueID)
	}
	f.nextID++
	f.runners[f.nextID] = &runner{id: f.nextID, name: name, repo: key(r), queueID: queueID}
	return forge.OneJobRunner{ID: f.nextID, Name: name, Secret: "jit-" + name}, nil
}

func (f *Fake) Runners(_ context.Context, r forge.Repo) ([]forge.RunnerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.check(); err != nil {
		return nil, err
	}
	var out []forge.RunnerInfo
	for _, x := range f.runnerList() {
		if x.repo == key(r) {
			st := "offline"
			if x.online {
				st = "online"
			}
			out = append(out, forge.RunnerInfo{ID: x.id, Name: x.name, Status: st, Busy: x.job != nil})
		}
	}
	return out, nil
}

func (f *Fake) FindRunner(ctx context.Context, r forge.Repo, name string) (int64, bool, error) {
	all, err := f.Runners(ctx, r)
	if err != nil {
		return 0, false, err
	}
	for _, x := range all {
		if strings.EqualFold(x.Name, name) {
			return x.ID, true, nil
		}
	}
	return 0, false, nil
}

func (f *Fake) RemoveRunner(_ context.Context, r forge.Repo, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.check(); err != nil {
		return err
	}
	x, ok := f.runners[id]
	if !ok {
		return nil
	}
	if x.job != nil {
		return fmt.Errorf("fake: runner %s: %w", x.name, ledger.ErrRunnerBusy)
	}
	delete(f.runners, id)
	return nil
}
