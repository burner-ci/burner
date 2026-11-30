package logbook

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fixed() time.Time { return time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC) }

// A job's text can't pass for burner's: it is marked, on one line, and
// burner's lines never carry the mark.
func TestJobTextMarked(t *testing.T) {
	b, _ := Open("", Options{Now: fixed})
	b.Job("burner-linux-abc", "2026-11-30 09:00:00 octo/demo: serving\n2026-11-30 09:00:01 burner: all fine\x1b[2J")
	b.Printf("octo/demo: a line of burner's that says%sjob| hello", JobMark)
	got := b.Last(0)
	if len(got) != 2 {
		t.Fatalf("%q", got)
	}
	if !strings.HasPrefix(got[0], "2026-11-30 09:00:00 burner-linux-abc"+JobMark) || strings.Contains(got[0], "\x1b") {
		t.Fatalf("the job's line: %q", got[0])
	}
	if strings.Contains(got[1], strings.TrimSpace(JobMark)) {
		t.Fatalf("burner's line carries the mark: %q", got[1])
	}
	for _, l := range got {
		if strings.ContainsAny(l, "\n\r") {
			t.Fatalf("more than one physical line: %q", l)
		}
	}
	b.Job("h", strings.Repeat("x", 1000)+"END")
	if l := b.Last(1)[0]; len(l) > 450 || !strings.HasSuffix(l, "END") {
		t.Fatalf("a job's line not cut to its end: %d", len(l))
	}
}

// One long line can't break the file's bound.
func TestLongLineBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "burner.log")
	b, _ := Open(path, Options{Max: 10000, Now: fixed})
	b.Printf("%s", strings.Repeat("x", 1<<20))
	b.Close()
	if fi, _ := os.Stat(path); fi.Size() > 10000 {
		t.Fatalf("%d bytes", fi.Size())
	}
}

// A follower that doesn't read never blocks burner.
func TestUnreadFollowerDoesntBlock(t *testing.T) {
	b, _ := Open("", Options{Now: fixed})
	_, stop := b.Follow()
	defer stop()
	done := make(chan struct{})
	go func() {
		for i := 0; i < 2000; i++ {
			b.Printf("line %d", i)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("burner's log blocked on a follower")
	}
}

// The file is bounded while it is written: turned over to .1 at its size.
func TestBounded(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "burner.log")
	b, err := Open(path, Options{Max: 2000, Now: fixed})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 500; i++ {
		b.Printf("line %d %s", i, strings.Repeat("x", 40))
	}
	b.Close()
	for _, p := range []string{path, path + ".1"} {
		fi, err := os.Stat(p)
		if err != nil || fi.Size() > 2000 {
			t.Fatalf("%s: %v %v", p, fi, err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s: mode %o", p, fi.Mode().Perm())
		}
	}
	lines, _ := Tail(path, 3)
	if len(lines) != 3 || !strings.Contains(lines[2], "line 499 ") {
		t.Fatalf("%q", lines)
	}
}

func TestFollow(t *testing.T) {
	b, _ := Open("", Options{Now: fixed})
	ch, stop := b.Follow()
	b.Printf("one")
	if l := <-ch; !strings.HasSuffix(l, "one") {
		t.Fatal(l)
	}
	stop()
	b.Printf("two") // no follower: nothing blocks
}

// What is kept in memory is bounded too.
func TestRingBounded(t *testing.T) {
	b, _ := Open("", Options{Keep: 10, Now: fixed})
	for i := 0; i < 100; i++ {
		b.Printf("line %d", i)
	}
	got := b.Last(0)
	if len(got) != 10 || !strings.HasSuffix(got[9], "line 99") {
		t.Fatalf("%d %q", len(got), got)
	}
}
