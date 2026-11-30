// Package logbook is burner's log: lines written to a file bounded while it is
// written (section 6: the prototype trimmed its log only at start), the last
// of them kept in memory for `burner logs`, and followers told of each new one.
//
// A line a job wrote reaches it only through Job, which marks it: what a job
// prints is in part the job's (section 9), and can't pass for burner's.
package logbook

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// JobMark starts the part of a line that a job wrote. burner's own lines never
// have it: Printf takes it out of what it is given.
const JobMark = " job| "

// Book is the log.
type Book struct {
	mu     sync.Mutex
	path   string
	f      *os.File
	size   int64
	max    int64
	ring   []string
	keep   int
	echo   io.Writer
	follow map[chan string]bool
	now    func() time.Time
}

// Options: zero values take the defaults.
type Options struct {
	Max  int64     // bytes before the file is turned over to <path>.1 (1 MiB)
	Keep int       // lines kept in memory (2,000)
	Echo io.Writer // where each line goes as well (the terminal of burner run)
	Now  func() time.Time
}

// Open opens the log at path, appending. An empty path keeps it in memory only.
func Open(path string, o Options) (*Book, error) {
	if o.Max == 0 {
		o.Max = 1 << 20
	}
	if o.Keep == 0 {
		o.Keep = 2000
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	b := &Book{path: path, max: o.Max, keep: o.Keep, echo: o.Echo, follow: map[chan string]bool{}, now: o.Now}
	if path != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
		if err != nil {
			return nil, err
		}
		fi, _ := f.Stat()
		b.f, b.size = f, fi.Size()
	}
	return b, nil
}

// Close closes the file and ends the followers.
func (b *Book) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch := range b.follow {
		close(ch)
		delete(b.follow, ch)
	}
	if b.f != nil {
		return b.f.Close()
	}
	return nil
}

// clean keeps printable characters only, on one line.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			return ' '
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0):
			return -1
		}
		return r
	}, s)
}

// maxLine bounds one of burner's lines: the file's bound holds whatever is
// logged.
const maxLine = 4096

// Printf writes one of burner's lines.
func (b *Book) Printf(format string, args ...any) {
	line := clean(fmt.Sprintf(format, args...))
	if len(line) > maxLine {
		line = line[:maxLine] + " …"
	}
	line = strings.ReplaceAll(line, strings.TrimSpace(JobMark), "job |") // never burner's
	b.add(b.now().Format("2006-01-02 15:04:05") + " " + line)
}

// Job writes a line a job wrote, for one attempt, marked as the job's and cut
// to its last 400 characters.
func (b *Book) Job(handle, text string) {
	text = clean(text)
	if len(text) > 400 {
		text = text[len(text)-400:]
	}
	b.add(b.now().Format("2006-01-02 15:04:05") + " " + handle + JobMark + text)
}

// Write takes whatever is written to it as burner's lines.
func (b *Book) Write(p []byte) (int, error) {
	for _, l := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		if l != "" {
			b.Printf("%s", l)
		}
	}
	return len(p), nil
}

func (b *Book) add(line string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.f != nil {
		if b.size+int64(len(line))+1 > b.max {
			b.turnOver()
		}
		if b.f != nil {
			n, _ := b.f.WriteString(line + "\n")
			b.size += int64(n)
		}
	}
	if b.echo != nil {
		fmt.Fprintln(b.echo, line)
	}
	b.ring = append(b.ring, line)
	if len(b.ring) > b.keep {
		b.ring = b.ring[len(b.ring)-b.keep:]
	}
	for ch := range b.follow {
		select {
		case ch <- line:
		default: // a follower that doesn't keep up loses lines, not burner
		}
	}
}

// turnOver moves the file to <path>.1 and starts a new one; b is locked.
func (b *Book) turnOver() {
	b.f.Close()
	os.Rename(b.path, b.path+".1")
	f, err := os.OpenFile(b.path, os.O_WRONLY|os.O_APPEND|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		b.f = nil
		return
	}
	b.f, b.size = f, 0
}

// Last returns the last n lines kept in memory.
func (b *Book) Last(n int) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n <= 0 || n > len(b.ring) {
		n = len(b.ring)
	}
	return append([]string(nil), b.ring[len(b.ring)-n:]...)
}

// Follow returns a channel of the lines to come, and what ends it.
func (b *Book) Follow() (<-chan string, func()) {
	ch := make(chan string, 256)
	b.mu.Lock()
	b.follow[ch] = true
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.follow[ch] {
			delete(b.follow, ch)
			close(ch)
		}
	}
}

// Tail reads the last n lines of the log file at path, with its turned-over
// one before it, for `burner logs` when no burner runs.
func Tail(path string, n int) ([]string, error) {
	var lines []string
	for _, p := range []string{path + ".1", path} {
		b, err := os.ReadFile(p)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		for _, l := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
			if l != "" {
				lines = append(lines, l)
			}
		}
	}
	if n > 0 && len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines, nil
}
