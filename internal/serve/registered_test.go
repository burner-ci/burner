package serve

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/burner-ci/burner/internal/config"
	"github.com/burner-ci/burner/internal/forge"
	"github.com/burner-ci/burner/internal/forge/github"
	"github.com/burner-ci/burner/internal/fsys"
)

// fakeRemover is GitHub's scale sets by name; notGone names those GitHub
// still lists after a delete.
type fakeRemover struct {
	sets    map[string]bool // "owner/name queue"
	notGone map[string]bool
	asked   []string
	ids     map[int64]string // the repository's name now, by ID; absent: no such repository
}

func (f *fakeRemover) RepoByID(_ context.Context, id int64) (forge.Repo, error) {
	name, ok := f.ids[id]
	if !ok {
		return forge.Repo{}, fmt.Errorf("repository %d: %w", id, forge.ErrNoRepo)
	}
	return forge.ParseRepo(name)
}

func (f *fakeRemover) RemoveQueue(_ context.Context, r forge.Repo, name string) (bool, error) {
	k := r.String() + " " + name
	f.asked = append(f.asked, k)
	if !f.sets[k] {
		return false, nil
	}
	if f.notGone[k] {
		return true, fmt.Errorf("%w: GitHub still lists it", github.ErrNotConfirmed)
	}
	delete(f.sets, k)
	return true, nil
}

func writeServed(t *testing.T, dir string, repos ...config.Repo) {
	t.Helper()
	err := config.UpdateServed(fsys.OS{}, dir, func(s *config.Served) error {
		s.Repos = repos
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A scale set of a repository no longer in the config is removed when burner
// starts, and the list then names what is served now.
func TestStartRemovesWhatIsNoLongerServed(t *testing.T) {
	state := t.TempDir()
	SaveRegistered(state, []Registration{{Repo: "octo/old", Queue: "burner-linux-m"}, {Repo: "octo/demo", Queue: "burner-linux-m"}})
	f := &fakeRemover{sets: map[string]bool{"octo/old burner-linux-m": true, "octo/demo burner-linux-m": true}}
	var log strings.Builder
	cur := []Registration{{Repo: "octo/demo", Queue: "burner-linux-m"}}
	if err := settleRegistered(context.Background(), f, state, cur, printer{&log}); err != nil {
		t.Fatal(err)
	}
	if f.sets["octo/old burner-linux-m"] || !f.sets["octo/demo burner-linux-m"] {
		t.Fatal(f.sets)
	}
	if !strings.Contains(log.String(), "Removed from GitHub: the scale set burner-linux-m of octo/old; GitHub no longer lists it.") {
		t.Fatal(log.String())
	}
	got, _ := LoadRegistered(state)
	if len(got) != 1 || got[0] != cur[0] {
		t.Fatal(got)
	}
	// One GitHub still lists stays on the list, to be asked again.
	SaveRegistered(state, []Registration{{Repo: "octo/old", Queue: "burner-linux-m"}})
	f.sets["octo/old burner-linux-m"] = true
	f.notGone = map[string]bool{"octo/old burner-linux-m": true}
	settleRegistered(context.Background(), f, state, cur, printer{&log})
	if got, _ := LoadRegistered(state); len(got) != 2 {
		t.Fatal(got)
	}
}

type printer struct{ b *strings.Builder }

func (p printer) Printf(f string, a ...any) { fmt.Fprintf(p.b, f+"\n", a...) }

// Forget takes off this machine's scale sets of the repositories served and
// of the list, each environment's, and says whether GitHub confirmed each.
func TestForget(t *testing.T) {
	cfg, state := t.TempDir(), t.TempDir()
	if r, err := Forget(context.Background(), &fakeRemover{}, cfg, state, nil, "darwin", "arm64"); r != nil || err != nil {
		t.Fatal("burner never ran here:", r, err)
	}
	os.WriteFile(filepath.Join(state, "machine"), []byte("m\n"), 0o600)
	writeServed(t, cfg, config.Repo{Name: "octo/demo", ID: 1, Forge: "github", Envs: []string{"linux", "macos"}})
	SaveRegistered(state, []Registration{{Repo: "octo/gone", Queue: "burner-linux-m"}})
	f := &fakeRemover{sets: map[string]bool{"octo/demo burner-linux-m": true, "octo/demo burner-macos-m": true,
		"octo/gone burner-linux-m": true}, notGone: map[string]bool{"octo/demo burner-macos-m": true},
		ids: map[int64]string{1: "octo/demo"}}
	res, err := Forget(context.Background(), f, cfg, state, nil, "darwin", "arm64")
	if err != nil || len(res) != 3 {
		t.Fatal(res, err)
	}
	var words []string
	for _, u := range res {
		words = append(words, u.Words())
	}
	all := strings.Join(words, "\n")
	for _, w := range []string{
		"Removed from GitHub: the scale set burner-linux-m of octo/gone; GitHub no longer lists it.",
		"Removed from GitHub: the scale set burner-linux-m of octo/demo; GitHub no longer lists it.",
		"Deleted on GitHub, not confirmed: the scale set burner-macos-m of octo/demo",
	} {
		if !strings.Contains(all, w) {
			t.Fatalf("%q not in:\n%s", w, all)
		}
	}
	// The list keeps what isn't confirmed gone, that found from the config
	// too: burner down asks again even once the config no longer names it.
	if got, _ := LoadRegistered(state); len(got) != 1 || got[0].Queue != "burner-macos-m" {
		t.Fatal(got)
	}
	// Only one repository: the others' scale sets stay.
	f = &fakeRemover{sets: map[string]bool{"octo/demo burner-linux-m": true, "octo/other burner-linux-m": true},
		ids: map[int64]string{1: "octo/demo"}}
	SaveRegistered(state, []Registration{{Repo: "octo/other", Queue: "burner-linux-m"}, {Repo: "octo/demo", Queue: "burner-linux-m"}})
	only := config.Repo{Name: "octo/demo", ID: 1, Forge: "github", Envs: []string{"linux"}}
	if _, err := Forget(context.Background(), f, cfg, state, &only, "linux", "amd64"); err != nil {
		t.Fatal(err)
	}
	if f.sets["octo/demo burner-linux-m"] || !f.sets["octo/other burner-linux-m"] {
		t.Fatal(f.sets)
	}
	if got, _ := LoadRegistered(state); len(got) != 1 || got[0].Repo != "octo/other" {
		t.Fatal(got)
	}
}

func TestWordsOfAnError(t *testing.T) {
	u := Unregistered{Registration: Registration{Repo: "octo/demo", Queue: "q"}, Found: true, Err: errors.New("GitHub answers 502")}
	if w := u.Words(); !strings.HasPrefix(w, "Not removed from GitHub: the scale set q of octo/demo: GitHub answers 502.") {
		t.Fatal(w)
	}
}

// A repository renamed, and its old name given to another: the scale set is
// asked of the repository by its ID, under its new name, and the other
// repository's is left alone. One GitHub no longer has is gone with it.
func TestUnregisterByID(t *testing.T) {
	f := &fakeRemover{sets: map[string]bool{"octo/new burner-linux-m": true, "octo/demo burner-linux-m": true},
		ids: map[int64]string{1: "octo/new"}}
	res := Unregister(context.Background(), f, []Registration{
		{Repo: "octo/demo", RepoID: 1, Queue: "burner-linux-m"},
		{Repo: "octo/deleted", RepoID: 2, Queue: "burner-linux-m"},
	})
	if f.sets["octo/new burner-linux-m"] || !f.sets["octo/demo burner-linux-m"] {
		t.Fatal(f.sets)
	}
	if !res[0].Gone() || !res[0].Found || !res[1].Gone() || !res[1].NoRepo {
		t.Fatalf("%+v", res)
	}
	if w := res[1].Words(); !strings.Contains(w, "GitHub has no repository 2") {
		t.Fatal(w)
	}
}

// Nothing is deleted while a burner runs, or starts, here.
func TestForgetUnderARunningBurner(t *testing.T) {
	cfg, state := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(state, "machine"), []byte("m\n"), 0o600)
	writeServed(t, cfg, config.Repo{Name: "octo/demo", ID: 1, Forge: "github", Envs: []string{"linux"}})
	release, err := Lock(state)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	f := &fakeRemover{sets: map[string]bool{"octo/demo burner-linux-m": true}, ids: map[int64]string{1: "octo/demo"}}
	if _, err := Forget(context.Background(), f, cfg, state, nil, "linux", "amd64"); !errors.Is(err, ErrRunning) {
		t.Fatal(err)
	}
	if len(f.asked) != 0 {
		t.Fatal("asked GitHub under a running burner:", f.asked)
	}
}

// Two entries are the same scale set by the repository's ID when both have
// one, whatever its name; else by its name, in any case.
func TestSameRegistration(t *testing.T) {
	a := Registration{Repo: "octo/demo", RepoID: 1, Queue: "q"}
	for _, c := range []struct {
		b    Registration
		same bool
	}{
		{Registration{Repo: "octo/renamed", RepoID: 1, Queue: "q"}, true},
		{Registration{Repo: "octo/demo", RepoID: 2, Queue: "q"}, false},
		{Registration{Repo: "Octo/Demo", Queue: "q"}, true},
		{Registration{Repo: "octo/demo", RepoID: 1, Queue: "r"}, false},
	} {
		if a.same(c.b) != c.same {
			t.Errorf("%+v: %v", c.b, !c.same)
		}
	}
}

// An unreadable list doesn't stop burner starting: it is begun again.
func TestUnreadableListBegunAgain(t *testing.T) {
	state := t.TempDir()
	os.WriteFile(filepath.Join(state, registeredFile), []byte("{not json"), 0o600)
	var log strings.Builder
	cur := []Registration{{Repo: "octo/demo", RepoID: 1, Queue: "q"}}
	if err := settleRegistered(context.Background(), &fakeRemover{}, state, cur, printer{&log}); err != nil {
		t.Fatal(err)
	}
	if got, err := LoadRegistered(state); err != nil || len(got) != 1 || !strings.Contains(log.String(), "begun again") {
		t.Fatal(got, err, log.String())
	}
}

func TestWordsNotConfirmed(t *testing.T) {
	u := Unregistered{Registration: Registration{Repo: "octo/demo", Queue: "q"}, Found: true,
		Err: fmt.Errorf("%w: GitHub still lists it (as scale set 7)", github.ErrNotConfirmed)}
	if w := u.Words(); w != "Deleted on GitHub, not confirmed: the scale set q of octo/demo: GitHub still lists it (as scale set 7). burner down asks again." {
		t.Fatal(w)
	}
}
