package ledger

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"burner/internal/fsys"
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
	Tries     int       `json:"cleanup_tries,omitzero"`
}

func entryOf(a Attempt, now time.Time) Entry {
	return Entry{
		Attempt: a.ID, Forge: a.Forge, Repo: a.Repo, Queue: a.Queue, Label: a.Label,
		Pool: a.Pool, Backend: a.Backend, Template: a.Template,
		Began: a.Began, Listening: a.Listening, Running: a.Running, Ended: now,
		Outcome: a.Outcome, Tries: a.Tries,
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
	entries, _, raw, err := l.readJournal()
	if err != nil {
		return err
	}
	for _, o := range entries {
		if o.Attempt == e.Attempt {
			return nil
		}
	}
	path := l.path(journalName)
	if len(raw) == 0 || len(entries)+1 > 2*l.jmax {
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
