package ledger

import (
	"context"
	"errors"
	"testing"
)

// A free attempt lock is taken even with a context that has ended: the cleanup
// that asks for it may be running on a cancelled context. A held one is waited
// for only while the context lasts.
func TestFreeLockTakenWhateverTheContext(t *testing.T) {
	l := &Ledger{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Go's select picks at random among ready cases: asked many times, a
	// lock that is only sometimes taken shows.
	for range 200 {
		release, err := l.work(ctx, "a0")
		if err != nil {
			t.Fatalf("a free lock refused to an ended context: %v", err)
		}
		release()
	}
	release, err := l.work(ctx, "a1")
	if err != nil {
		t.Fatalf("a free lock refused to an ended context: %v", err)
	}
	if _, err := l.work(ctx, "a1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("a held lock taken: %v", err)
	}
	release()
	if len(l.working) != 0 {
		t.Fatalf("entries left: %v", l.working)
	}
}
