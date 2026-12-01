package serve

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/burner-ci/burner/internal/token"
)

type items struct {
	mu sync.Mutex
	m  map[string][2]string
}

func (i *items) Raise(key, cause, remedy string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.m == nil {
		i.m = map[string][2]string{}
	}
	i.m[key] = [2]string{cause, remedy}
}

func (i *items) Clear(key string) { i.mu.Lock(); defer i.mu.Unlock(); delete(i.m, key) }

func (i *items) get(key string) (cause, remedy string, ok bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	v, ok := i.m[key]
	return v[0], v[1], ok
}

// A token that ends within a week is an item of the attention list, with what
// to do; one that ends later, or has no end GitHub tells of, isn't.
func TestTokenItem(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	att := &items{}
	tokenItem(att, now.Add(8*24*time.Hour), true, token.FromKeychain, now)
	if _, _, ok := att.get("token"); ok {
		t.Fatal("an item for a token that ends in 8 days")
	}
	tokenItem(att, now.Add(7*24*time.Hour), true, token.FromKeychain, now)
	cause, remedy, ok := att.get("token")
	if !ok || !strings.Contains(cause, "the one set with burner token set") || !strings.Contains(cause, "in 7 days") ||
		!strings.Contains(remedy, "burner token set") || !strings.Contains(remedy, "Administration") {
		t.Fatalf("%q / %q / %v", cause, remedy, ok)
	}
	tokenItem(att, now.Add(30*time.Hour), true, token.FromKeychain, now)
	if cause, _, _ := att.get("token"); !strings.Contains(cause, "in 30 hours") {
		t.Fatal(cause)
	}
	tokenItem(att, now.Add(-time.Hour), true, token.FromFile, now)
	if cause, _, _ := att.get("token"); !strings.Contains(cause, "expired on") || !strings.Contains(cause, "GitHub refuses it") {
		t.Fatal(cause)
	}
	// gh's own token: another remedy.
	tokenItem(att, now.Add(24*time.Hour), true, token.FromGH, now)
	if cause, remedy, _ := att.get("token"); !strings.Contains(cause, "gh's") || !strings.Contains(remedy, "gh auth login") {
		t.Fatal(cause, remedy)
	}
	// Another token was set: no end, or a far one.
	tokenItem(att, time.Time{}, false, token.FromKeychain, now)
	if _, _, ok := att.get("token"); ok {
		t.Fatal("the item stayed for a token with no end")
	}
	tokenItem(att, now.Add(24*time.Hour), true, token.FromKeychain, now)
	tokenItem(att, now.Add(90*24*time.Hour), true, token.FromKeychain, now)
	if _, _, ok := att.get("token"); ok {
		t.Fatal("the item stayed after a new token was set")
	}
}

// The watch asks GitHub, then reads its word: at start, and again later; a
// call that fails leaves the last word standing.
func TestWatchToken(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	att := &items{}
	var mu sync.Mutex
	asked, fail := 0, false
	at, known := now.Add(48*time.Hour), false // nothing known until GitHub was asked
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go watchToken(ctx, func(context.Context) error {
		mu.Lock()
		defer mu.Unlock()
		asked++
		if fail {
			return errors.New("GitHub doesn't answer")
		}
		known = true
		return nil
	}, func() (time.Time, bool) { mu.Lock(); defer mu.Unlock(); return at, known }, func() string { return token.FromKeychain },
		att, func() time.Time { return now }, 10*time.Millisecond)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, _, ok := att.get("token"); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the item never came")
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	fail = true
	n := asked
	mu.Unlock()
	time.Sleep(60 * time.Millisecond)
	mu.Lock()
	more := asked > n
	mu.Unlock()
	if !more {
		t.Fatal("GitHub wasn't asked again")
	}
	if _, _, ok := att.get("token"); !ok {
		t.Fatal("a call that failed took the item off")
	}
}
