package ledger

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/burner-ci/burner/internal/fsys"
)

// hookFS runs hook once, right after the at-th release of the file lock.
type hookFS struct {
	fsys.FS
	mu   sync.Mutex
	n    int
	at   int
	hook func()
}

func (h *hookFS) Lock(name string) (func() error, error) {
	u, err := h.FS.Lock(name)
	if err != nil {
		return nil, err
	}
	return func() error {
		e := u()
		h.mu.Lock()
		h.n++
		var hk func()
		if h.n == h.at {
			hk, h.hook = h.hook, nil
		}
		h.mu.Unlock()
		if hk != nil {
			hk()
		}
		return e
	}, nil
}

// A Settle runs to its end between Recover's reading of the list and its taking
// of the attempt's lock: Recover must go by what the ledger says now.
func TestRecoverRereadsUnderTheLock(t *testing.T) {
	for _, fails := range []bool{false, true} {
		w := newWorld(t)
		hfs := &hookFS{FS: fsys.OS{}}
		l := w.open(ownerA, hfs)
		if _, err := w.lifecycle(ctx, l, 9); err != nil {
			t.Fatal(err)
		}
		a := mustOne(t, l)
		l.mine(a.ID, func(x *Attempt) error { x.Settling = true; return nil })
		if fails {
			w.b.noDelete = 1
		}
		hfs.mu.Lock()
		hfs.n, hfs.at = 0, 2 // Recover: the first list, then the list it works from
		hfs.hook = func() { l.Settle(ctx, a.ID, "", w.settlers()) }
		hfs.mu.Unlock()
		rep, err := l.Recover(ctx, w.live, w.settlers())
		if err != nil {
			t.Fatal(err)
		}
		if hfs.hook != nil {
			t.Fatal("the hook never ran")
		}
		if fails {
			got := mustOne(t, l)
			if w.b.calls != 1 || got.Tries != 1 {
				t.Fatalf("fails=%v: Recover retried at once what Settle had just put off: Destroy %d, tries %d", fails, w.b.calls, got.Tries)
			}
			continue
		}
		if w.b.calls != 1 || w.f.removes != 1 || rep.Finished != 0 {
			t.Fatalf("fails=%v: Recover worked from the stale entry: Destroy %d, RemoveRunner %d, finished %d", fails, w.b.calls, w.f.removes, rep.Finished)
		}
	}
}

// A holder lets go while another waits: the waiter then holds the same lock a
// third caller sees. And a Recover alone leaves no entry.
func TestOneLockEntryPerAttempt(t *testing.T) {
	w := newWorld(t)
	l := w.open(ownerA, nil)
	relA, err := l.work(ctx, "x")
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan func(), 1)
	go func() { r, _ := l.work(ctx, "x"); got <- r }()
	for { // until B is counted as waiting
		l.mu.Lock()
		n := l.working["x"].refs
		l.mu.Unlock()
		if n == 2 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	relA()
	relB := <-got
	if r, ok := l.tryWork("x"); ok {
		r()
		t.Fatal("a third caller took the lock while the waiter that got it holds it: two entries for one ID")
	}
	relB()
	if n := l.workHeld(); n != 0 {
		t.Fatalf("%d entries kept", n)
	}

	if _, err := w.lifecycle(ctx, l, 9); err != nil {
		t.Fatal(err)
	}
	a := mustOne(t, l)
	l.mine(a.ID, func(x *Attempt) error { x.Settling = true; return nil })
	if rep, err := l.Recover(ctx, w.live, w.settlers()); err != nil || rep.Finished != 1 {
		t.Fatal(rep, err)
	}
	if n := l.workHeld(); n != 0 {
		t.Fatalf("%d entries kept after a Recover alone", n)
	}
}

// A Settle whose context has already ended, with the lock free or held: the
// attempt is handed to Recover either way.
func TestSettleWithEndedContextHandsOver(t *testing.T) {
	for _, held := range []bool{false, true} {
		for range 50 {
			w := newWorld(t)
			l := w.open(ownerA, nil)
			if _, err := w.lifecycle(ctx, l, 9); err != nil {
				t.Fatal(err)
			}
			a := mustOne(t, l)
			var release func()
			if held {
				release, _ = l.work(ctx, a.ID)
			}
			c, cancel := context.WithCancel(ctx)
			cancel()
			l.Settle(c, a.ID, "stopping", w.settlers())
			if left, _ := l.Attempts(); len(left) == 1 && !left[0].Settling {
				t.Fatalf("held=%v: left as if under way: %+v", held, left[0])
			}
			if held {
				release()
			}
			w.recoverAll(ctx, l)
			w.clean(l)
		}
	}
}
