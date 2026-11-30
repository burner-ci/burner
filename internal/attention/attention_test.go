package attention

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The command runs once when an item appears and once when it clears, with
// the item's words and an explicit, short environment: none of burner's.
func TestCommandOncePerChange(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "calls")
	script := filepath.Join(dir, "notify")
	os.WriteFile(script, []byte("#!/bin/sh\nenv | sort >> '"+out+"'\necho --- >> '"+out+"'\n"), 0o755)
	t.Setenv("GH_TOKEN", "ghp_secret_do_not_pass")
	t.Setenv("BURNER_SOMETHING", "do-not-pass")
	l := New([]string{script}, nil)
	l.Raise("sign-in", "GitHub refuses the token", "burner token set")
	l.Wait(10 * time.Second)
	l.Raise("sign-in", "GitHub refuses the token still", "burner token set") // already there
	l.Wait(10 * time.Second)
	l.Clear("sign-in")
	l.Wait(10 * time.Second)
	l.Clear("sign-in") // gone already
	l.Wait(10 * time.Second)
	b, _ := os.ReadFile(out)
	calls := strings.Split(strings.TrimSpace(string(b)), "---")
	if len(calls) != 3 { // two calls and the trailing separator's empty part
		t.Fatalf("%d calls:\n%s", len(calls)-1, b)
	}
	if !strings.Contains(calls[0], "BURNER_ATTENTION=appeared") || !strings.Contains(calls[0], "BURNER_ATTENTION_CAUSE=GitHub refuses the token") ||
		!strings.Contains(calls[0], "BURNER_ATTENTION_KEY=sign-in") || !strings.Contains(calls[0], "BURNER_ATTENTION_REMEDY=burner token set") ||
		!strings.Contains(calls[1], "BURNER_ATTENTION=cleared") {
		t.Fatalf("%s", b)
	}
	if strings.Contains(string(b), "do-not-pass") || strings.Contains(string(b), "ghp_") {
		t.Fatalf("the command got burner's environment:\n%s", b)
	}
	for _, kv := range strings.Split(calls[0], "\n") {
		k, _, _ := strings.Cut(strings.TrimSpace(kv), "=")
		switch k {
		case "", "PATH", "HOME", "PWD", "SHLVL", "_", "BURNER_ATTENTION", "BURNER_ATTENTION_KEY", "BURNER_ATTENTION_CAUSE", "BURNER_ATTENTION_REMEDY", "OLDPWD":
		default:
			t.Errorf("the command got %s", k)
		}
	}
}

func TestItems(t *testing.T) {
	l := New(nil, nil)
	l.Raise("a", "x", "y")
	l.Raise("refused:octo/demo", "x", "y")
	l.Raise("refused:octo/other", "x", "y")
	l.ClearPrefix("refused:", "refused:octo/other")
	var keys []string
	for _, it := range l.Items() {
		keys = append(keys, it.Key)
	}
	if strings.Join(keys, ",") != "a,refused:octo/other" {
		t.Fatal(keys)
	}
}

// The command's runs come in order, one at a time; and one that leaves a
// child holding its output doesn't hold burner: the runs are over while the
// children still live. It is the children that are looked at, not a clock: a
// machine that stalls for a while (macOS CI did, for 17 seconds, on
// 2026-11-30) makes a run slow, not wrong.
func TestCommandInOrder(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "calls")
	pids := filepath.Join(dir, "pids")
	script := filepath.Join(dir, "notify")
	os.WriteFile(script, []byte("#!/bin/sh\n[ \"$BURNER_ATTENTION\" = appeared ] && sleep 0.3\necho $BURNER_ATTENTION >> '"+out+"'\n"+
		"sleep 600 &\necho $! >> '"+pids+"'\n"), 0o755)
	l := New([]string{script}, nil)
	l.waitDelay = 300 * time.Millisecond
	children := func() []int {
		var ps []int
		b, _ := os.ReadFile(pids)
		for _, f := range strings.Fields(string(b)) {
			if p, err := strconv.Atoi(f); err == nil {
				ps = append(ps, p)
			}
		}
		return ps
	}
	defer func() {
		for _, p := range children() {
			syscall.Kill(p, syscall.SIGKILL)
		}
	}()
	l.Raise("k", "c", "r")
	l.Clear("k")
	done := make(chan struct{})
	go func() { l.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Minute):
		t.Fatal("the runs were held by the children of the command")
	}
	b, _ := os.ReadFile(out)
	if string(b) != "appeared\ncleared\n" {
		t.Fatalf("%q", b)
	}
	ps := children()
	if len(ps) != 2 {
		t.Fatalf("%d children noted", len(ps))
	}
	for _, p := range ps {
		if err := syscall.Kill(p, 0); err != nil {
			t.Fatalf("child %d had ended (%v): the runs waited for it, or it never held anything", p, err)
		}
	}
}

// Wait is bounded: commands still under way don't hold burner's stop.
func TestWaitIsBounded(t *testing.T) {
	l := New([]string{"/usr/bin/true"}, nil)
	release := make(chan struct{})
	l.do = func(job) { <-release }
	defer close(release)
	l.Raise("k", "c", "r")
	start := time.Now()
	l.Wait(200 * time.Millisecond)
	if d := time.Since(start); d < 150*time.Millisecond {
		t.Fatalf("Wait returned after %s with a command under way", d)
	}
}

// The command's runs come in the order the list changed, whoever changed it:
// an item raised and cleared from several goroutines at once is told
// "appeared", then "cleared", turn about, and never "cleared" first.
func TestCommandOrderAcrossGoroutines(t *testing.T) {
	l := New([]string{"/usr/bin/true"}, nil)
	var mu sync.Mutex
	var seen []string
	l.do = func(j job) {
		mu.Lock()
		seen = append(seen, j.event)
		mu.Unlock()
	}
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 500 {
				if (g+i)%2 == 0 {
					l.Raise("k", "c", "r")
				} else {
					l.Clear("k")
				}
			}
		}()
	}
	wg.Wait()
	l.Wait(30 * time.Second)
	mu.Lock()
	defer mu.Unlock()
	if len(seen) == 0 {
		t.Fatal("nothing was told")
	}
	for i, ev := range seen {
		want := "appeared"
		if i%2 == 1 {
			want = "cleared"
		}
		if ev != want {
			t.Fatalf("change %d of %d was told as %q after %q", i, len(seen), ev, seen[max(0, i-1)])
		}
	}
}

// A queue with no room drops a change, and what the command then hears of an
// item still goes appeared, cleared, turn about: never a "cleared" for an
// "appeared" it wasn't told, nor an "appeared" twice.
func TestCommandOrderWhenBehind(t *testing.T) {
	l := New([]string{"/usr/bin/true"}, nil)
	var mu sync.Mutex
	seen := map[string][]string{}
	hold := make(chan struct{})
	l.do = func(j job) {
		<-hold
		mu.Lock()
		seen[j.it.Key] = append(seen[j.it.Key], j.event)
		mu.Unlock()
	}
	// The worker holds the first change; the queue (256) fills, and drops.
	for i := range 2000 {
		k := "k" + strconv.Itoa(i%7)
		if (i/7)%2 == 0 {
			l.Raise(k, "c", "r")
		} else {
			l.Clear(k)
		}
	}
	close(hold)
	l.Wait(30 * time.Second)
	mu.Lock()
	defer mu.Unlock()
	total := 0
	for k, evs := range seen {
		total += len(evs)
		for i, ev := range evs {
			want := "appeared"
			if i%2 == 1 {
				want = "cleared"
			}
			if ev != want {
				t.Fatalf("%s: change %d was told as %q: %v", k, i, ev, evs)
			}
		}
	}
	if total == 0 || total >= 2000 {
		t.Fatalf("%d changes told: the queue was never full, or nothing ran", total)
	}
}
