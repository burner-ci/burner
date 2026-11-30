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
