// Package forgetest has a fake forge that behaves as GitHub's scale sets were
// seen to on 2026-11-29 (section 7):
//
//   - one session per scale set; a killed listener's session, or one GitHub
//     stopped answering, holds it for a while;
//   - capacity is the scale set's total: a job is assigned while the scale set
//     has fewer assigned (running included) than its watcher last said;
//   - counts come with messages only, and with every new session (fresh);
//   - "job started" told late, or with the end for a short job;
//   - an assignment that gets no runner is withdrawn after five minutes (ended,
//     canceled, no runner) and the job assigned again under a new job ID;
//   - events a session didn't deliver go to the next session;
//   - jobs matched on a scale set's own labels only, in any case;
//   - a runner name is taken once per repo.
//
// Tests drive jobs and runners through it.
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
	// HoldFor is how long a dead session keeps holding its scale set
	// (GitHub: 63 to 75 seconds).
	HoldFor time.Duration
	// StartedLate is how long "job started" waits after the job started
	// (GitHub: up to one long poll, about 50 seconds).
	StartedLate time.Duration
	// Reassign is how long an assignment waits for a runner before GitHub
	// withdraws it and assigns the job again (GitHub: 5 minutes).
	Reassign time.Duration
	// Poll is the watcher's tick.
	Poll time.Duration
	// LagCounts makes the counts that come with an end (a job's, or an
	// assignment's) those from before the message, as GitHub's were seen to
	// be at times on 2026-11-29; counts with an assignment alone are right. A
	// later message brings them as they are.
	LagCounts bool
	// GitHub's counts were also seen right at once, as without LagCounts.
	// NoFollowUp: with LagCounts, no message brings the counts right; the
	// next message that comes for another reason does (as GitHub did when it
	// had assigned another job in the same message).
	NoFollowUp bool
	Now        func() time.Time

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
	capacity int           // as its watcher last told it
	pending  []forge.Event // what no session has delivered yet
	stale    bool          // the last message's counts were behind: a follow-up is owed
	prev     forge.Stats   // the counts as of the last message, or the session's start
}

type session struct {
	owner string
	dead  time.Time // zero: alive; else when it stopped being listened to
	down  bool      // it died of GitHub not answering, not of its listener
	kill  chan struct{}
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
	ID         string // the fake's own, for tests to name it by
	Repo       string
	Labels     []string
	QueueID    int    // 0: not assigned to any scale set
	Assignment string // the job ID the forge tells for its current assignment
	State      string
	Runner     string
	Result     string
	assignedAt time.Time
	tries      int
	started    time.Time
	toldBegin  bool
}

// Job states.
const (
	Waiting = "waiting" // queued on GitHub, maybe assigned to a scale set
	Running = "running"
	Done    = "done"
)

// New is a fake with GitHub's timings and a real clock.
func New() *Fake {
	return &Fake{HoldFor: 75 * time.Second, StartedLate: 50 * time.Second, Reassign: 5 * time.Minute,
		Poll: 10 * time.Millisecond, Now: time.Now,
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

// SetDown makes every call fail, as when GitHub doesn't answer. A session
// under way ends with it, and holds its scale set for HoldFor from then, as a
// session that couldn't be closed does.
func (f *Fake) SetDown(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
	if down {
		for _, q := range f.queues {
			if q.session != nil && q.session.dead.IsZero() {
				q.session.dead, q.session.down = f.Now(), true
				close(q.session.kill)
			}
		}
	}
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

// queueOf is a queue of repo r, or an error as GitHub's 404.
func (f *Fake) queueOf(r forge.Repo, id int) (*queue, error) {
	q, ok := f.queues[id]
	if !ok || q.repo != key(r) {
		return nil, fmt.Errorf("fake: %s has no scale set %d: %w", r, id, forge.ErrNoQueue)
	}
	return q, nil
}

// DeleteQueue deletes a scale set and its runners. Gone already is success.
func (f *Fake) DeleteQueue(_ context.Context, r forge.Repo, id int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.check(); err != nil {
		return err
	}
	q, ok := f.queues[id]
	if !ok {
		return nil
	}
	if q.repo != key(r) {
		return fmt.Errorf("fake: scale set %d isn't %s's", id, r)
	}
	if q.session != nil && q.session.dead.IsZero() {
		close(q.session.kill)
	}
	delete(f.queues, id)
	for rid, x := range f.runners {
		if x.queueID == id {
			delete(f.runners, rid)
		}
	}
	for _, j := range f.jobs {
		if j.QueueID == id && j.State == Waiting {
			j.QueueID, j.Assignment = 0, ""
		}
	}
	return nil
}

// Watch holds the queue's one session and tells its events. capacity is
// asked before every poll, outside the fake's lock.
func (f *Fake) Watch(ctx context.Context, r forge.Repo, q forge.Queue, owner string, capacity func() int, events chan<- forge.Event) error {
	for {
		c := capacity()
		f.mu.Lock()
		qq, err := f.queueOf(r, q.ID)
		var s *session
		var kind forge.EventKind
		switch {
		case f.down:
			kind = forge.EventDisconnected
		case err != nil:
			f.mu.Unlock()
			return err
		case qq.session != nil && (qq.session.dead.IsZero() || f.Now().Before(qq.session.dead.Add(f.HoldFor))):
			kind = forge.EventSessionHeld
		default:
			s = &session{owner: owner, kill: make(chan struct{})}
			qq.session, qq.capacity = s, c
			qq.stale, qq.prev = false, f.stats(q.ID) // a new session's counts are whole
			f.assign()
			// The counts of a new session come first, then what the last one
			// didn't deliver.
			// Counts left undelivered are stale: GitHub's come with the
			// session's answer, never queued.
			kept := []forge.Event{{Kind: forge.EventStats, Stats: f.stats(q.ID), Fresh: true}}
			for _, e := range qq.pending {
				if e.Kind != forge.EventStats {
					kept = append(kept, e)
				}
			}
			qq.pending = kept
		}
		f.mu.Unlock()
		if s != nil {
			err := f.serve(ctx, q.ID, s, capacity, events)
			f.mu.Lock()
			dead := !s.dead.IsZero()
			gone := f.queues[q.ID] == nil
			if !dead && qq.session == s {
				qq.session = nil // closed, as a listener that stops cleanly closes it
			}
			down := s.down
			f.mu.Unlock()
			switch {
			case ctx.Err() != nil:
				return ctx.Err()
			case gone:
				return fmt.Errorf("fake: scale set %d: %w", q.ID, forge.ErrNoQueue)
			case dead && !down:
				return nil // the listener was killed: nothing more of it, and its session stays
			case err != nil:
				return err
			}
			continue // GitHub went down: told by the next round
		}
		select {
		case events <- forge.Event{Kind: kind, Err: fmt.Errorf("fake: scale set %d: no session (%d)", q.ID, kind)}:
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(f.Poll):
		}
	}
}

// serve delivers a session's events until ctx ends or the session dies.
// Events not delivered stay with the queue, for the next session.
func (f *Fake) serve(ctx context.Context, queueID int, s *session, capacity func() int, events chan<- forge.Event) error {
	for {
		c := capacity()
		f.mu.Lock()
		q, ok := f.queues[queueID]
		if !ok || q.session != s {
			f.mu.Unlock()
			return nil
		}
		q.capacity = c
		f.assign()
		f.tell()
		// Counts come with a message: only when there is something to tell.
		if len(q.pending) > 0 && q.pending[len(q.pending)-1].Kind != forge.EventStats {
			st := f.stats(queueID)
			if f.LagCounts {
				// Counts that come with an end (a job's, or an assignment's)
				// are those from before the message; with an assignment
				// alone, they are right (both seen on 2026-11-29).
				ends := false
				for i := len(q.pending) - 1; i >= 0 && q.pending[i].Kind != forge.EventStats; i-- {
					if q.pending[i].Kind == forge.EventJobEnded {
						ends = true
					}
				}
				now := st
				if ends {
					st = q.prev
				}
				q.prev = now
				q.stale = st != now
			}
			q.pending = append(q.pending, forge.Event{Kind: forge.EventStats, Stats: st})
		}
		// GitHub follows counts that lagged with a message of the counts as
		// they are.
		if f.LagCounts && !f.NoFollowUp && len(q.pending) == 0 && q.stale {
			q.stale = false
			q.prev = f.stats(queueID)
			q.pending = append(q.pending, forge.Event{Kind: forge.EventStats, Stats: q.prev})
		}
		var e forge.Event
		has := len(q.pending) > 0
		if has {
			e = q.pending[0]
		}
		f.mu.Unlock()
		if has {
			select {
			case events <- e:
				f.mu.Lock()
				if q.session == s && len(q.pending) > 0 {
					q.pending = q.pending[1:] // acknowledged
				}
				f.mu.Unlock()
				continue
			case <-ctx.Done():
				return ctx.Err()
			case <-s.kill:
				return nil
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
// returns, the session keeps holding the scale set for HoldFor, and what it
// hadn't delivered goes to the next session.
func (f *Fake) Kill(queueID int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if q, ok := f.queues[queueID]; ok && q.session != nil && q.session.dead.IsZero() {
		q.session.dead = f.Now()
		close(q.session.kill)
	}
}

func (f *Fake) emit(queueID int, e forge.Event) {
	if q, ok := f.queues[queueID]; ok {
		q.pending = append(q.pending, e)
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

// assign is GitHub's side: an assignment no runner took in time is withdrawn;
// a waiting job goes to a matching scale set with a live session whose count
// of assigned jobs is below its capacity; an idle runner takes a job of its
// scale set.
func (f *Fake) assign() {
	now := f.Now()
	f.expire()
	for _, j := range f.jobs {
		if j.State != Waiting || j.QueueID != 0 {
			continue
		}
		for _, id := range f.queueIDs() {
			q := f.queues[id]
			if q.repo != j.Repo || !matches(j.Labels, q.q.Labels) || q.session == nil || !q.session.dead.IsZero() {
				continue
			}
			if f.assigned(id) >= q.capacity {
				continue
			}
			j.tries++
			j.QueueID, j.assignedAt = id, now
			j.Assignment = fmt.Sprintf("%s.%d", j.ID, j.tries)
			f.emit(id, forge.Event{Kind: forge.EventJobAssigned, JobID: j.Assignment, Labels: j.Labels})
			break
		}
	}
	f.take()
}

// expire withdraws the assignments no runner took in time, on GitHub's side,
// listener or not.
func (f *Fake) expire() {
	now := f.Now()
	for _, j := range f.jobs {
		if j.State == Waiting && j.QueueID != 0 && !now.Before(j.assignedAt.Add(f.Reassign)) {
			f.emit(j.QueueID, forge.Event{Kind: forge.EventJobEnded, JobID: j.Assignment, Result: "canceled"})
			j.QueueID, j.Assignment = 0, ""
		}
	}
}

// take: an idle online runner of a scale set takes any of its assigned jobs.
// It happens on GitHub's side, listener or not.
func (f *Fake) take() {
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
			f.emit(j.QueueID, forge.Event{Kind: forge.EventJobStarted, JobID: j.Assignment, RunnerName: j.Runner})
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

// AddJob queues a job on a repo with the labels it asks for, and returns a
// copy of it; Jobs gives its state later.
func (f *Fake) AddJob(r forge.Repo, labels ...string) Job {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	j := &Job{ID: fmt.Sprintf("job-%d", f.nextID), Repo: key(r), Labels: labels, State: Waiting}
	f.jobs = append(f.jobs, j)
	return *j
}

// Online is a runner of repo r starting: it listens, and takes a job of its
// scale set at once if there is one (an assignment still standing).
func (f *Fake) Online(r forge.Repo, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, x := range f.runners {
		if x.repo == key(r) && strings.EqualFold(x.name, name) {
			x.online = true
		}
	}
	f.expire()
	f.take()
}

// Finish ends a job; a running one's one-job runner removes its own
// registration.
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
				f.emit(j.QueueID, forge.Event{Kind: forge.EventJobStarted, JobID: j.Assignment, RunnerName: j.Runner})
			}
			for id, x := range f.runners {
				if x.job == j {
					delete(f.runners, id)
				}
			}
		}
		if j.QueueID != 0 {
			f.emit(j.QueueID, forge.Event{Kind: forge.EventJobEnded, JobID: j.Assignment, RunnerName: j.Runner, Result: result})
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

// NewRunner registers a one-job runner on a scale set of the repo. A name the
// repo has already is refused, as GitHub does.
func (f *Fake) NewRunner(_ context.Context, r forge.Repo, queueID int, name string) (forge.OneJobRunner, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.check(); err != nil {
		return forge.OneJobRunner{}, err
	}
	if _, err := f.queueOf(r, queueID); err != nil {
		return forge.OneJobRunner{}, err
	}
	for _, x := range f.runners {
		if x.repo == key(r) && strings.EqualFold(x.name, name) {
			return forge.OneJobRunner{}, fmt.Errorf("fake: %s already has a runner named %s", r, name)
		}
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

// RemoveRunner removes a runner of the repo. Gone already, or never the
// repo's, is "nothing there" for that repo: success.
func (f *Fake) RemoveRunner(_ context.Context, r forge.Repo, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.check(); err != nil {
		return err
	}
	x, ok := f.runners[id]
	if !ok || x.repo != key(r) {
		return nil
	}
	if x.job != nil {
		return fmt.Errorf("fake: runner %s: %w", x.name, ledger.ErrRunnerBusy)
	}
	delete(f.runners, id)
	return nil
}
