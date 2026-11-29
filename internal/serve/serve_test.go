package serve

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/burner-ci/burner/internal/config"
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
