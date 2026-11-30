// Package attention is section 6's list: whatever needs the user, each item
// with a cause and a remedy. A command set in config.toml is run once when an
// item appears and once when it clears, so the user hears of it without
// asking. The command gets an explicit, short environment, and never burner's
// token.
package attention

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"sync"
	"time"
)

// Item is one thing that needs the user.
type Item struct {
	Key    string    `json:"key"` // what it is about: "sign-in", "ready:linux", "refused:octo/demo", ...
	Cause  string    `json:"cause"`
	Remedy string    `json:"remedy"`
	Since  time.Time `json:"since"`
}

// List is the attention list.
type List struct {
	mu      sync.Mutex
	items   map[string]Item
	command []string
	log     func(format string, args ...any)
	now     func() time.Time
	wg      sync.WaitGroup
	queue   chan job // the command runs one at a time, in order
	// told is the last change queued for the command, by item: "appeared",
	// or absent once "cleared" was. A change the queue had no room for isn't
	// one, so what the command hears of an item is always appeared, then
	// cleared, turn about.
	told map[string]bool
	// do runs the command for one change; waitDelay is how long a run is
	// waited for once the command has exited with a child still holding its
	// output. Tests set both.
	do        func(job)
	waitDelay time.Duration
}

type job struct {
	event string
	it    Item
}

// New is a list that runs command (none: nothing runs) on each change, and
// logs with log.
func New(command []string, log func(format string, args ...any)) *List {
	if log == nil {
		log = func(string, ...any) {}
	}
	l := &List{items: map[string]Item{}, told: map[string]bool{}, command: command, log: log, now: time.Now, queue: make(chan job, 256),
		waitDelay: 5 * time.Second}
	l.do = l.execute
	if len(command) > 0 {
		go l.worker()
	}
	return l
}

// Raise puts an item on the list, or updates its words; the command runs
// only when it wasn't there.
func (l *List) Raise(key, cause, remedy string) {
	l.mu.Lock()
	old, had := l.items[key]
	it := Item{Key: key, Cause: cause, Remedy: remedy, Since: l.now()}
	if had {
		it.Since = old.Since
	}
	l.items[key] = it
	// Queued under the lock that changed the list: the command's runs then
	// come in the order of the changes, whichever goroutines made them.
	// Queued after it, a "cleared" could pass the "appeared" it follows.
	behind := false
	if !had && !l.told[key] {
		if l.run("appeared", it) {
			l.told[key] = len(l.command) > 0
		} else {
			behind = true
		}
	}
	l.mu.Unlock()
	if !had {
		l.log("needs attention: %s: %s (remedy: %s)", key, cause, remedy)
	}
	if behind {
		l.log("the attention command is behind: appeared %s not told", key)
	}
}

// Clear takes an item off; the command runs only when it was there.
func (l *List) Clear(key string) {
	l.mu.Lock()
	it, had := l.items[key]
	delete(l.items, key)
	// Told only of an item the command was told appeared.
	behind := false
	if had && l.told[key] {
		if l.run("cleared", it) {
			delete(l.told, key)
		} else {
			behind = true
		}
	}
	l.mu.Unlock()
	if had {
		l.log("no longer needs attention: %s", key)
	}
	if behind {
		l.log("the attention command is behind: cleared %s not told", key)
	}
}

// ClearPrefix clears every item whose key starts with prefix except those in
// keep.
func (l *List) ClearPrefix(prefix string, keep ...string) {
	l.mu.Lock()
	var gone []string
	for k := range l.items {
		if len(k) >= len(prefix) && k[:len(prefix)] == prefix && !slices.Contains(keep, k) {
			gone = append(gone, k)
		}
	}
	l.mu.Unlock()
	for _, k := range gone {
		l.Clear(k)
	}
}

// Items is the list, oldest first.
func (l *List) Items() []Item {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Item, 0, len(l.items))
	for _, it := range l.items {
		out = append(out, it)
	}
	slices.SortFunc(out, func(a, b Item) int { return a.Since.Compare(b.Since) })
	return out
}

// Wait waits for the commands under way, d at most.
func (l *List) Wait(d time.Duration) {
	done := make(chan struct{})
	go func() { l.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
	}
}

// Env is what the command gets: what it needs to know of the item and to
// run, and nothing of burner's (no token, none of burner's environment).
func Env(event string, it Item) []string {
	return []string{
		"PATH=/usr/bin:/bin:/usr/sbin:/sbin",
		"HOME=" + os.Getenv("HOME"),
		"BURNER_ATTENTION=" + event,
		"BURNER_ATTENTION_KEY=" + it.Key,
		"BURNER_ATTENTION_CAUSE=" + it.Cause,
		"BURNER_ATTENTION_REMEDY=" + it.Remedy,
	}
}

// run queues the command for one change, and says whether it could: it never
// waits (it is called with the list locked), and a queue that is full drops
// the change. l.mu is held.
func (l *List) run(event string, it Item) bool {
	if len(l.command) == 0 {
		return true
	}
	l.wg.Add(1)
	select {
	case l.queue <- job{event, it}:
		return true
	default:
		l.wg.Done()
		return false
	}
}

// worker runs the command for each change in turn: a "cleared" never comes
// before its "appeared".
func (l *List) worker() {
	for j := range l.queue {
		l.do(j)
		l.wg.Done()
	}
}

// execute runs the command for one change.
func (l *List) execute(j job) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, l.command[0], l.command[1:]...)
	cmd.Env = Env(j.event, j.it)
	cmd.Dir = "/"
	cmd.WaitDelay = l.waitDelay // a child left holding its output doesn't hold burner
	if out, err := cmd.CombinedOutput(); err != nil {
		if len(out) > 300 {
			out = out[len(out)-300:]
		}
		l.log("the attention command failed (%s %s): %v: %s", j.event, j.it.Key, err, out)
	}
}
