package ledger

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Instances is what settling needs of a backend.
type Instances interface {
	// Find says whether an instance exists under handle.
	Find(ctx context.Context, handle string) (bool, error)
	// Destroy destroys the instance under handle (and instanceID, when the
	// backend has its own). Gone already is success. It must act only on an
	// instance the backend shows under that handle.
	Destroy(ctx context.Context, handle, instanceID string) error
}

// Runners is what settling needs of a forge.
type Runners interface {
	// FindRunner looks for a runner of repo by its exact name.
	FindRunner(ctx context.Context, repo, name string) (id int64, found bool, err error)
	// RemoveRunner removes a runner registration. Gone already is success. A
	// runner that has a job is not removed, and the error wraps ErrRunnerBusy.
	RemoveRunner(ctx context.Context, repo string, id int64) error
}

// ErrRunnerBusy is wrapped by a forge's RemoveRunner when the runner has a job.
var ErrRunnerBusy = errors.New("the runner has a job")

// Settlers give settling a backend by its name and a forge by its name. They
// are looked up from the entry alone: a repo, an environment or a backend taken
// out of the config is still settled, as long as its forge or backend can be
// reached.
type Settlers struct {
	Instances func(backend string) (Instances, error)
	Runners   func(forge string) (Runners, error)
}

// Backoff is how long a cleanup that failed waits before it is tried again.
func Backoff(tries int) time.Duration {
	d := 15 * time.Second
	for i := 1; i < tries && d < 10*time.Minute; i++ {
		d *= 2
	}
	return min(d, 10*time.Minute)
}

// storeError is a failure of the ledger or the journal itself, as opposed to a
// backend or a forge that didn't do what was asked. Recover returns these.
type storeError struct{ err error }

func (e *storeError) Error() string { return e.err.Error() }
func (e *storeError) Unwrap() error { return e.err }

func store(err error) error {
	if err == nil {
		return nil
	}
	return &storeError{err}
}

// waitError is a lookup that found nothing while the thing looked for may
// still be on its way: asked again at until, not struck.
type waitError struct {
	what  string
	until time.Time
}

func (e *waitError) Error() string {
	return fmt.Sprintf("%s not found yet; a request for it may still be under way, so it is asked for again at %s",
		e.what, e.until.Format(time.RFC3339))
}

// Settle ends one of this Ledger's attempts: no more lifecycle steps, the
// instance destroyed, the runner removed, each struck when it is known to be
// done, and the entry moved to the journal when both are. outcome is kept for
// the journal unless the forge already gave one. done is false while something
// is still owed; the attempt then keeps its lease and is tried again by Recover.
//
// Settle destroys the instance first, which ends a job under way. To give up on
// a runner that may be taking a job at that moment, use GiveUp.
func (l *Ledger) Settle(ctx context.Context, id, outcome string, s Settlers) (done bool, err error) {
	// Marked first, before waiting for the lock: a Settle whose context ends
	// while it waits (or has ended already) still hands the attempt to Recover.
	if _, err := l.mine(id, func(a *Attempt) error {
		a.Settling = true
		if a.Outcome == "" {
			a.Outcome = outcome
		}
		return nil
	}); errors.Is(err, ErrNotFound) {
		return l.finishedAlready(id, err)
	} else if err != nil {
		return false, err
	}
	release, err := l.work(ctx, id)
	if err != nil {
		return false, fmt.Errorf("%w (the attempt is marked for cleanup, which Recover does)", err)
	}
	defer release()
	return l.settleLocked(ctx, id, outcome, s)
}

func (l *Ledger) settleLocked(ctx context.Context, id, outcome string, s Settlers) (done bool, err error) {
	a, err := l.mine(id, func(a *Attempt) error {
		a.Settling = true
		if a.Outcome == "" {
			a.Outcome = outcome
		}
		return nil
	})
	if errors.Is(err, ErrNotFound) {
		return l.finishedAlready(id, err)
	}
	if err != nil {
		return false, err
	}
	return l.settle(ctx, a, s)
}

// finishedAlready turns "no such attempt" into success when the journal shows
// the attempt was settled (by a Recover that ran meanwhile, say).
func (l *Ledger) finishedAlready(id string, notFound error) (bool, error) {
	var done bool
	err := l.locked(func() error {
		entries, _, _, err := l.readJournal()
		done = slices.ContainsFunc(entries, func(e Entry) bool { return e.Attempt == id })
		return err
	})
	if err != nil {
		return false, store(err)
	}
	if done {
		return true, nil
	}
	return false, notFound
}

// GiveUp ends an attempt whose runner got no job in time, without ending a job
// it may take at that moment. The runner is removed first. When the forge says
// the runner has a job, the job wins: the attempt is marked running, nothing is
// destroyed, and tookJob is true. When the runner can't be removed for another
// reason, nothing is destroyed either and the error says why; GiveUp may be
// called again. Once the runner is gone, the attempt is settled as by Settle.
func (l *Ledger) GiveUp(ctx context.Context, id, outcome string, s Settlers) (tookJob, done bool, err error) {
	release, err := l.work(ctx, id)
	if err != nil {
		return false, false, err
	}
	defer release()
	a, err := l.Get(id)
	if err != nil {
		return false, false, err
	}
	if a.Owner != l.self {
		return false, false, fmt.Errorf("%w (%s)", ErrNotOwner, a.Owner)
	}
	if a.Settling {
		return false, false, fmt.Errorf("%w: attempt %s is already being settled", ErrStep, id)
	}
	if a.OwesRunner() {
		err := l.settleRunner(ctx, a, s)
		if errors.Is(err, ErrRunnerBusy) {
			_, merr := l.mine(id, func(x *Attempt) error {
				if x.Phase != PhaseRunning {
					x.Phase, x.Running = PhaseRunning, l.now().UTC()
				}
				return nil
			})
			return true, false, merr
		}
		if err != nil {
			return false, false, err
		}
	}
	done, err = l.settleLocked(ctx, id, outcome, s)
	return false, done, err
}

func (l *Ledger) settle(ctx context.Context, a Attempt, s Settlers) (bool, error) {
	var errs []error
	var wait time.Time
	failed := false // something failed, beyond waiting for a late answer
	collect := func(err error) {
		if err == nil {
			return
		}
		errs = append(errs, err)
		var w *waitError
		if errors.As(err, &w) {
			if wait.IsZero() || w.until.Before(wait) {
				wait = w.until
			}
		} else {
			failed = true
		}
	}
	if a.OwesInstance() {
		collect(l.settleInstance(ctx, a, s))
	}
	// The runner is removed even when the instance couldn't be destroyed: an
	// idle runner that can't be removed could otherwise still take a job.
	if a.OwesRunner() {
		collect(l.settleRunner(ctx, a, s))
	}
	if err := errors.Join(errs...); err != nil {
		if errors.Is(err, ErrNotFound) {
			// Settled by another call meanwhile.
			if done, ferr := l.finishedAlready(a.ID, err); done || ferr != nil {
				return done, ferr
			}
		}
		now := l.now().UTC()
		_, rerr := l.mine(a.ID, func(x *Attempt) error {
			next := wait
			if failed {
				x.Tries++
				if b := now.Add(Backoff(x.Tries)); next.IsZero() || b.Before(next) {
					next = b
				}
			}
			x.LastError, x.NextTry = err.Error(), next
			return nil
		})
		return false, errors.Join(err, store(rerr))
	}
	done, err := l.finish(a.ID)
	if errors.Is(err, ErrNotFound) {
		return l.finishedAlready(a.ID, err) // another settle finished it meanwhile
	}
	if err != nil {
		_, rerr := l.mine(a.ID, func(x *Attempt) error {
			x.LastError, x.NextTry = "moving it to the journal: "+err.Error(), l.now().UTC().Add(Backoff(1))
			return nil
		})
		return false, errors.Join(store(err), store(rerr))
	}
	return done, nil
}

func (l *Ledger) settleInstance(ctx context.Context, a Attempt, s Settlers) error {
	if s.Instances == nil {
		return fmt.Errorf("instance %s: no backends to settle with", a.Handle)
	}
	inst, err := s.Instances(a.Backend)
	if err != nil {
		return fmt.Errorf("instance %s: backend %s: %w", a.Handle, a.Backend, err)
	}
	if a.Instance == InstancePending {
		asked := l.moment() // a "not found" says nothing of what landed after it was asked
		exists, err := inst.Find(ctx, a.Handle)
		if err != nil {
			return fmt.Errorf("instance %s: looking for it: %w", a.Handle, err)
		}
		if !exists {
			// A create may still be under way (a clone whose caller died, an
			// answer that was lost while the backend went on). Absent is final
			// only when the lookup was asked once a create begun at Begin could
			// no longer be running.
			if left := l.left(l.createTimeout, a.Began, a.BeganAwake, a.Boot, asked); left > 0 {
				return &waitError{what: "instance " + a.Handle, until: asked.wall.Add(left)}
			}
			return store(l.struck(a.ID, func(x *Attempt) { x.Instance = InstanceGone }))
		}
	}
	if err := inst.Destroy(ctx, a.Handle, a.InstanceID); err != nil {
		return fmt.Errorf("instance %s: destroying it: %w", a.Handle, err)
	}
	return store(l.struck(a.ID, func(x *Attempt) { x.Instance = InstanceGone }))
}

func (l *Ledger) settleRunner(ctx context.Context, a Attempt, s Settlers) error {
	if s.Runners == nil {
		return fmt.Errorf("runner %s: no forges to settle with", a.RunnerName)
	}
	r, err := s.Runners(a.Forge)
	if err != nil {
		return fmt.Errorf("runner %s: forge %s: %w", a.RunnerName, a.Forge, err)
	}
	id := a.RunnerID
	if a.Runner == RunnerPending {
		asked := l.moment()
		rid, found, err := r.FindRunner(ctx, a.Repo, a.RunnerName)
		if err != nil {
			return fmt.Errorf("runner %s: looking for it: %w", a.RunnerName, err)
		}
		if !found {
			if left := l.left(l.registerTimeout, a.Requested, a.RequestedAwake, a.Boot, asked); left > 0 {
				return &waitError{what: "runner " + a.RunnerName, until: asked.wall.Add(left)}
			}
			return store(l.struck(a.ID, func(x *Attempt) { x.Runner = RunnerGone }))
		}
		id = rid
	}
	if err := r.RemoveRunner(ctx, a.Repo, id); err != nil {
		return fmt.Errorf("runner %s: removing it: %w", a.RunnerName, err)
	}
	return store(l.struck(a.ID, func(x *Attempt) { x.Runner, x.RunnerID = RunnerGone, id }))
}

func (l *Ledger) struck(id string, fn func(a *Attempt)) error {
	_, err := l.mine(id, func(a *Attempt) error { fn(a); return nil })
	return err
}

// finish moves a settled attempt to the journal, then out of the ledger, under
// one lock. A crash between the two leaves the entry, and the next try finds
// the journal line already there.
func (l *Ledger) finish(id string) (bool, error) {
	err := l.update(func(st *state) error {
		a, err := find(st, id)
		if err != nil {
			return err
		}
		if a.Owner != l.self {
			return ErrNotOwner
		}
		if a.OwesInstance() || a.OwesRunner() {
			return fmt.Errorf("%w: attempt %s still owes something", ErrStep, id)
		}
		if err := l.appendJournal(entryOf(*a, l.now().UTC())); err != nil {
			return err
		}
		st.Attempts = slices.DeleteFunc(st.Attempts, func(x Attempt) bool { return x.ID == id })
		return nil
	})
	return err == nil, err
}

// Unknown is an owner whose life couldn't be told: its attempts are left
// alone, and keep their leases, until it can be.
type Unknown struct {
	Owner    Owner
	Err      string
	Attempts int
}

// Report is what one Recover did.
type Report struct {
	Adopted  int       // attempts of dead owners taken over
	Finished int       // attempts settled and moved to the journal
	Owed     []Attempt // this Ledger's attempts still owing something after it
	Unknown  []Unknown // owners that couldn't be asked about
}

// Recover takes over the attempts of owners that are known to have ended, and
// settles every attempt of this Ledger that is being settled and is due. An
// owner whose life can't be told is left alone, and reported, as is every live
// one. It is safe to run from several processes at once: an attempt is taken
// over by one.
//
// A backend or forge that fails leaves its attempt owed, with LastError and
// NextTry; that isn't Recover's error. The ledger or the journal failing is.
func (l *Ledger) Recover(ctx context.Context, live Liveness, s Settlers) (Report, error) {
	var rep Report
	if err := l.markOrphans(); err != nil {
		return rep, store(err)
	}
	all, err := l.Attempts()
	if err != nil {
		return rep, err
	}
	dead := map[Owner]bool{}
	checked := map[Owner]int{}
	for _, a := range all {
		if a.Owner != l.self {
			checked[a.Owner]++
		}
	}
	for o, n := range checked {
		alive, err := live.Alive(ctx, o)
		switch {
		case err != nil:
			rep.Unknown = append(rep.Unknown, Unknown{Owner: o, Err: err.Error(), Attempts: n})
		case !alive:
			dead[o] = true
		}
	}
	if len(dead) > 0 {
		err := l.update(func(st *state) error {
			now := l.now().UTC()
			for i := range st.Attempts {
				a := &st.Attempts[i]
				if dead[a.Owner] {
					a.Owner, a.Settling, a.Updated = l.self, true, now
					a.NextTry = time.Time{}
					if a.Outcome == "" {
						a.Outcome = "abandoned: its owner ended"
					}
					rep.Adopted++
				}
			}
			if rep.Adopted == 0 {
				return errNothing
			}
			return nil
		})
		if err != nil && !errors.Is(err, errNothing) {
			return rep, err
		}
	}
	all, err = l.Attempts()
	if err != nil {
		return rep, err
	}
	now := l.now()
	var serrs []error
	for _, a := range all {
		if a.Owner != l.self || !a.Settling || now.Before(a.NextTry) {
			continue
		}
		release, ok := l.tryWork(a.ID)
		if !ok {
			continue // a Settle or GiveUp of this process has it
		}
		// Read again under the lock: a Settle may have ended it, or retried it
		// and set a later NextTry, since the list was read.
		cur, gerr := l.Get(a.ID)
		if errors.Is(gerr, ErrNotFound) || (gerr == nil && (cur.Owner != l.self || !cur.Settling || now.Before(cur.NextTry))) {
			release()
			continue
		}
		if gerr != nil {
			release()
			return rep, gerr
		}
		done, err := l.settle(ctx, cur, s)
		release()
		if done {
			rep.Finished++
		}
		var ue *UnreadableError
		if errors.As(err, &ue) {
			return rep, err
		}
		var se *storeError
		if errors.As(err, &se) {
			serrs = append(serrs, se)
		}
	}
	all, err = l.Attempts()
	if err != nil {
		return rep, errors.Join(append(serrs, err)...)
	}
	for _, a := range all {
		if a.Owner == l.self && a.Settling {
			rep.Owed = append(rep.Owed, a)
		}
	}
	return rep, errors.Join(serrs...)
}
