package ledger

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/burner-ci/burner/internal/fsys"
)

// JournalFormat is the version of the journal this code writes.
const JournalFormat = 1

// Entry is the journal's line about one finished attempt.
type Entry struct {
	Attempt   string    `json:"attempt"`
	Forge     string    `json:"forge"`
	Repo      string    `json:"repo"`
	Queue     string    `json:"queue"`
	Label     string    `json:"label"`
	Pool      string    `json:"pool"`
	Backend   string    `json:"backend"`
	Template  string    `json:"template"`
	Began     time.Time `json:"began"`
	Listening time.Time `json:"listening,omitzero"`
	Running   time.Time `json:"running,omitzero"`
	Ended     time.Time `json:"ended"`
	Outcome   string    `json:"outcome,omitzero"`
	Told      bool      `json:"told,omitzero"` // the outcome is the forge's word
	Runner    string    `json:"runner,omitzero"`
	Tries     int       `json:"cleanup_tries,omitzero"`
}

func entryOf(a Attempt, now time.Time) Entry {
	return Entry{
		Attempt: a.ID, Forge: a.Forge, Repo: a.Repo, Queue: a.Queue, Label: a.Label,
		Pool: a.Pool, Backend: a.Backend, Template: a.Template,
		Began: a.Began, Listening: a.Listening, Running: a.Running, Ended: now,
		Outcome: a.Outcome, Told: a.Told, Runner: a.RunnerName, Tries: a.Tries,
	}
}

type journalHead struct {
	Journal int `json:"journal"`
}

// readJournal parses the journal. A line that doesn't parse (a torn last line
// after a crash) is skipped and counted: the journal is history, and losing a
// line of it doesn't lose track of anything that exists.
func (l *Ledger) readJournal() (entries []Entry, skipped int, raw []byte, err error) {
	raw, err = l.fs.ReadFile(l.path(journalName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil, nil
	}
	if err != nil {
		return nil, 0, nil, fmt.Errorf("journal: reading: %w", err)
	}
	lines := bytes.Split(raw, []byte("\n"))
	for i, line := range lines {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if i == 0 {
			var h journalHead
			if json.Unmarshal(line, &h) == nil && h.Journal > 0 {
				if h.Journal > JournalFormat {
					return nil, 0, nil, fmt.Errorf("journal: format %d, %w", h.Journal, ErrNewerFormat)
				}
				continue
			}
		}
		var e Entry
		if json.Unmarshal(line, &e) != nil || e.Attempt == "" {
			skipped++
			continue
		}
		entries = append(entries, e)
	}
	return entries, skipped, raw, nil
}

func journalBytes(entries []Entry) []byte {
	var buf bytes.Buffer
	h, _ := json.Marshal(journalHead{JournalFormat})
	buf.Write(h)
	buf.WriteByte('\n')
	for _, e := range entries {
		b, _ := json.Marshal(e)
		buf.Write(b)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

// appendJournal adds e unless a line for its attempt is there already. When the
// journal holds twice its bound it is rewritten with the newest lines only.
// Called under the ledger's lock.
func (l *Ledger) appendJournal(e Entry) error {
	entries, skipped, raw, err := l.readJournal()
	if err != nil {
		return err
	}
	path := l.path(journalName)
	for _, o := range entries {
		if o.Attempt == e.Attempt {
			// The line may be in the page cache only, from a crash between its
			// write and its sync. Make it durable before the ledger entry it
			// stands for is deleted.
			return syncFile(l.fs, path)
		}
	}
	// Damaged lines count toward the bound: a crash at every append would
	// otherwise grow the file without end.
	if len(raw) == 0 || len(entries)+skipped+1 > 2*l.jmax {
		keep := append(entries, e)
		if len(keep) > l.jmax {
			keep = keep[len(keep)-l.jmax:]
		}
		if err := fsys.WriteFileAtomic(l.fs, path, journalBytes(keep)); err != nil {
			return fmt.Errorf("journal: writing: %w", err)
		}
		return nil
	}
	line, _ := json.Marshal(e)
	line = append(line, '\n')
	if raw[len(raw)-1] != '\n' {
		line = append([]byte("\n"), line...) // after a torn line, start a new one
	}
	f, err := l.fs.Append(path)
	if err != nil {
		return fmt.Errorf("journal: opening: %w", err)
	}
	if _, err := f.Write(line); err != nil {
		f.Close()
		return fmt.Errorf("journal: writing: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("journal: syncing: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("journal: closing: %w", err)
	}
	return nil
}

// amendJournal gives the newest line of the named runner the forge's outcome,
// when its outcome isn't the forge's already: the forge's word can come after
// the attempt has left the ledger (a runner exits before GitHub says its job
// ended). Called under the ledger's lock.
func (l *Ledger) amendJournal(forge, repo, runner, outcome string) (bool, error) {
	entries, _, raw, err := l.readJournal()
	if err != nil || len(raw) == 0 {
		return false, err
	}
	for i := len(entries) - 1; i >= 0; i-- {
		e := &entries[i]
		if e.Forge != forge || e.Repo != repo || e.Runner != runner {
			continue
		}
		if e.Told {
			return false, nil
		}
		e.Outcome, e.Told = outcome, true
		// Rewritten whole (damaged lines go): the journal is bounded.
		if err := fsys.WriteFileAtomic(l.fs, l.path(journalName), journalBytes(entries)); err != nil {
			return false, fmt.Errorf("journal: writing: %w", err)
		}
		return true, nil
	}
	return false, nil
}

func syncFile(fs fsys.FS, path string) error {
	f, err := fs.Append(path)
	if err != nil {
		return fmt.Errorf("journal: opening: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("journal: syncing: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("journal: closing: %w", err)
	}
	return nil
}

// History returns the newest n finished attempts, oldest first, and how many
// damaged lines were skipped.
func (l *Ledger) History(n int) ([]Entry, int, error) {
	var entries []Entry
	var skipped int
	err := l.locked(func() error {
		var err error
		entries, skipped, _, err = l.readJournal()
		return err
	})
	if len(entries) > n {
		entries = entries[len(entries)-n:]
	}
	return entries, skipped, err
}
