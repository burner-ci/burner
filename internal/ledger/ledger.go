// Package ledger keeps what burner has started and what it still owes.
//
// One entry per attempt, written durably (write, sync, rename, sync the
// directory) before the step it describes. An entry stays until its instance
// and its runner are both known to be gone; then a line goes to the journal and
// the entry goes. Every change is made under a lock held across processes, on a
// fresh read of the file, so the service and separate hook processes can share
// one ledger. The package knows nothing of a particular forge or backend.
package ledger

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/burner-ci/burner/internal/fsys"
	"github.com/burner-ci/burner/internal/proc"
)

var (
	ErrNoLedger = errors.New("ledger: no ledger file; Init makes one")
	ErrPoolFull = errors.New("ledger: the pool is full")
	ErrNotFound = errors.New("ledger: no such attempt")
	ErrNotOwner = errors.New("ledger: the attempt belongs to another owner")
	ErrStep     = errors.New("ledger: step out of order")
)

const (
	fileName    = "ledger.json"
	lockName    = "ledger.lock"
	journalName = "journal.jsonl"
)

// Options are a ledger's collaborators. Zero values take the real ones.
type Options struct {
	FS fsys.FS
	// Self is the owner of the attempts this Ledger begins and adopts.
	Self Owner
	Now  func() time.Time
	// JournalMax is how many finished attempts the journal keeps at least.
	JournalMax int
	// CreateTimeout bounds how long a backend's create can run, counted from
	// Begin: a pending instance that isn't found is taken to be absent only
	// after it. The engine must give up on a create sooner than this.
	CreateTimeout time.Duration
	// RegisterTimeout is the same for asking the forge for a runner, counted
	// from RunnerRequested.
	RegisterTimeout time.Duration
	// Awake is the clock both timeouts count on: how long the machine has
	// been awake since it booted, and that boot's name (proc.Awake). The time
	// a Mac spent asleep then doesn't count: a create it slept through is
	// still under way when it wakes. Nil with Now nil is the real one; nil
	// with a Now given counts on Now alone.
	Awake func() (d time.Duration, boot string, ok bool)
}

const (
	DefaultCreateTimeout   = 15 * time.Minute
	DefaultRegisterTimeout = 5 * time.Minute
)

// Ledger is a handle on the ledger in one directory.
type Ledger struct {
	dir  string
	fs   fsys.FS
	self Owner
	now  func() time.Time
	// awake is the clock the create and register timeouts count on; nil
	// counts on now.
	awake func() (time.Duration, string, bool)
	jmax  int

	createTimeout, registerTimeout time.Duration

	mu      sync.Mutex
	orphans map[string]bool       // attempts whose Begin failed in this process
	working map[string]*workEntry // attempts this process is settling
}

// workEntry is the in-process lock of one attempt's cleanup: a slot that one
// caller holds, and a count of callers holding or waiting for it, so the entry
// goes when the last lets go.
type workEntry struct {
	slot chan struct{}
	refs int
}

func (l *Ledger) entry(id string) *workEntry {
	if l.working == nil {
		l.working = map[string]*workEntry{}
	}
	e := l.working[id]
	if e == nil {
		e = &workEntry{slot: make(chan struct{}, 1)}
		l.working[id] = e
	}
	return e
}

// work waits for an attempt's lock, until ctx ends. Settle and GiveUp take it;
// release gives it back.
func (l *Ledger) work(ctx context.Context, id string) (release func(), err error) {
	l.mu.Lock()
	e := l.entry(id)
	e.refs++
	l.mu.Unlock()
	select { // a free lock is taken, whatever the context
	case e.slot <- struct{}{}:
		return func() { l.letGo(id, e, true) }, nil
	default:
	}
	select {
	case e.slot <- struct{}{}:
		return func() { l.letGo(id, e, true) }, nil
	case <-ctx.Done():
		l.letGo(id, e, false)
		return nil, ctx.Err()
	}
}

// tryWork takes an attempt's lock if it is free: Recover skips an attempt that
// a Settle or GiveUp of this process holds.
func (l *Ledger) tryWork(id string) (release func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.entry(id)
	select {
	case e.slot <- struct{}{}:
		e.refs++
		return func() { l.letGo(id, e, true) }, true
	default:
		if e.refs == 0 {
			delete(l.working, id)
		}
		return nil, false
	}
}

func (l *Ledger) letGo(id string, e *workEntry, held bool) {
	if held {
		<-e.slot
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if e.refs--; e.refs == 0 && l.working[id] == e {
		delete(l.working, id)
	}
}

// workHeld is how many attempts have a lock entry, for tests.
func (l *Ledger) workHeld() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.working)
}

func newLedger(dir string, o Options) (*Ledger, error) {
	if o.FS == nil {
		o.FS = fsys.OS{}
	}
	if o.Now == nil {
		o.Now = time.Now
		if o.Awake == nil {
			o.Awake = proc.Awake
		}
	}
	if o.JournalMax <= 0 {
		o.JournalMax = 500
	}
	if o.CreateTimeout <= 0 {
		o.CreateTimeout = DefaultCreateTimeout
	}
	if o.RegisterTimeout <= 0 {
		o.RegisterTimeout = DefaultRegisterTimeout
	}
	if !o.Self.valid() {
		return nil, fmt.Errorf("ledger: invalid owner %+v", o.Self)
	}
	return &Ledger{dir: dir, fs: o.FS, self: o.Self, now: o.Now, awake: o.Awake, jmax: o.JournalMax,
		createTimeout: o.CreateTimeout, registerTimeout: o.RegisterTimeout}, nil
}

// awakeNow is the awake clock's reading and its boot, or zeros without one.
func (l *Ledger) awakeNow() (int64, string) {
	if l.awake == nil {
		return 0, ""
	}
	d, boot, ok := l.awake()
	if !ok || boot == "" || d <= 0 {
		return 0, ""
	}
	return int64(d), boot
}

// moment is both clocks, read together: before a lookup, since a "not found"
// says nothing of what landed after it was asked.
type moment struct {
	wall  time.Time
	awake int64
	boot  string
}

func (l *Ledger) moment() moment {
	m := moment{wall: l.now()}
	m.awake, m.boot = l.awakeNow()
	return m
}

// left is how much of a timeout that began at wall (at on the awake clock of
// boot, when known) was still to run at the moment asked. It counts the time
// the machine was awake: a create begun before a sleep had only the time
// before and after it to finish. Without that clock, or once the machine has
// restarted (nothing begun before a restart still runs, and the wall clock
// never counts less than the awake one), it counts on the wall clock.
func (l *Ledger) left(timeout time.Duration, wall time.Time, at int64, boot string, asked moment) time.Duration {
	elapsed := asked.wall.Sub(wall)
	if at > 0 && boot != "" && asked.boot == boot {
		if e := time.Duration(asked.awake - at); e >= 0 && e < elapsed {
			elapsed = e
		}
	}
	return timeout - elapsed
}

// Init makes an empty ledger in dir if there is none, and otherwise checks that
// the one there can be read. It never writes over a ledger file, and refuses to
// start an empty one where a journal shows a ledger was kept before.
func Init(dir string, o Options) (*Ledger, error) {
	l, err := newLedger(dir, o)
	if err != nil {
		return nil, err
	}
	if err := l.fs.MkdirAll(dir); err != nil {
		return nil, err
	}
	err = l.locked(func() error {
		_, err := l.read()
		if !errors.Is(err, ErrNoLedger) {
			return err
		}
		// A journal means a ledger was kept here: the file was lost, not
		// never made. Starting an empty one would forget what it held.
		_, jerr := l.fs.ReadFile(l.path(journalName))
		switch {
		case jerr == nil:
			return &UnreadableError{Path: l.path(fileName), Err: ErrNoLedger,
				Reason: "it is missing, but the journal next to it shows a ledger was kept here"}
		case !errors.Is(jerr, fs.ErrNotExist):
			// Only a journal known not to exist says this is a first start.
			return &UnreadableError{Path: l.path(fileName), Err: jerr,
				Reason: "it is missing, and the journal next to it can't be read to tell whether one was kept " +
					"here (" + jerr.Error() + ")"}
		}
		return l.write(&state{})
	})
	if err != nil {
		return nil, err
	}
	return l, nil
}

// Open opens the ledger in dir, which must exist and be readable.
func Open(dir string, o Options) (*Ledger, error) {
	l, err := newLedger(dir, o)
	if err != nil {
		return nil, err
	}
	if err := l.locked(func() error { _, err := l.read(); return err }); err != nil {
		return nil, err
	}
	return l, nil
}

// Self is the owner this Ledger acts as.
func (l *Ledger) Self() Owner { return l.self }

func (l *Ledger) path(name string) string { return filepath.Join(l.dir, name) }

func (l *Ledger) locked(fn func() error) (err error) {
	unlock, err := l.fs.Lock(l.path(lockName))
	if err != nil {
		return fmt.Errorf("ledger: taking the lock: %w", err)
	}
	defer func() {
		if uerr := unlock(); err == nil && uerr != nil {
			err = fmt.Errorf("ledger: releasing the lock: %w", uerr)
		}
	}()
	return fn()
}

func (l *Ledger) read() (*state, error) {
	data, err := l.fs.ReadFile(l.path(fileName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoLedger
	}
	if err != nil {
		return nil, fmt.Errorf("ledger: reading: %w", err)
	}
	return decode(l.path(fileName), data)
}

func (l *Ledger) write(st *state) error {
	st.Seq++
	data, err := encode(st)
	if err != nil {
		return err
	}
	if err := fsys.WriteFileAtomic(l.fs, l.path(fileName), data); err != nil {
		return fmt.Errorf("ledger: writing: %w", err)
	}
	return nil
}

// update reads the ledger, lets fn change it, and writes it back, all under the
// lock. Nothing is written when fn fails.
func (l *Ledger) update(fn func(st *state) error) error {
	return l.locked(func() error {
		st, err := l.read()
		if err != nil {
			return err
		}
		if err := fn(st); err != nil {
			return err
		}
		return l.write(st)
	})
}

func (l *Ledger) view(fn func(st *state)) error {
	return l.locked(func() error {
		st, err := l.read()
		if err != nil {
			return err
		}
		fn(st)
		return nil
	})
}

func find(st *state, id string) (*Attempt, error) {
	for i := range st.Attempts {
		if st.Attempts[i].ID == id {
			return &st.Attempts[i], nil
		}
	}
	return nil, ErrNotFound
}

// mine changes an attempt this Ledger owns.
func (l *Ledger) mine(id string, fn func(a *Attempt) error) (Attempt, error) {
	var out Attempt
	err := l.update(func(st *state) error {
		a, err := find(st, id)
		if err != nil {
			return err
		}
		if a.Owner != l.self {
			return fmt.Errorf("%w (%s)", ErrNotOwner, a.Owner)
		}
		if err := fn(a); err != nil {
			return err
		}
		a.Updated = l.now().UTC()
		out = *a
		return nil
	})
	return out, err
}

// Spec is what an attempt is for.
type Spec struct {
	Forge, Repo, Queue, Label string
	Pool, Backend, Template   string
	// HandlePrefix starts the instance's handle; a random part follows.
	HandlePrefix string
}

var handleEnc = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

func randomID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// Begin takes a lease on the pool and writes a new attempt with the handle its
// instance will be created under, in one step. It fails with ErrPoolFull when
// the attempts holding the pool's leases number poolSize or more. Only after it
// returns without an error may the instance be created. On a failure that may
// have left the entry written, the error is a *BeginError and the caller owes
// nothing: Recover settles the entry.
func (l *Ledger) Begin(s Spec, poolSize int) (Attempt, error) {
	b := make([]byte, 7)
	rand.Read(b)
	handle := s.HandlePrefix + "-" + handleEnc.EncodeToString(b)[:10]
	now := l.now().UTC()
	a := Attempt{
		ID: randomID(), Forge: s.Forge, Repo: s.Repo, Queue: s.Queue, Label: s.Label,
		Pool: s.Pool, Backend: s.Backend, Template: s.Template,
		Handle: handle, Instance: InstancePending, Runner: RunnerNone, Phase: PhaseStarting,
		Owner: l.self, Began: now, Updated: now,
	}
	a.BeganAwake, a.Boot = l.awakeNow()
	if err := a.check(); err != nil {
		return Attempt{}, fmt.Errorf("ledger: invalid spec: %w", err)
	}
	err := l.update(func(st *state) error {
		used := 0
		for _, o := range st.Attempts {
			if o.Pool == s.Pool && o.HoldsLease() {
				used++
			}
		}
		if used >= poolSize {
			return fmt.Errorf("%w: %s holds %d of %d", ErrPoolFull, s.Pool, used, poolSize)
		}
		st.Attempts = append(st.Attempts, a)
		return nil
	})
	if err != nil && !errors.Is(err, ErrPoolFull) {
		// The entry may be written although the write reported an error (the
		// rename went through, then the directory sync failed). It is marked
		// given up, so that Recover settles it instead of it holding its lease
		// for as long as this process lives, and noted in memory in case even
		// the marking fails: this Ledger's Recover then marks it. The caller
		// needs to do nothing but not create the instance.
		l.noteOrphan(a.ID)
		if _, aerr := l.mine(a.ID, func(x *Attempt) error {
			x.Settling, x.Outcome = true, "begin failed: "+err.Error()
			return nil
		}); aerr != nil && !errors.Is(aerr, ErrNotFound) {
			err = errors.Join(err, fmt.Errorf("ledger: and marking it given up: %w", aerr))
		}
		return Attempt{}, &BeginError{ID: a.ID, Err: err}
	}
	if err != nil {
		return Attempt{}, err
	}
	return a, nil
}

// BeginError is a Begin that failed in a way that may have left its entry
// written. Nothing is owed by the caller: the entry, if it is there, is settled
// by Recover. ID names it, for the log.
type BeginError struct {
	ID  string
	Err error
}

func (e *BeginError) Error() string {
	return fmt.Sprintf("ledger: beginning attempt %s: %v (if its entry was written, Recover settles it)", e.ID, e.Err)
}

func (e *BeginError) Unwrap() error { return e.Err }

func (l *Ledger) noteOrphan(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.orphans == nil {
		l.orphans = map[string]bool{}
	}
	l.orphans[id] = true
}

// markOrphans makes sure every attempt whose Begin failed in this process is
// being settled.
func (l *Ledger) markOrphans() error {
	l.mu.Lock()
	ids := make([]string, 0, len(l.orphans))
	for id := range l.orphans {
		ids = append(ids, id)
	}
	l.mu.Unlock()
	for _, id := range ids {
		_, err := l.mine(id, func(x *Attempt) error {
			if !x.Settling {
				x.Settling = true
				if x.Outcome == "" {
					x.Outcome = "begin failed"
				}
			}
			return nil
		})
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		l.mu.Lock()
		delete(l.orphans, id)
		l.mu.Unlock()
	}
	return nil
}

// Created records that the backend created the instance, with its own ID if it
// has one.
func (l *Ledger) Created(id, instanceID string) (Attempt, error) {
	return l.mine(id, func(a *Attempt) error {
		if a.Instance != InstancePending || a.Settling {
			return fmt.Errorf("%w: instance is %s", ErrStep, a.Instance)
		}
		a.Instance, a.InstanceID = InstanceCreated, instanceID
		return nil
	})
}

// CreateFailed records that the backend refused the create outright and made
// nothing: the instance is struck at once and the lease freed, without waiting
// out the create timeout. Only for a refusal the backend states (an error it
// returns before doing anything); never for a timeout, a lost connection or an
// answer that didn't come, which stay owed and are settled by asking. The
// attempt is then settled like any other.
func (l *Ledger) CreateFailed(id, reason string) (Attempt, error) {
	return l.mine(id, func(a *Attempt) error {
		if a.Instance != InstancePending || a.Settling {
			return fmt.Errorf("%w: instance is %s", ErrStep, a.Instance)
		}
		a.Instance, a.Settling = InstanceGone, true
		if a.Outcome == "" {
			a.Outcome = "create refused: " + reason
		}
		return nil
	})
}

// RunnerRefused is CreateFailed for the runner: the forge refused to register
// it and registered nothing. The same limits apply.
func (l *Ledger) RunnerRefused(id, reason string) (Attempt, error) {
	return l.mine(id, func(a *Attempt) error {
		if a.Runner != RunnerPending || a.Settling {
			return fmt.Errorf("%w: runner is %s", ErrStep, a.Runner)
		}
		a.Runner, a.Settling = RunnerGone, true
		if a.Outcome == "" {
			a.Outcome = "runner refused: " + reason
		}
		return nil
	})
}

// RunnerRequested records the runner's name before the forge is asked for it.
func (l *Ledger) RunnerRequested(id, name string) (Attempt, error) {
	return l.mine(id, func(a *Attempt) error {
		if a.Runner != RunnerNone || a.Settling || name == "" {
			return fmt.Errorf("%w: runner is %s", ErrStep, a.Runner)
		}
		a.Runner, a.RunnerName, a.Requested = RunnerPending, name, l.now().UTC()
		// On the attempt's own boot only: after a restart of the machine
		// the two readings wouldn't compare.
		if at, boot := l.awakeNow(); boot != "" && boot == a.Boot {
			a.RequestedAwake = at
		}
		return nil
	})
}

// RunnerRegistered records the forge's ID for the runner.
func (l *Ledger) RunnerRegistered(id string, runnerID int64) (Attempt, error) {
	return l.mine(id, func(a *Attempt) error {
		if a.Runner != RunnerPending || a.Settling || runnerID == 0 {
			return fmt.Errorf("%w: runner is %s", ErrStep, a.Runner)
		}
		a.Runner, a.RunnerID = RunnerRegistered, runnerID
		return nil
	})
}

// Listening records that the runner waits for a job.
func (l *Ledger) Listening(id string) (Attempt, error) {
	return l.mine(id, func(a *Attempt) error {
		if a.Phase != PhaseStarting || a.Settling {
			return fmt.Errorf("%w: phase is %s", ErrStep, a.Phase)
		}
		a.Phase, a.Listening = PhaseListening, l.now().UTC()
		return nil
	})
}

// Running records that the runner took a job.
func (l *Ledger) Running(id string) (Attempt, error) {
	return l.mine(id, func(a *Attempt) error {
		if a.Phase == PhaseRunning || a.Settling {
			return fmt.Errorf("%w: phase is %s", ErrStep, a.Phase)
		}
		a.Phase, a.Running = PhaseRunning, l.now().UTC()
		return nil
	})
}

// JobEnded records the forge's word that the job of the named runner ended,
// whoever owns the attempt: the forge tells whoever listens. Its outcome
// replaces any burner gave (a runner's exit, a reconcile's), in the ledger, or
// in the journal when the attempt has left the ledger already. found is false
// when no attempt has that runner.
func (l *Ledger) JobEnded(forge, repo, runnerName, outcome string) (found bool, err error) {
	return l.jobEnded(forge, repo, runnerName, outcome, true)
}

// JobOver records a job found over without the forge's word of it (a
// reconcile's): the forge's word, if it comes, replaces its outcome.
func (l *Ledger) JobOver(forge, repo, runnerName, outcome string) (found bool, err error) {
	return l.jobEnded(forge, repo, runnerName, outcome, false)
}

func (l *Ledger) jobEnded(forge, repo, runnerName, outcome string, told bool) (found bool, err error) {
	err = l.update(func(st *state) error {
		for i := range st.Attempts {
			a := &st.Attempts[i]
			if a.Forge == forge && a.Repo == repo && a.RunnerName == runnerName && a.Runner != RunnerNone {
				found = true
				if a.JobEnded && (a.Told || !told || outcome == "") {
					return errNothing
				}
				a.JobEnded, a.Updated = true, l.now().UTC()
				if outcome != "" && !a.Told {
					a.Outcome, a.Told = outcome, told
				}
				return nil
			}
		}
		return errNothing
	})
	if errors.Is(err, errNothing) {
		err = nil
	}
	// The journal's line too: the attempt may have left the ledger, or its
	// line be written already with its cleanup interrupted before it left.
	if err == nil && told && outcome != "" && runnerName != "" {
		err = l.locked(func() error {
			_, err := l.amendJournal(forge, repo, runnerName, outcome)
			return err
		})
	}
	return found, err
}

var errNothing = errors.New("nothing to write")

// Attempts returns every entry, for status and for the engine's own checks.
func (l *Ledger) Attempts() ([]Attempt, error) {
	var out []Attempt
	err := l.view(func(st *state) { out = slices.Clone(st.Attempts) })
	return out, err
}

// Get returns one entry.
func (l *Ledger) Get(id string) (Attempt, error) {
	var out Attempt
	var ferr error
	err := l.view(func(st *state) {
		var a *Attempt
		if a, ferr = find(st, id); ferr == nil {
			out = *a
		}
	})
	if err != nil {
		return Attempt{}, err
	}
	return out, ferr
}

// Supply is how many runners the ledger has starting, waiting or running for a
// queue, whatever their owner: what the engine subtracts from the forge's demand,
// which counts running jobs too.
func (l *Ledger) Supply(forge, repo, queue string) (int, error) {
	n := 0
	err := l.view(func(st *state) {
		for _, a := range st.Attempts {
			if a.Forge == forge && a.Repo == repo && a.Queue == queue && a.Supplies() {
				n++
			}
		}
	})
	return n, err
}

// PoolUsage is how many leases of a pool are held.
func (l *Ledger) PoolUsage(pool string) (int, error) {
	n := 0
	err := l.view(func(st *state) {
		for _, a := range st.Attempts {
			if a.Pool == pool && a.HoldsLease() {
				n++
			}
		}
	})
	return n, err
}

// ByOwner returns the attempts of one owner: how a hook process finds the
// attempt of its job.
func (l *Ledger) ByOwner(o Owner) ([]Attempt, error) {
	var out []Attempt
	err := l.view(func(st *state) {
		for _, a := range st.Attempts {
			if a.Owner == o {
				out = append(out, a)
			}
		}
	})
	return out, err
}

// RunnerNames is the runner names the ledger knows for a repo, so the engine
// can tell a leftover runner (its name pattern, but no entry) from one of ours.
func (l *Ledger) RunnerNames(forge, repo string) (map[string]bool, error) {
	out := map[string]bool{}
	err := l.view(func(st *state) {
		for _, a := range st.Attempts {
			if a.Forge == forge && a.Repo == repo && a.RunnerName != "" {
				out[strings.ToLower(a.RunnerName)] = true
			}
		}
	})
	return out, err
}
