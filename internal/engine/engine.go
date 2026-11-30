// Package engine joins the ledger, the pools and the two adapters: it watches
// each served repo's scale set, starts an instance and a one-job runner for
// each job GitHub assigns it while the pool has a place, and ends each attempt
// when its runner is done, never got a job, or isn't wanted any more.
//
// The rules it follows are section 7's: demand is GitHub's count of assigned
// jobs (running ones included), never job IDs; the capacity told to a scale set
// is its own attempts plus the pool's free places; never more instances than
// the pool has places; a "canceled" with no runner ends an assignment, not
// necessarily a job.
package engine

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/burner-ci/burner/internal/env"
	"github.com/burner-ci/burner/internal/forge"
	"github.com/burner-ci/burner/internal/ledger"
	"github.com/burner-ci/burner/internal/policy"
)

// ForgeName is the forge the engine serves, as the ledger names it.
const ForgeName = "github"

// Target is one scale set to serve: a repo, in one environment, on this
// machine.
type Target struct {
	Repo   forge.Repo // as served
	RepoID int64      // the forge's ID, stored at add: the check before each job asks it
	Public bool       // the repo's opt-in, from add --public
	Queue  string     // the scale set's name
	Labels []string   // its labels; the first is the generic one
	Pool   string     // the pool its instances draw from
	// HandlePrefix starts every handle of this target.
	HandlePrefix string
	// Kind names the environment its jobs run in, among Config.Kinds; ""
	// is Config.Env.
	Kind string
}

// Kind is one environment the engine runs jobs in: containers, or a kind of
// VM. Each has its own template, and is ready or not by itself: jobs of a
// kind that isn't wait, and the other kinds go on.
type Kind struct {
	Env      env.Environment
	Backend  string // the backend's name in the ledger: "docker", "vmpal"
	Template string // the runner image by digest, or the VM to clone
}

// kind is a Kind as the engine runs it.
type kind struct {
	name string
	Kind
	notReady  bool      // Ready failed last: checked again until it doesn't
	readyNext time.Time // when
	noRoom    bool      // Ready said "no room now" last: said once
	cause     string    // why Ready failed last
}

// label is the kind's name in logs and attention keys.
func (k *kind) label() string {
	if k.name != "" {
		return k.name
	}
	return k.Backend
}

// Config is what an engine is made of.
type Config struct {
	Targets  []Target
	PoolSize func(pool string) int
	Forge    forge.Forge
	// Kinds are the environments, by name; a target names its own. Env,
	// Backend and Template are the one kind of an engine that has no Kinds,
	// named "".
	Kinds    map[string]Kind
	Env      env.Environment
	Backend  string // the backend's name in the ledger: "docker"
	Template string // the runner image, by digest
	Ledger   *ledger.Ledger
	Settlers ledger.Settlers
	Liveness ledger.Liveness
	// Owner is the session owner told to GitHub: this machine.
	Owner string
	Log   io.Writer
	// Logf, when set, takes burner's lines instead of Log; JobLog takes the
	// lines a runner prints, which are in part the job's.
	Logf   func(format string, args ...any)
	JobLog func(handle, line string)
	// Attention is section 6's list; Awake keeps the host awake while a job
	// runs. Either may be nil.
	Attention Attention
	Awake     Awake
	// SignIn says whether an error of the forge's check is burner's sign-in
	// failing (the token missing or refused).
	SignIn func(error) bool
	Now    func() time.Time

	// NoJob: a runner that waits this long without a job is given up
	// (section 6: three minutes).
	NoJob time.Duration
	// Excess: a waiting runner its scale set no longer has a job for is given
	// up after this long (the counts can lag the runner by a message).
	Excess time.Duration
	// CreateTimeout bounds making an instance (section 9: ten minutes).
	CreateTimeout time.Duration
	// StartTimeout bounds the runner coming up in its instance, until it says
	// it waits for a job (section 9: ten minutes for an instance to start).
	StartTimeout time.Duration
	// JobTimeout bounds a job (section 9: 24 hours).
	JobTimeout time.Duration
	// Linger: a runner still running this long after GitHub said its job
	// ended is ended.
	Linger time.Duration
	// StopWait bounds the cleanup when the engine stops (section 6: 90 s).
	StopWait time.Duration
	// SettleWait bounds each cleanup while burner serves (90 s); StopWait
	// bounds those of a stop.
	SettleWait time.Duration
	// StopGrace is how much longer than StopWait Run waits for its attempts'
	// goroutines when it stops (45 s): a settle bounded by StopWait may still
	// be writing the ledger.
	StopGrace time.Duration
	// Tick is how often the engine looks again without an event.
	Tick time.Duration
	// RecoverEvery is how often owed cleanup is tried again.
	RecoverEvery time.Duration
	// Pause is how long a target waits after a job that didn't run
	// (section 6: two minutes).
	Pause time.Duration
	// RecheckRefused is how long a refused repo waits before it is checked again.
	RecheckRefused time.Duration
	// Retry is how long a target that couldn't be prepared, or a give-up that
	// failed, waits before it is tried again.
	Retry time.Duration
}

// Attention is the list of what needs the user (section 6).
type Attention interface {
	Raise(key, cause, remedy string)
	Clear(key string)
}

// Awake keeps the host awake while it is held.
type Awake interface {
	Hold()
	Release()
}

// Engine serves its targets until its context ends.
type Engine struct {
	c Config

	tmplMu sync.Mutex
	kinds  map[string]*kind

	mu       sync.Mutex
	targets  []*target
	giving   map[string]time.Time          // attempts being given up (zero), or when one that failed may be again
	cancels  map[string]context.CancelFunc // ends an attempt's runner
	lingers  map[string]time.Time          // attempts whose job GitHub said ended: when to end the runner
	busy     map[string]bool               // background work under way, by name
	draining bool                          // no new attempt; Run returns once none is left (Drain)
	active   int                           // attempts and give-ups under way, by their goroutines
	wg       sync.WaitGroup
	wake     chan struct{}
	events   chan event
	watchers sync.WaitGroup
	logMu    sync.Mutex
}

type target struct {
	Target
	q           forge.Queue
	ready       bool        // the scale set exists here and is watched
	nextPrepare time.Time   // when to try making and watching it again
	stats       forge.Stats // as GitHub last counted
	known       bool        // stats come from the current session
	connected   bool
	needSince   time.Time
	pauseUntil  time.Time
	refused     string // why AdmitServed refused it, while it does
	recheck     time.Time
	saidDown    bool
	preparing   int  // attempts being checked before they take a place
	reconcile   bool // a reconcile is owed (a new session, or one that failed)
	// notReadyPause: the pause is for a template that isn't ready, and ends
	// when it is.
	notReadyPause bool
	assignedNow   int // jobs assigned since the last counts
	// ending: jobs of ours that are over, which GitHub's count may still
	// have: each counts as supply until GitHub's counts have caught up, so no
	// instance is made for a job that is over.
	ending map[string]*ending
}

// ending is one job of ours that is over: its runner exited, or GitHub said
// it ended. The counts that come with GitHub's "job ended" still have the job
// (seen on 2026-11-29): only later counts don't.
type ending struct {
	until      time.Time // untold only: when to stop counting it
	told       bool      // GitHub said the job ended
	statsAfter int       // counts seen since
}

// endingGrace bounds how long a job whose runner exited counts, when GitHub's
// word of its end never comes (a new session's counts settle it sooner). One
// GitHub told of counts until its counts catch up: a new job always comes with
// counts, so nothing waits for that.
const endingGrace = 2 * time.Minute

// endingCount is how many ended jobs still count; t is locked.
func (t *target) endingCount(now time.Time) int {
	n := 0
	for name, x := range t.ending {
		if !x.told && now.After(x.until) {
			delete(t.ending, name)
			continue
		}
		n++
	}
	return n
}

// ended notes a job of ours that is over; t is locked.
func (t *target) ended(name string, told bool, now time.Time) {
	for k, x := range t.ending {
		if strings.EqualFold(k, name) {
			x.told = x.told || told
			return
		}
	}
	t.ending[name] = &ending{until: now.Add(endingGrace), told: told}
}

func (t *target) hasEnding(name string) bool {
	for k := range t.ending {
		if strings.EqualFold(k, name) {
			return true
		}
	}
	return false
}

// counted is GitHub's counts coming, before they replace t.stats. GitHub's
// counts were seen both right at once and a message behind (2026-11-29). So:
// each job fewer in the assigned count than in the last counts, and each job
// assigned in this message (which the count may not have, where it still has
// one that ended), accounts for one ended job of ours, which stops counting;
// otherwise one stops at the second counts after GitHub's word of its end; a
// new session's counts are whole. t is locked.
func (t *target) counted(fresh bool, now forge.Stats) {
	drop := max(0, t.stats.Assigned-now.Assigned) + t.assignedNow
	t.assignedNow = 0
	for name, x := range t.ending {
		switch {
		case fresh:
			delete(t.ending, name)
		case x.told && drop > 0:
			drop--
			delete(t.ending, name)
		case x.told:
			x.statsAfter++
			if x.statsAfter >= 2 {
				delete(t.ending, name)
			}
		}
	}
}

// New makes an engine; zero durations take section 6's and 9's values.
func New(c Config) *Engine {
	d := func(v *time.Duration, def time.Duration) {
		if *v == 0 {
			*v = def
		}
	}
	d(&c.NoJob, 3*time.Minute)
	d(&c.Excess, 30*time.Second)
	d(&c.CreateTimeout, 10*time.Minute)
	d(&c.StartTimeout, 10*time.Minute)
	d(&c.JobTimeout, 24*time.Hour)
	d(&c.Linger, 2*time.Minute)
	d(&c.StopWait, 90*time.Second)
	d(&c.StopGrace, 45*time.Second)
	d(&c.SettleWait, 90*time.Second)
	d(&c.Tick, 2*time.Second)
	d(&c.RecoverEvery, 30*time.Second)
	d(&c.Pause, 2*time.Minute)
	d(&c.RecheckRefused, 5*time.Minute)
	d(&c.Retry, 30*time.Second)
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Log == nil {
		c.Log = io.Discard
	}
	if c.Liveness == nil {
		c.Liveness = ledger.Processes{}
	}
	e := &Engine{c: c, kinds: map[string]*kind{}, giving: map[string]time.Time{}, cancels: map[string]context.CancelFunc{},
		lingers: map[string]time.Time{}, busy: map[string]bool{}, wake: make(chan struct{}, 1),
		events: make(chan event, 256)}
	if c.Kinds == nil {
		e.kinds[""] = &kind{Kind: Kind{Env: c.Env, Backend: c.Backend, Template: c.Template}}
	}
	for name, k := range c.Kinds {
		e.kinds[name] = &kind{name: name, Kind: k}
	}
	for _, t := range c.Targets {
		e.targets = append(e.targets, &target{Target: t, ending: map[string]*ending{}})
	}
	return e
}

func (e *Engine) logf(format string, args ...any) {
	if e.c.Logf != nil {
		e.c.Logf("%s", printable(fmt.Sprintf(format, args...), 2000))
		return
	}
	e.logMu.Lock()
	defer e.logMu.Unlock()
	fmt.Fprintf(e.c.Log, "%s %s\n", e.c.Now().Format("15:04:05"), printable(fmt.Sprintf(format, args...), 2000))
}

func (e *Engine) raise(key, cause, remedy string) {
	if e.c.Attention != nil {
		e.c.Attention.Raise(key, cause, remedy)
	}
}

func (e *Engine) clear(key string) {
	if e.c.Attention != nil {
		e.c.Attention.Clear(key)
	}
}

// Template is the template new attempts of a kind use: the runner image, or
// the VM to clone.
func (e *Engine) Template(kindName string) string {
	e.tmplMu.Lock()
	defer e.tmplMu.Unlock()
	if k := e.kinds[kindName]; k != nil {
		return k.Template
	}
	return ""
}

// SetTemplate makes new attempts of a kind use another template; those under
// way keep theirs.
func (e *Engine) SetTemplate(kindName, t string) {
	e.tmplMu.Lock()
	defer e.tmplMu.Unlock()
	if k := e.kinds[kindName]; k != nil {
		k.Template = t
	}
}

// kindOf is a target's environment; nil when its kind isn't one of the
// engine's (a config that names an environment this machine doesn't have).
func (e *Engine) kindOf(t *target) *kind { return e.kinds[t.Kind] }

func (e *Engine) poke() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// background runs fn in a goroutine Run waits for, unless one of that name
// is under way.
func (e *Engine) background(name string, fn func()) {
	e.mu.Lock()
	if e.busy[name] {
		e.mu.Unlock()
		return
	}
	e.busy[name] = true
	e.mu.Unlock()
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer func() {
			e.mu.Lock()
			delete(e.busy, name)
			e.mu.Unlock()
			e.poke()
		}()
		fn()
	}()
}

type event struct {
	t *target
	e forge.Event
}

// Run serves until ctx ends, then ends the jobs under way (section 6): each
// attempt's instance and runner, within StopWait; what isn't done by then
// stays owed in the ledger.
func (e *Engine) Run(ctx context.Context) error {
	// Attempts of an owner that died (a burner killed) are settled first.
	e.recover(ctx, true)
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer func() {
		stopWatch()
		e.watchers.Wait()
	}()
	tick := time.NewTicker(e.c.Tick)
	defer tick.Stop()
	lastRecover := e.c.Now()
	for {
		e.prepareDue(ctx, watchCtx)
		select {
		case <-ctx.Done():
			e.logf("stopping: ending the jobs under way")
			done := make(chan struct{})
			go func() { e.wg.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(e.c.StopWait + e.c.StopGrace):
				e.logf("stopping: cleanup still under way after %s: what isn't done stays owed in the ledger", e.c.StopWait)
			}
			return nil
		case ev := <-e.events:
			e.handle(ctx, ev.t, ev.e)
		case <-e.wake:
		case <-tick.C:
			if e.c.Now().Sub(lastRecover) >= e.c.RecoverEvery {
				lastRecover = e.c.Now()
				e.background("recover", func() { e.recover(ctx, false) })
			}
			e.endLingering()
			e.reconcileOwed(ctx)
			e.recheck(ctx)
		}
		e.giveUps(ctx)
		e.schedule(ctx)
		if e.idleDrained() {
			e.logf("stopping: no job under way, as asked")
			return nil
		}
	}
}

// ErrBusy is a Drain that asked for no job under way, refused: one is.
var ErrBusy = errors.New("a job is under way")

// Drain stops the engine taking new jobs (burner down --wait, burner up's
// restart): waiting runners are given up (a job taken at that moment wins and
// runs), jobs under way finish, and Run returns once nothing of its own is
// left. With ifIdle, it is refused with ErrBusy, and nothing changes, while a
// job of its own is under way.
func (e *Engine) Drain(ifIdle bool) error {
	if ifIdle {
		all, err := e.c.Ledger.Attempts()
		if err != nil {
			return err
		}
		self := e.c.Ledger.Self()
		var busy []string
		for _, a := range all {
			if a.Owner == self && a.Phase == ledger.PhaseRunning && !a.JobEnded && !a.Settling {
				busy = append(busy, a.Repo+" ("+a.Handle+")")
			}
		}
		if len(busy) > 0 {
			return fmt.Errorf("%w: %s", ErrBusy, strings.Join(busy, ", "))
		}
	}
	e.mu.Lock()
	e.draining = true
	e.mu.Unlock()
	e.logf("taking no new job: stopping once the jobs under way end")
	e.poke()
	return nil
}

// Draining is whether Drain was asked.
func (e *Engine) Draining() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.draining
}

// cleanupWait is how long one cleanup may take: StopWait once burner
// stops, SettleWait (the longer, under launchd) while it serves.
func (e *Engine) cleanupWait(ctx context.Context) time.Duration {
	if ctx.Err() != nil {
		return e.c.StopWait
	}
	return e.c.SettleWait
}

func (e *Engine) done() {
	e.mu.Lock()
	e.active--
	e.mu.Unlock()
}

// idleDrained: draining, and nothing of its own under way. Cleanup still owed
// stays in the ledger, for the next start.
func (e *Engine) idleDrained() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.draining && e.active == 0
}

func (e *Engine) recover(ctx context.Context, first bool) {
	rep, err := e.c.Ledger.Recover(ctx, e.c.Liveness, e.c.Settlers)
	if err == nil {
		stuck := 0
		var last string
		for _, a := range rep.Owed {
			if a.Tries >= 3 {
				stuck++
				last = a.LastError
			}
		}
		if stuck > 0 {
			e.raise("cleanup", fmt.Sprintf("%d instances or runners couldn't be cleaned up after 3 tries (last: %s); "+
				"an instance that stays holds its pool's place", stuck, last),
				"burner status lists them; burner doctor checks Docker and GitHub; they are tried again")
		} else {
			e.clear("cleanup")
		}
	}
	switch {
	case err != nil:
		e.logf("recovering the ledger: %v", err)
	case first && (rep.Adopted > 0 || rep.Finished > 0 || len(rep.Owed) > 0):
		e.logf("recovery: %d attempts of an ended burner taken over, %d settled, %d still owed", rep.Adopted, rep.Finished, len(rep.Owed))
	}
}

// prepareDue makes and watches the scale sets that aren't yet, or aren't any
// more: one that couldn't be made, a refused repo, a watch that ended.
func (e *Engine) prepareDue(ctx, watchCtx context.Context) {
	if ctx.Err() != nil {
		return
	}
	now := e.c.Now()
	for _, t := range e.targets {
		e.mu.Lock()
		due := !t.ready && !now.Before(t.nextPrepare)
		e.mu.Unlock()
		if !due {
			continue
		}
		e.background("prepare:"+t.Queue, func() {
			if err := e.prepare(ctx, t); err != nil {
				e.logf("%s: %v (tried again)", t.Repo, err)
				e.mu.Lock()
				t.nextPrepare = e.c.Now().Add(e.c.Retry)
				if t.refused != "" {
					t.nextPrepare = t.recheck
				}
				e.mu.Unlock()
				return
			}
			e.watchers.Add(1)
			go func() {
				defer e.watchers.Done()
				e.watch(watchCtx, t)
			}()
		})
	}
}

// prepare checks a target's repo and makes its scale set.
func (e *Engine) prepare(ctx context.Context, t *target) error {
	if err := e.admit(ctx, t); err != nil {
		return err
	}
	q, err := e.c.Forge.Queue(ctx, t.Repo, t.Queue, t.Labels)
	if err != nil {
		return fmt.Errorf("its scale set: %w", err)
	}
	e.removeLeftovers(ctx, t)
	e.mu.Lock()
	t.q, t.ready = q, true
	e.mu.Unlock()
	e.logf("%s: serving scale set %s (%d), labels %s", t.Repo, q.Name, q.ID, strings.Join(q.Labels, ", "))
	return nil
}

// admit is AdmitServed, with the ID rule of section 10.
func (e *Engine) admit(ctx context.Context, t *target) error {
	info, err := e.c.Forge.Check(ctx, t.Repo)
	if err != nil {
		if e.c.SignIn != nil && e.c.SignIn(err) {
			e.raise("sign-in", "burner's GitHub sign-in fails: "+err.Error(),
				"sign gh in ('gh auth login') or set a token ('burner token set'); burner doctor checks it")
		}
		return err
	}
	e.clear("sign-in")
	if _, err := policy.AdmitServed(info, t.RepoID, t.Public); err != nil {
		e.mu.Lock()
		was := t.refused
		t.refused, t.recheck = err.Error(), e.c.Now().Add(e.c.RecheckRefused)
		e.mu.Unlock()
		if was == "" {
			e.logf("%s: refused, its jobs wait: %v", t.Repo, err)
		}
		remedy := "its jobs wait; checked again every five minutes"
		var r *policy.Refusal
		if errors.As(err, &r) && r.Remedy != "" {
			remedy = r.Remedy
		}
		e.raise("refused:"+t.Repo.String(), err.Error(), remedy)
		return err
	}
	e.mu.Lock()
	was := t.refused
	t.refused = ""
	e.mu.Unlock()
	if was != "" {
		e.logf("%s: admitted again", t.Repo)
	}
	e.clear("refused:" + t.Repo.String())
	return nil
}

var runnerSuffix = `-[a-z0-9]{10}$`

// removeLeftovers removes runners with this target's exact name pattern that
// no attempt in the ledger names (section 6), when its scale set is made.
func (e *Engine) removeLeftovers(ctx context.Context, t *target) {
	re := regexp.MustCompile("^" + regexp.QuoteMeta(t.Queue) + runnerSuffix)
	known, err := e.c.Ledger.RunnerNames(ForgeName, t.Repo.String())
	if err != nil {
		e.logf("%s: the ledger's runners: %v", t.Repo, err)
		return
	}
	all, err := e.c.Forge.Runners(ctx, t.Repo)
	if err != nil {
		e.logf("%s: listing runners for leftovers: %v", t.Repo, err)
		return
	}
	for _, r := range all {
		if !re.MatchString(r.Name) || known[r.Name] {
			continue
		}
		if err := e.c.Forge.RemoveRunner(ctx, t.Repo, r.ID); err != nil {
			e.logf("%s: leftover runner %s: %v", t.Repo, r.Name, err)
		} else {
			e.logf("%s: removed leftover runner %s", t.Repo, r.Name)
		}
	}
}

// capacity is what the scale set is told: its own attempts that may supply a
// job, plus the pool's free places.
func (e *Engine) capacity(t *target) int {
	supply, err := e.c.Ledger.Supply(ForgeName, t.Repo.String(), t.Queue)
	if err != nil {
		return 0
	}
	used, err := e.c.Ledger.PoolUsage(t.Pool)
	if err != nil {
		return supply
	}
	return supply + max(0, e.c.PoolSize(t.Pool)-used)
}

func (e *Engine) watch(ctx context.Context, t *target) {
	ch := make(chan forge.Event, 64)
	done := make(chan error, 1)
	go func() {
		done <- e.c.Forge.Watch(ctx, t.Repo, t.q, e.c.Owner, func() int { return e.capacity(t) }, ch)
	}()
	for {
		select {
		case ev := <-ch:
			select {
			case e.events <- event{t, ev}:
			case <-ctx.Done():
				<-done // Watch has ended, and asks nothing more
				return
			}
		case err := <-done:
			if ctx.Err() == nil {
				e.logf("%s: watching scale set %s ended: %v (made and watched again)", t.Repo, t.Queue, err)
				e.mu.Lock()
				t.connected, t.known, t.ready = false, false, false
				t.nextPrepare = e.c.Now().Add(e.c.Retry)
				e.mu.Unlock()
				e.poke()
			}
			return
		}
	}
}

func (e *Engine) handle(ctx context.Context, t *target, ev forge.Event) {
	switch ev.Kind {
	case forge.EventStats:
		e.mu.Lock()
		changed := ev.Stats.Assigned != t.stats.Assigned || ev.Stats.Running != t.stats.Running || ev.Fresh
		t.counted(ev.Fresh, ev.Stats)
		t.stats, t.known, t.connected = ev.Stats, true, true
		if changed {
			e.logf("%s: %s: GitHub counts %d assigned, %d running", t.Repo, t.Queue, ev.Stats.Assigned, ev.Stats.Running)
		}
		down := t.saidDown
		t.saidDown = false
		if ev.Fresh {
			// A new session: what was missed meanwhile is made up from what
			// GitHub says now (section 12, step 4).
			t.reconcile = true
		}
		e.mu.Unlock()
		if down {
			e.logf("%s: GitHub answers again", t.Repo)
		}
		if ev.Fresh {
			e.reconcileOwed(ctx)
		}
	case forge.EventJobAssigned:
		e.mu.Lock()
		t.assignedNow++
		e.mu.Unlock()
	case forge.EventJobStarted:
		e.byRunner(t, ev.RunnerName, func(a ledger.Attempt) {
			if a.Phase != ledger.PhaseRunning {
				e.c.Ledger.Running(a.ID)
			}
		})
	case forge.EventJobEnded:
		if ev.RunnerName == "" {
			// An assignment ended without a runner: a job cancelled before
			// one took it, or GitHub withdrawing it to assign it again.
			e.logf("%s: %s: an assignment ended without a runner (%s): the job may come again", t.Repo, t.Queue, ev.Result)
			return
		}
		var ours []ledger.Attempt
		e.byRunner(t, ev.RunnerName, func(a ledger.Attempt) { ours = append(ours, a) })
		e.mu.Lock()
		if len(ours) > 0 || t.hasEnding(ev.RunnerName) {
			t.ended(ev.RunnerName, true, e.c.Now())
		}
		e.mu.Unlock()
		if found, err := e.c.Ledger.JobEnded(ForgeName, t.Repo.String(), ev.RunnerName, ev.Result); err != nil {
			e.logf("%s: noting the end of %s's job: %v", t.Repo, ev.RunnerName, err)
		} else if found {
			e.logf("%s: %s's job ended: %s", t.Repo, ev.RunnerName, ev.Result)
		}
		for _, a := range ours {
			e.mu.Lock()
			_, live := e.cancels[a.ID]
			if live {
				// Its runner exits on its own; if it lingers, it is ended.
				e.lingers[a.ID] = e.c.Now().Add(e.c.Linger)
			}
			e.mu.Unlock()
			if !live && a.Settling {
				// Cleanup owed, say the runner of a burner that was
				// killed, which GitHub let go only now: settled at once.
				id := a.ID
				e.background("settle:"+id, func() { e.settle(ctx, id, "") })
			}
		}
	case forge.EventDisconnected, forge.EventSessionHeld:
		e.mu.Lock()
		t.known = false
		say := !t.saidDown && ev.Kind == forge.EventDisconnected
		if say {
			t.saidDown = true
		}
		e.mu.Unlock()
		if say {
			e.logf("%s: GitHub doesn't answer: nothing is started or given up for this scale set until it does (%v)", t.Repo, ev.Err)
		} else if ev.Kind == forge.EventSessionHeld {
			e.logf("%s: another session holds scale set %s (a burner that ended without closing it): waiting", t.Repo, t.Queue)
		}
	}
}

func (e *Engine) byRunner(t *target, name string, fn func(ledger.Attempt)) {
	if name == "" {
		return
	}
	all, err := e.c.Ledger.Attempts()
	if err != nil {
		return
	}
	for _, a := range all {
		if a.Repo == t.Repo.String() && a.Queue == t.Queue && strings.EqualFold(a.RunnerName, name) {
			fn(a)
		}
	}
}

// recheck asks again, whether or not a job comes, what put an item on the
// attention list: a refused repo after RecheckRefused, a template that wasn't
// ready after Retry. Its item clears when it's put right.
func (e *Engine) recheck(ctx context.Context) {
	now := e.c.Now()
	for _, t := range e.targets {
		e.mu.Lock()
		due := t.ready && t.refused != "" && !now.Before(t.recheck)
		e.mu.Unlock()
		if due {
			e.background("admit:"+t.Queue, func() {
				cctx, cancel := context.WithTimeout(ctx, time.Minute)
				defer cancel()
				e.admit(cctx, t)
			})
		}
	}
	for _, k := range e.kinds {
		e.tmplMu.Lock()
		due := k.notReady && !now.Before(k.readyNext)
		if due {
			k.readyNext = now.Add(e.c.Retry)
		}
		tmpl := k.Template
		e.tmplMu.Unlock()
		if due {
			e.background("ready:"+k.name, func() {
				cctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
				defer cancel()
				e.readiness(ctx, k, k.Env.Ready(cctx, tmpl))
			})
		}
	}
}

// readiness takes what a kind's Ready answered: an item of the attention list
// for what the user has to see to, with its remedy, cleared when the kind is
// ready again; nothing to tell for "no room now", which passes by itself. It
// says whether an attempt may begin.
func (e *Engine) readiness(ctx context.Context, k *kind, err error) bool {
	ready, disk := "ready:"+k.label(), "disk:"+k.label()
	if err != nil && ctx.Err() != nil {
		return false // burner stops: nothing to say of the template
	}
	var nr *env.NotReady
	switch {
	case err == nil || errors.Is(err, env.ErrNoRoom):
		e.tmplMu.Lock()
		was, said := k.notReady, k.noRoom
		k.notReady, k.noRoom, k.cause = false, err != nil, ""
		e.tmplMu.Unlock()
		e.clear(ready)
		e.clear(disk)
		if was {
			e.logf("the %s environment can take jobs again", k.label())
			// Its jobs waited for this, not for a pause to end.
			e.mu.Lock()
			for _, t := range e.targets {
				if t.Kind == k.name && t.notReadyPause {
					t.pauseUntil, t.notReadyPause = time.Time{}, false
				}
			}
			e.mu.Unlock()
			e.poke()
		}
		if err != nil && !said {
			e.logf("the %s environment: %v: nothing is made, and it is tried again", k.label(), err)
		}
		return err == nil
	case errors.As(err, &nr):
		// A full disk is its own item; every other cause is the kind's one
		// item, whose words follow the cause. Neither is cleared for the
		// other's sake: Ready names the first thing wrong, which says
		// nothing of the rest, so an item goes only when Ready passes.
		key := ready
		if nr.Key == "disk" {
			key = disk
		}
		e.raise(key, "the "+k.label()+" environment can't take a job: "+nr.Cause, cmpOr(nr.Remedy, "burner env check says more")+
			"; its jobs wait in GitHub's queue meanwhile")
	default:
		e.raise(ready, "the "+k.label()+" environment can't take a job: "+err.Error(),
			"burner env check says more; jobs wait in GitHub's queue meanwhile")
	}
	e.tmplMu.Lock()
	was, before := k.notReady, k.cause
	k.notReady, k.readyNext, k.noRoom, k.cause = true, e.c.Now().Add(e.c.Retry), false, err.Error()
	e.tmplMu.Unlock()
	// Said when it begins, and again when the reason changes.
	if !was || before != err.Error() {
		e.logf("the %s environment isn't ready: %v", k.label(), err)
	}
	return false
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// endLingering ends the runners still running past Linger after GitHub said
// their job ended.
func (e *Engine) endLingering() {
	now := e.c.Now()
	e.mu.Lock()
	var end []string
	for id, at := range e.lingers {
		if now.After(at) {
			if cancel, ok := e.cancels[id]; ok {
				cancel()
				end = append(end, id)
			}
			delete(e.lingers, id)
		}
	}
	e.mu.Unlock()
	for _, id := range end {
		e.logf("attempt %s: its job ended and its runner hadn't after %s: ended", id, e.c.Linger)
	}
}

// reconcileOwed reconciles the targets that owe it, in the background.
func (e *Engine) reconcileOwed(ctx context.Context) {
	for _, t := range e.targets {
		e.mu.Lock()
		owed := t.reconcile
		e.mu.Unlock()
		if owed {
			e.background("reconcile:"+t.Queue, func() {
				if e.reconcile(ctx, t) {
					e.mu.Lock()
					t.reconcile = false
					e.mu.Unlock()
				}
			})
		}
	}
}

// reconcile ends every attempt of the target whose runner GitHub no longer
// counts as busy, and marks running those it does: after a reconnect, a
// "job ended" missed while away mustn't keep demand stuck. It says whether it
// could ask GitHub.
func (e *Engine) reconcile(ctx context.Context, t *target) bool {
	all, err := e.c.Ledger.Attempts()
	if err != nil {
		return false
	}
	var mine []ledger.Attempt
	for _, a := range all {
		if a.Repo == t.Repo.String() && a.Queue == t.Queue && a.RunnerName != "" && !a.JobEnded &&
			(a.Phase == ledger.PhaseRunning || a.Phase == ledger.PhaseListening) {
			mine = append(mine, a)
		}
	}
	if len(mine) == 0 {
		return true
	}
	runners, err := e.c.Forge.Runners(ctx, t.Repo)
	if err != nil {
		e.logf("%s: after the reconnect, listing runners: %v (tried again)", t.Repo, err)
		return false
	}
	for _, a := range mine {
		i := slices.IndexFunc(runners, func(r forge.RunnerInfo) bool { return strings.EqualFold(r.Name, a.RunnerName) })
		switch {
		case a.Phase == ledger.PhaseRunning && (i < 0 || !runners[i].Busy):
			e.c.Ledger.JobOver(ForgeName, t.Repo.String(), a.RunnerName, "ended while burner wasn't listening")
			e.logf("%s: %s's job ended while burner wasn't listening", t.Repo, a.RunnerName)
			e.mu.Lock()
			// Over, as a job GitHub says ended is: its counts may still have
			// it, and no instance is made for it.
			t.ended(a.RunnerName, true, e.c.Now())
			_, live := e.cancels[a.ID]
			if live {
				e.lingers[a.ID] = e.c.Now().Add(e.c.Linger) // its runner ends on its own, or is ended
			}
			e.mu.Unlock()
			if !live && a.Settling {
				id := a.ID
				e.background("settle:"+id, func() { e.settle(ctx, id, "") })
			}
		case a.Phase == ledger.PhaseListening && i >= 0 && runners[i].Busy:
			e.c.Ledger.Running(a.ID)
		}
	}
	return true
}

// schedule starts attempts where a scale set has more assigned jobs than
// attempts supplying it, while its pool has places: the targets whose need is
// oldest first.
func (e *Engine) schedule(ctx context.Context) {
	if ctx.Err() != nil || e.Draining() {
		return
	}
	now := e.c.Now()
	type want struct {
		t     *target
		need  int
		since time.Time
	}
	var wants []want
	for _, t := range e.targets {
		e.mu.Lock()
		ok := t.ready && t.known && t.connected && now.After(t.pauseUntil)
		refused := t.refused != "" && now.Before(t.recheck)
		assigned := t.stats.Assigned
		e.mu.Unlock()
		if !ok || refused {
			continue
		}
		supply, err := e.c.Ledger.Supply(ForgeName, t.Repo.String(), t.Queue)
		if err != nil {
			continue
		}
		e.mu.Lock()
		need := assigned - supply - t.endingCount(now) - t.preparing
		if need <= 0 {
			t.needSince = time.Time{}
		} else if t.needSince.IsZero() {
			t.needSince = now
		}
		since := t.needSince
		e.mu.Unlock()
		if need > 0 {
			wants = append(wants, want{t, need, since})
		}
	}
	slices.SortStableFunc(wants, func(a, b want) int { return a.since.Compare(b.since) })
	for _, w := range wants {
		used, err := e.c.Ledger.PoolUsage(w.t.Pool)
		if err != nil {
			continue
		}
		e.mu.Lock()
		preparing := 0
		for _, t := range e.targets {
			if t.Pool == w.t.Pool {
				preparing += t.preparing
			}
		}
		e.mu.Unlock()
		for range min(w.need, e.c.PoolSize(w.t.Pool)-used-preparing) {
			e.start(ctx, w.t)
		}
	}
}

// start prepares one attempt for t: checks first, and only then a place.
func (e *Engine) start(ctx context.Context, t *target) {
	e.mu.Lock()
	t.preparing++
	e.active++
	e.mu.Unlock()
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer e.poke()
		defer e.done()
		a, ok := e.begin(ctx, t)
		e.mu.Lock()
		t.preparing--
		e.mu.Unlock()
		if ok {
			e.attempt(ctx, t, a)
		}
	}()
}

// begin is what comes before a place is taken: the repo is still the one
// served and still admitted, and the template is ready (section 5, step 2).
// Only then does it take the place, in the ledger.
func (e *Engine) begin(ctx context.Context, t *target) (ledger.Attempt, bool) {
	// Bounded: a check under way holds a place back from other targets.
	cctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := e.admit(cctx, t); err != nil {
		e.mu.Lock()
		refused := t.refused != ""
		e.mu.Unlock()
		if !refused {
			e.logf("%s: checking the repo before a job: %v", t.Repo, err)
			e.pauseFor(t, e.c.Retry)
		}
		return ledger.Attempt{}, false
	}
	k := e.kindOf(t)
	if k == nil {
		e.logf("%s: %s: no %q environment on this machine", t.Repo, t.Queue, t.Kind)
		e.pause(t)
		return ledger.Attempt{}, false
	}
	tmpl := e.Template(t.Kind)
	// Its own bound: a slow answer about the repo mustn't pass for an
	// environment that doesn't answer.
	rctx, rcancel := context.WithTimeout(ctx, 2*time.Minute)
	rerr := k.Env.Ready(rctx, tmpl)
	rcancel()
	if !e.readiness(ctx, k, rerr) {
		if errors.Is(rerr, env.ErrNoRoom) {
			e.pauseFor(t, e.c.Retry) // no room now: nothing to wait out but that
		} else if ctx.Err() == nil {
			e.pause(t)
			e.mu.Lock()
			t.notReadyPause = true
			e.mu.Unlock()
		}
		return ledger.Attempt{}, false
	}
	if e.Draining() {
		return ledger.Attempt{}, false // burner is stopping: no place taken
	}
	a, err := e.c.Ledger.Begin(ledger.Spec{Forge: ForgeName, Repo: t.Repo.String(), Queue: t.Queue, Label: t.Labels[0],
		Pool: t.Pool, Backend: k.Backend, Template: tmpl, HandlePrefix: t.HandlePrefix}, e.c.PoolSize(t.Pool))
	switch {
	case errors.Is(err, ledger.ErrPoolFull):
		return ledger.Attempt{}, false
	case err != nil:
		e.logf("%s: beginning an attempt: %v", t.Repo, err)
		e.pause(t)
		return ledger.Attempt{}, false
	}
	return a, true
}

func (e *Engine) pause(t *target) { e.pauseFor(t, e.c.Pause) }

func (e *Engine) pauseFor(t *target, d time.Duration) {
	e.mu.Lock()
	t.pauseUntil, t.notReadyPause = e.c.Now().Add(d), false
	e.mu.Unlock()
}

// settle ends an attempt, bounded: by SettleWait, or on a stop by StopWait.
func (e *Engine) settle(ctx context.Context, id, outcome string) {
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.cleanupWait(ctx))
	defer cancel()
	done, err := e.c.Ledger.Settle(sctx, id, outcome, e.c.Settlers)
	switch {
	case errors.Is(err, ledger.ErrNotFound):
	case err != nil:
		e.logf("attempt %s: cleanup: %v (still owed, tried again)", id, err)
	case !done:
		e.logf("attempt %s: cleanup not finished: still owed, tried again", id)
	}
}

// attempt is one instance and one runner, from making to settling.
func (e *Engine) attempt(ctx context.Context, t *target, a ledger.Attempt) {
	fail := func(what string, err error) {
		e.logf("%s: %s: %s: %v", t.Repo, a.Handle, what, err)
		e.pause(t)
		e.settle(ctx, a.ID, what+": "+err.Error())
	}
	k := e.kindOf(t)
	if k == nil {
		fail("its environment", fmt.Errorf("no %q environment on this machine", t.Kind))
		return
	}
	// An instance the host has no room for now (a Mac's two macOS VMs are
	// taken, by VMs burner can't see): nothing is kept of it, and it is
	// tried again later. Not an error to tell of, and not held against the
	// template (section 6).
	noRoom := func(err error) bool {
		if !errors.Is(err, env.ErrNoRoom) {
			return false
		}
		e.logf("%s: %s: %v: nothing is kept of it, and it is tried again later", t.Repo, a.Handle, err)
		e.pause(t)
		e.settle(ctx, a.ID, "no room for it now")
		return true
	}
	e.logf("%s: %s: making instance %s", t.Repo, t.Queue, a.Handle)
	// Go's timers don't run while the machine sleeps: neither bound counts
	// the time a Mac was asleep.
	cctx, cancel := context.WithTimeout(ctx, e.c.CreateTimeout)
	instanceID, err := k.Env.Create(cctx, a.Template, a.Handle)
	cancel()
	if err != nil {
		if errors.Is(err, env.ErrNothingMade) {
			// The backend says nothing of it is left: the place is freed now,
			// not after the create timeout.
			e.c.Ledger.CreateFailed(a.ID, err.Error())
		}
		if noRoom(err) {
			return
		}
		fail("making the instance", err)
		return
	}
	if _, err := e.c.Ledger.Created(a.ID, instanceID); err != nil {
		fail("noting the instance", err)
		return
	}
	sctx, cancel := context.WithTimeout(ctx, e.c.CreateTimeout)
	err = k.Env.Start(sctx, a.Handle)
	cancel()
	if err != nil {
		if noRoom(err) {
			return
		}
		fail("starting the instance", err)
		return
	}
	prof, err := k.Env.Profile(a.Template)
	if err != nil {
		fail("the template's profile", err)
		return
	}
	name := t.Queue + "-" + randomPart()
	if _, err := e.c.Ledger.RunnerRequested(a.ID, name); err != nil {
		fail("noting the runner", err)
		return
	}
	one, err := e.c.Forge.NewRunner(ctx, t.Repo, t.q.ID, name)
	if err != nil {
		fail("registering the runner", err)
		return
	}
	if _, err := e.c.Ledger.RunnerRegistered(a.ID, one.ID); err != nil {
		fail("noting the runner's ID", err)
		return
	}
	e.logf("%s: %s: runner %s starting", t.Repo, a.Handle, name)
	jctx, cancel := context.WithTimeout(ctx, e.c.JobTimeout)
	defer cancel()
	e.mu.Lock()
	e.cancels[a.ID] = cancel
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		delete(e.cancels, a.ID)
		delete(e.lingers, a.ID)
		e.mu.Unlock()
	}()
	listening := make(chan struct{})
	var once sync.Once
	var said sync.Map // each of the runner's lines is acted on once: it prints some twice
	var held sync.Once
	defer func() {
		if _, ok := said.Load("held"); ok && e.c.Awake != nil {
			e.c.Awake.Release()
		}
	}()
	jobLines := 0
	lines := &lineWriter{fn: func(l string) {
		// The runner's own lines, not its trace (it prints each twice, the
		// second as "[RUNNER … ] WRITE LINE"), at most 300 a job: burner's
		// lines mustn't drown in them.
		if e.c.JobLog != nil && jobLines < 300 && !strings.HasPrefix(strings.TrimSpace(l), "[RUNNER ") &&
			!strings.HasPrefix(strings.TrimSpace(l), "[WORKER ") {
			jobLines++
			e.c.JobLog(a.Handle, l)
		}
		if strings.Contains(l, lineRunning) && e.c.Awake != nil {
			held.Do(func() {
				said.Store("held", true)
				e.c.Awake.Hold()
			})
		}
		for _, key := range []string{lineListening, lineRunning} {
			if strings.Contains(l, key) {
				if _, dup := said.LoadOrStore(key, true); dup {
					return
				}
			}
		}
		if strings.Contains(l, lineListening) {
			once.Do(func() { close(listening) })
		}
		e.runnerLine(t, a, l)
	}}
	neverUp := false
	var upMu sync.Mutex
	go func() {
		select {
		case <-listening:
		case <-jctx.Done():
		case <-time.After(e.c.StartTimeout):
			upMu.Lock()
			neverUp = true
			upMu.Unlock()
			cancel()
		}
	}()
	code, err := k.Env.Exec(jctx, a.Handle, RunnerCommand(prof, one.Secret), lines)
	lines.flush()
	upMu.Lock()
	never := neverUp
	upMu.Unlock()
	now, gerr := e.c.Ledger.Get(a.ID)
	hadJob := gerr == nil && (now.Phase == ledger.PhaseRunning || now.JobEnded)
	outcome := fmt.Sprintf("runner exited %d", code)
	switch {
	case never:
		outcome = "the runner didn't come up in time"
	case ctx.Err() != nil:
		outcome = "burner stopped"
	case errors.Is(err, env.ErrNoExitCode):
		outcome = "the instance failed: " + err.Error()
	case err != nil:
		outcome = "the runner: " + err.Error()
	}
	e.logf("%s: %s: %s", t.Repo, a.Handle, outcome)
	// A one-job runner that exits on its own has had its job, whether or not
	// its "Running job" line was seen.
	exited := err == nil && !never && ctx.Err() == nil && (code == 0 || hadJob)
	if gerr == nil && (now.Phase == ledger.PhaseRunning || exited) && !now.JobEnded {
		e.mu.Lock()
		t.ended(name, false, e.c.Now())
		e.mu.Unlock()
	}
	givenUp := gerr != nil || (now.Settling && strings.HasPrefix(now.Outcome, "given up"))
	if ctx.Err() == nil && !exited && !hadJob && !givenUp {
		// A job that didn't run (section 6): the target pauses, so an
		// instance that fails isn't made again at once.
		e.pause(t)
	}
	e.settle(ctx, a.ID, outcome)
}

// RunnerCommand starts the one-job runner. Its secret comes on standard
// input: it is on no command line, in no environment burner made, and in
// nothing Docker keeps about the container. The shell reads it and gives it
// to the runner, the one that needs it, in the runner's own environment.
func RunnerCommand(p env.Profile, secret string) env.Command {
	script := `IFS= read -r ACTIONS_RUNNER_INPUT_JITCONFIG || exit 64; export ACTIONS_RUNNER_INPUT_JITCONFIG; exec ./run.sh`
	args := append(slices.Clone(p.Shell), script)
	return env.Command{Args: args, Dir: p.RunnerDir, Stdin: strings.NewReader(secret + "\n")}
}

// What the runner prints when it waits for a job, and when it has one.
const (
	lineListening = "Listening for Jobs"
	lineRunning   = "Running job:"
)

func (e *Engine) runnerLine(t *target, a ledger.Attempt, l string) {
	switch {
	case strings.Contains(l, lineListening):
		e.c.Ledger.Listening(a.ID)
		e.logf("%s: %s: runner waits for a job (%s after its instance was begun)", t.Repo, a.Handle,
			e.c.Now().Sub(a.Began).Round(100*time.Millisecond))
	case strings.Contains(l, lineRunning):
		e.c.Ledger.Running(a.ID)
		// burner's own words: the job's name is the job's, and stays in the
		// runner's lines, marked.
		e.logf("%s: %s: the runner took its job", t.Repo, a.Handle)
	}
}

// giveUps ends waiting runners that won't get a job: one that waited NoJob
// (section 6), and ones its scale set has no job for any more, after Excess.
// GiveUp lets a job taken at that moment win.
func (e *Engine) giveUps(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	all, err := e.c.Ledger.Attempts()
	if err != nil {
		return
	}
	now := e.c.Now()
	self := e.c.Ledger.Self()
	for _, t := range e.targets {
		e.mu.Lock()
		known := t.known && t.connected
		assigned := t.stats.Assigned
		ending := t.endingCount(now)
		e.mu.Unlock()
		var waiting []ledger.Attempt
		supply := 0
		for _, a := range all {
			if a.Repo != t.Repo.String() || a.Queue != t.Queue {
				continue
			}
			if a.Supplies() {
				supply++
			}
			if a.Owner == self && a.Phase == ledger.PhaseListening && !a.Settling && !a.JobEnded {
				waiting = append(waiting, a)
			}
		}
		slices.SortFunc(waiting, func(a, b ledger.Attempt) int { return b.Listening.Compare(a.Listening) }) // newest first
		excess := 0
		if known {
			excess = supply + ending - assigned // nothing is given up on counts GitHub isn't giving now
		}
		draining := e.Draining()
		for _, a := range waiting {
			switch {
			case draining:
				e.giveUp(ctx, t, a, "burner is stopping")
			case now.Sub(a.Listening) >= e.c.NoJob:
				e.giveUp(ctx, t, a, "no job came")
			case excess > 0 && now.Sub(a.Listening) >= e.c.Excess:
				excess--
				e.giveUp(ctx, t, a, "its scale set has no job for it")
			}
		}
	}
}

func (e *Engine) giveUp(ctx context.Context, t *target, a ledger.Attempt, why string) {
	e.mu.Lock()
	if at, ok := e.giving[a.ID]; ok && (at.IsZero() || e.c.Now().Before(at)) {
		e.mu.Unlock()
		return // under way, or failed and not due again
	}
	e.giving[a.ID] = time.Time{}
	e.active++
	e.mu.Unlock()
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer e.poke()
		defer e.done()
		gctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.cleanupWait(ctx))
		defer cancel()
		took, done, err := e.c.Ledger.GiveUp(gctx, a.ID, "given up: "+why, e.c.Settlers)
		e.mu.Lock()
		if err != nil {
			e.giving[a.ID] = e.c.Now().Add(e.c.Retry) // tried again, not at once
		} else {
			delete(e.giving, a.ID)
		}
		e.mu.Unlock()
		switch {
		case took:
			e.logf("%s: %s: took a job as it was given up: it runs", t.Repo, a.Handle)
		case err != nil:
			e.logf("%s: %s: giving up (%s): %v (tried again)", t.Repo, a.Handle, why, err)
		default:
			e.logf("%s: %s: given up, %s (done %v)", t.Repo, a.Handle, why, done)
		}
	}()
}

// randomPart is a runner name's part that can't repeat: ten of [a-z0-9].
func randomPart() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 10)
	rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

// printable keeps a runner's line from carrying control sequences, and only
// its end (section 9: what a runner prints is in part the job's).
func printable(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' {
			return ' '
		}
		if r == '\t' || (r >= 0x20 && r != 0x7f && !(r >= 0x80 && r < 0xa0)) {
			return r
		}
		return -1
	}, s)
	if len(s) > max {
		s = s[len(s)-max:]
	}
	return s
}

// lineWriter calls fn for each line written to it, keeping at most 64 KiB of
// a line that doesn't end.
type lineWriter struct {
	mu  sync.Mutex
	buf []byte
	fn  func(string)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := slices.Index(w.buf, '\n')
		if i < 0 {
			break
		}
		w.fn(strings.TrimRight(string(w.buf[:i]), "\r"))
		w.buf = w.buf[i+1:]
	}
	if len(w.buf) > 64<<10 {
		w.buf = w.buf[len(w.buf)-64<<10:]
	}
	return len(p), nil
}

func (w *lineWriter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) > 0 {
		w.fn(string(w.buf))
		w.buf = nil
	}
}

// TargetState is what status shows of a target.
type TargetState struct {
	Repo        string      `json:"repo"`
	Queue       string      `json:"queue"`
	ScaleSet    int         `json:"scale_set,omitempty"`
	Labels      []string    `json:"labels"`
	Pool        string      `json:"pool"`
	Watched     bool        `json:"watched"`
	Connected   bool        `json:"connected"`
	Counts      forge.Stats `json:"counts"`
	Refused     string      `json:"refused,omitempty"`
	PausedUntil time.Time   `json:"paused_until,omitzero"`
}

// Snapshot is what the engine knows of its targets now.
func (e *Engine) Snapshot() []TargetState {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.c.Now()
	var out []TargetState
	for _, t := range e.targets {
		ts := TargetState{Repo: t.Repo.String(), Queue: t.Queue, ScaleSet: t.q.ID, Labels: slices.Clone(t.Labels), Pool: t.Pool,
			Watched: t.ready, Connected: t.connected && t.known, Counts: t.stats, Refused: t.refused}
		if now.Before(t.pauseUntil) {
			ts.PausedUntil = t.pauseUntil
		}
		out = append(out, ts)
	}
	return out
}
