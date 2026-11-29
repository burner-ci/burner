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
	// RemoveRunner removes a runner registration. Gone already is success.
	RemoveRunner(ctx context.Context, repo string, id int64) error
}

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

// Settle ends one of this Ledger's attempts: no more lifecycle steps, the
// instance destroyed, the runner removed, each struck when it is known to be
// done, and the entry moved to the journal when both are. outcome is kept for
// the journal unless the forge already gave one. done is false while something
// is still owed; the attempt then keeps its lease and is tried again by Recover.
func (l *Ledger) Settle(ctx context.Context, id, outcome string, s Settlers) (done bool, err error) {
	a, err := l.mine(id, func(a *Attempt) error {
		a.Settling = true
		if a.Outcome == "" {
			a.Outcome = outcome
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return l.settle(ctx, a, s)
}

func (l *Ledger) settle(ctx context.Context, a Attempt, s Settlers) (bool, error) {
	var errs []error
	if a.OwesInstance() {
		if err := l.settleInstance(ctx, a, s); err != nil {
			errs = append(errs, err)
		}
	}
	// The runner is removed even when the instance couldn't be destroyed: an
	// idle runner that can't be removed could otherwise still take a job.
	if a.OwesRunner() {
		if err := l.settleRunner(ctx, a, s); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		now := l.now().UTC()
		_, rerr := l.mine(a.ID, func(x *Attempt) error {
			x.Tries++
			x.LastError = err.Error()
			x.NextTry = now.Add(Backoff(x.Tries))
			return nil
		})
		return false, errors.Join(err, rerr)
	}
	return l.finish(a.ID)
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
		exists, err := inst.Find(ctx, a.Handle)
		if err != nil {
			return fmt.Errorf("instance %s: looking for it: %w", a.Handle, err)
		}
		if !exists {
			return l.struck(a.ID, func(x *Attempt) { x.Instance = InstanceGone })
		}
	}
	if err := inst.Destroy(ctx, a.Handle, a.InstanceID); err != nil {
		return fmt.Errorf("instance %s: destroying it: %w", a.Handle, err)
	}
	return l.struck(a.ID, func(x *Attempt) { x.Instance = InstanceGone })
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
		rid, found, err := r.FindRunner(ctx, a.Repo, a.RunnerName)
		if err != nil {
			return fmt.Errorf("runner %s: looking for it: %w", a.RunnerName, err)
		}
		if !found {
			return l.struck(a.ID, func(x *Attempt) { x.Runner = RunnerGone })
		}
		id = rid
	}
	if err := r.RemoveRunner(ctx, a.Repo, id); err != nil {
		return fmt.Errorf("runner %s: removing it: %w", a.RunnerName, err)
	}
	return l.struck(a.ID, func(x *Attempt) { x.Runner, x.RunnerID = RunnerGone, id })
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

// Report is what one Recover did.
type Report struct {
	Adopted  int       // attempts of dead owners taken over
	Finished int       // attempts settled and moved to the journal
	Owed     []Attempt // this Ledger's attempts still owing something after it
}

// Recover takes over the attempts of owners that are known to have ended, and
// settles every attempt of this Ledger that is being settled and is due. An
// owner whose life can't be told is left alone, as is every live one. It is
// safe to run from several processes at once: an attempt is taken over by one.
func (l *Ledger) Recover(ctx context.Context, live Liveness, s Settlers) (Report, error) {
	var rep Report
	all, err := l.Attempts()
	if err != nil {
		return rep, err
	}
	dead := map[Owner]bool{}
	checked := map[Owner]bool{}
	for _, a := range all {
		if a.Owner == l.self || checked[a.Owner] {
			continue
		}
		checked[a.Owner] = true
		alive, err := live.Alive(ctx, a.Owner)
		if err == nil && !alive {
			dead[a.Owner] = true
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
	// Cleanup errors go into the entries (LastError) and into Owed, not into
	// Recover's error, which is for the ledger itself failing.
	now := l.now()
	for _, a := range all {
		if a.Owner != l.self || !a.Settling || now.Before(a.NextTry) {
			continue
		}
		done, err := l.settle(ctx, a, s)
		if done {
			rep.Finished++
		}
		if ue := (*UnreadableError)(nil); errors.As(err, &ue) {
			return rep, err
		}
	}
	all, err = l.Attempts()
	if err != nil {
		return rep, err
	}
	for _, a := range all {
		if a.Owner == l.self && a.Settling {
			rep.Owed = append(rep.Owed, a)
		}
	}
	return rep, nil
}
