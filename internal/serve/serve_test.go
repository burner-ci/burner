package serve

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/burner-ci/burner/internal/api"
	"github.com/burner-ci/burner/internal/config"
	"github.com/burner-ci/burner/internal/forge/github"
	"github.com/burner-ci/burner/internal/logbook"
)

// A second run while one is going is refused; once the first ends, the next
// takes the lock.
func TestSecondRunRefused(t *testing.T) {
	dir := t.TempDir()
	release, err := Lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Lock(dir); !errors.Is(err, ErrRunning) || !strings.Contains(err.Error(), "process") {
		t.Fatalf("a second run: %v", err)
	}
	release()
	again, err := Lock(dir)
	if err != nil {
		t.Fatalf("after the first ended: %v", err)
	}
	again()
}

// The machine's name is fixed once, and a name that isn't one is refused.
func TestMachineFixedOnce(t *testing.T) {
	dir := t.TempDir()
	m, err := Machine(dir)
	if err != nil || !machineRE.MatchString(m) {
		t.Fatal(m, err)
	}
	if m2, _ := Machine(dir); m2 != m {
		t.Fatalf("%q then %q", m, m2)
	}
	os.WriteFile(filepath.Join(dir, "machine"), []byte("Bad Name!\n"), 0o600)
	if _, err := Machine(dir); err == nil {
		t.Fatal("a bad name taken")
	}
}

func TestTargets(t *testing.T) {
	served := &config.Served{Repos: []config.Repo{
		{Name: "octo/demo", ID: 42, Forge: "github", Envs: []string{"linux", "macos"}, Public: true},
	}}
	var out bytes.Buffer
	ts := Targets(served, "m1", "arm64", &out)
	if len(ts) != 1 || ts[0].Queue != "burner-linux-m1" || ts[0].RepoID != 42 || !ts[0].Public ||
		strings.Join(ts[0].Labels, ",") != "burner-linux,self-hosted,Linux,ARM64" || ts[0].Pool != "containers" {
		t.Fatalf("%+v", ts)
	}
	if !strings.Contains(out.String(), "macos environment isn't built yet") {
		t.Fatal(out.String())
	}
}

// Run itself refuses while another run holds the lock, before anything else.
func TestRunRefusedWhileOneRuns(t *testing.T) {
	cfg, state := t.TempDir(), t.TempDir()
	release, err := Lock(state)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	err = Run(context.Background(), Options{ConfigDir: cfg, StateDir: state, Out: io.Discard})
	if !errors.Is(err, ErrRunning) {
		t.Fatalf("a second run: %v", err)
	}
}

// A stored machine name is kept, whatever the hostname says now, and a new
// one is written down.
func TestMachinePersisted(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "machine"), []byte("kept-name\n"), 0o600)
	if m, err := Machine(dir); err != nil || m != "kept-name" {
		t.Fatal(m, err)
	}
	fresh := t.TempDir()
	m, err := Machine(fresh)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(fresh, "machine"))
	if strings.TrimSpace(string(b)) != m {
		t.Fatalf("not written down: %q, file %q", m, b)
	}
	if !regexp.MustCompile(`-[0-9a-f]{4}$`).MatchString(m) {
		t.Fatalf("no random part: %q", m)
	}
}

// Settling goes to Docker and GitHub only; another backend or forge is
// refused, and its attempt stays owed.
func TestSettlersRoute(t *testing.T) {
	s := Settlers(fakeInstances{}, github.NewForge())
	if _, err := s.Instances("docker"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Runners("github"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Instances("vmpal"); err == nil {
		t.Error("another backend routed to Docker")
	}
	if _, err := s.Runners("gitlab"); err == nil {
		t.Error("another forge routed to GitHub")
	}
}

type fakeInstances struct{}

func (fakeInstances) Find(context.Context, string) (bool, error)    { return false, nil }
func (fakeInstances) Destroy(context.Context, string, string) error { return nil }

// A stop asked while burner starts: the engine isn't handed the API, and the
// stop is a stop as asked (burner ends with exit 0).
func TestStopWhileStarting(t *testing.T) {
	book, _ := logbook.Open("", logbook.Options{})
	cancelled := false
	f := &frontDesk{book: book, cancel: func() { cancelled = true }}
	if err := f.Stop(api.StopWait); err != nil || !cancelled || !f.stopAsked() {
		t.Fatal(err, cancelled)
	}
	if f.serving(&service{}) {
		t.Fatal("served after a stop")
	}
	g := &frontDesk{book: book, cancel: func() { t.Fatal("cancelled a burner that serves") }}
	if !g.serving(&service{}) || g.stopAsked() {
		t.Fatal("not served")
	}
}
