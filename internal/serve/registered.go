package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/burner-ci/burner/internal/config"
	"github.com/burner-ci/burner/internal/engine"
	"github.com/burner-ci/burner/internal/forge"
	"github.com/burner-ci/burner/internal/forge/github"
	"github.com/burner-ci/burner/internal/fsys"
)

// Registration is a scale set this machine made, or may have made, on GitHub.
type Registration struct {
	Repo   string `json:"repo"`    // its name when the scale set was made
	RepoID int64  `json:"repo_id"` // GitHub's number for it: what is asked before a delete
	Queue  string `json:"queue"`
}

func (r Registration) String() string { return fmt.Sprintf("the scale set %s of %s", r.Queue, r.Repo) }

func (r Registration) same(o Registration) bool {
	if r.Queue != o.Queue {
		return false
	}
	if r.RepoID > 0 && o.RepoID > 0 {
		return r.RepoID == o.RepoID
	}
	return strings.EqualFold(r.Repo, o.Repo)
}

// registeredFile, in the state folder, lists the scale sets burner made here
// and hasn't removed: written before the engine makes them, so a scale set of
// a repository no longer served is removed when burner next starts, or by
// burner down, even when the config no longer names it.
const registeredFile = "registered.json"

// LoadRegistered reads the list; no file is an empty list.
func LoadRegistered(stateDir string) ([]Registration, error) {
	b, err := os.ReadFile(filepath.Join(stateDir, registeredFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var regs []Registration
	if err := json.Unmarshal(b, &regs); err != nil {
		return nil, fmt.Errorf("%s: %w", registeredFile, err)
	}
	return regs, nil
}

// SaveRegistered writes the list, each scale set once.
func SaveRegistered(stateDir string, regs []Registration) error {
	b, err := json.MarshalIndent(append([]Registration{}, Merge(regs)...), "", "  ")
	if err != nil {
		return err
	}
	return fsys.WriteFileAtomic(fsys.OS{}, filepath.Join(stateDir, registeredFile), append(b, '\n'))
}

// Merge is the lists' scale sets, each once, in order.
func Merge(lists ...[]Registration) []Registration {
	var out []Registration
	for _, l := range lists {
		for _, r := range l {
			if !slices.ContainsFunc(out, r.same) {
				out = append(out, r)
			}
		}
	}
	return out
}

// Without is regs less those in drop.
func Without(regs, drop []Registration) []Registration {
	return slices.DeleteFunc(slices.Clone(regs), func(r Registration) bool { return slices.ContainsFunc(drop, r.same) })
}

// RegistrationsOf names the targets' scale sets.
func RegistrationsOf(targets []engine.Target) []Registration {
	var out []Registration
	for _, t := range targets {
		out = append(out, Registration{Repo: t.Repo.String(), RepoID: t.RepoID, Queue: t.Queue})
	}
	return Merge(out)
}

// Registered names this machine's scale sets for the repositories of served,
// whatever this machine can serve now: the scale sets burner would make.
func Registered(served *config.Served, machine, goos, goarch string) []Registration {
	// Every environment, as if each VM's network had been agreed to: a scale
	// set made then and agreed to no longer is this machine's too.
	all := &config.Served{}
	for _, r := range served.Repos {
		r.LocalNetwork = true
		all.Repos = append(all.Repos, r)
	}
	return RegistrationsOf(Targets(all, machine, goos, goarch, nopWriter{}))
}

type nopWriter struct{}

func (nopWriter) Write(p []byte) (int, error) { return len(p), nil }

// QueueRemover removes a scale set by its name, and says whether it was
// there; and finds a repository by its ID (github.Forge).
type QueueRemover interface {
	RemoveQueue(ctx context.Context, r forge.Repo, name string) (found bool, err error)
	RepoByID(ctx context.Context, id int64) (forge.Repo, error)
}

// Unregistered is what removing one scale set came to: gone (and confirmed
// by GitHub) when Err is nil.
type Unregistered struct {
	Registration
	Found  bool
	NoRepo bool // GitHub has no repository of that ID now
	Err    error
}

// Gone is a scale set GitHub no longer lists, removed now or before.
func (u Unregistered) Gone() bool { return u.Err == nil }

// Words say what came of it, for down, remove and the log.
func (u Unregistered) Words() string {
	switch {
	case u.Err == nil && u.Found:
		return fmt.Sprintf("Removed from GitHub: %s; GitHub no longer lists it.", u.Registration)
	case u.Err == nil && u.NoRepo:
		return fmt.Sprintf("Not on GitHub: %s: GitHub has no repository %d for burner's sign-in now (deleted, or out of its reach), and the scale sets went with it or can't be reached.", u.Registration, u.RepoID)
	case u.Err == nil:
		return fmt.Sprintf("Not on GitHub: %s (removed before, or never made).", u.Registration)
	case errors.Is(u.Err, github.ErrNotConfirmed):
		why := strings.TrimPrefix(u.Err.Error(), github.ErrNotConfirmed.Error()+": ")
		return fmt.Sprintf("Deleted on GitHub, not confirmed: %s: %s. burner down asks again.", u.Registration, why)
	default:
		return fmt.Sprintf("Not removed from GitHub: %s: %v. burner down tries again; it takes no job meanwhile.", u.Registration, u.Err)
	}
}

// Unregister removes each scale set, and says what came of each.
func Unregister(ctx context.Context, f QueueRemover, regs []Registration) []Unregistered {
	var out []Unregistered
	for _, r := range regs {
		repo, err := forge.ParseRepo(r.Repo)
		if err != nil {
			out = append(out, Unregistered{Registration: r, Err: err})
			continue
		}
		// By its ID: the name the scale set was made under may be another
		// repository's now, and the repository may have another name.
		if r.RepoID > 0 {
			repo, err = f.RepoByID(ctx, r.RepoID)
			if errors.Is(err, forge.ErrNoRepo) {
				out = append(out, Unregistered{Registration: r, NoRepo: true})
				continue
			} else if err != nil {
				out = append(out, Unregistered{Registration: r, Err: err})
				continue
			}
		}
		found, err := f.RemoveQueue(ctx, repo, r.Queue)
		out = append(out, Unregistered{Registration: r, Found: found, Err: err})
	}
	return out
}

// Forget removes this machine's scale sets for the repositories of served
// (all of them when only is nil, else only's), and those the list in the
// state folder holds, and keeps in the list what isn't confirmed gone. With
// no machine name yet, burner never ran here: nothing was made. It holds the
// state folder's run lock throughout: a burner running or starting here
// makes it refuse (ErrRunning), so nothing is deleted under one, and none
// starts meanwhile.
func Forget(ctx context.Context, f QueueRemover, configDir, stateDir string, only *config.Repo, goos, goarch string) ([]Unregistered, error) {
	b, err := os.ReadFile(filepath.Join(stateDir, "machine"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	release, err := Lock(stateDir)
	if err != nil {
		return nil, err
	}
	defer release()
	machine := strings.TrimSpace(string(b))
	served := &config.Served{}
	if only != nil {
		served.Repos = []config.Repo{*only}
	} else if served, err = config.LoadServed(fsys.OS{}, configDir); err != nil {
		return nil, err
	}
	listed, lerr := LoadRegistered(stateDir)
	if lerr != nil {
		lerr = fmt.Errorf("%v: begun again; a scale set only it named may stay on GitHub, idle", lerr)
		listed = nil
	}
	regs := listed
	if only != nil {
		regs = slices.DeleteFunc(slices.Clone(listed), func(r Registration) bool {
			if r.RepoID > 0 && only.ID > 0 {
				return r.RepoID != only.ID
			}
			return !strings.EqualFold(r.Repo, only.Name)
		})
	}
	regs = Merge(regs, Registered(served, machine, goos, goarch))
	results := Unregister(ctx, f, regs)
	var gone []Registration
	for _, u := range results {
		if u.Gone() {
			gone = append(gone, u.Registration)
		}
	}
	// What wasn't confirmed gone is listed, those found from the config too:
	// the config may no longer name them when burner down asks again.
	keep := Without(Merge(listed, regs), gone)
	if len(listed) > 0 || len(keep) > 0 || lerr != nil {
		if err := SaveRegistered(stateDir, keep); err != nil {
			return results, errors.Join(lerr, err)
		}
	}
	return results, lerr
}

// settleRegistered removes the listed scale sets that cur doesn't name, and
// lists cur with those not confirmed gone.
func settleRegistered(ctx context.Context, f QueueRemover, stateDir string, cur []Registration, log interface{ Printf(string, ...any) }) error {
	prev, err := LoadRegistered(stateDir)
	if err != nil {
		// Not a reason not to start: the list is begun again, and what it
		// named may stay on GitHub, idle.
		log.Printf("%v: begun again; a scale set it named may stay on GitHub, idle", err)
		prev = nil
	}
	keep := cur
	for _, u := range Unregister(ctx, f, Without(prev, cur)) {
		log.Printf("%s", u.Words())
		if !u.Gone() {
			keep = append(keep, u.Registration)
		}
	}
	return SaveRegistered(stateDir, keep)
}
