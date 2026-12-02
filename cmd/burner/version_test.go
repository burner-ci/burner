package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDescribe(t *testing.T) {
	for _, c := range []struct{ v, c, d, want string }{
		{"0.1.0", "abc1234", "2026-12-01T18:00:00Z", "0.1.0 (commit abc1234, built 2026-12-01 18:00 UTC)"},
		{"0.1.0", "abc1234", "", "0.1.0 (commit abc1234)"},
		{"dev", "", "", "dev"},
	} {
		if got := describe(c.v, c.c, c.d, "built"); got != c.want {
			t.Errorf("%q, want %q", got, c.want)
		}
	}
}

// Under Homebrew, the service names brew's link, which survives an upgrade.
func TestBrewLink(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	bin := filepath.Join(dir, "Caskroom", "burner", "0.1.0", "burner")
	os.MkdirAll(filepath.Dir(bin), 0o755)
	os.WriteFile(bin, []byte("x"), 0o755)
	if got := brewLink(bin); got != bin {
		t.Fatal("no link yet:", got)
	}
	os.MkdirAll(filepath.Join(dir, "bin"), 0o755)
	os.Symlink(bin, filepath.Join(dir, "bin", "burner"))
	if got := brewLink(bin); got != filepath.Join(dir, "bin", "burner") {
		t.Fatal(got)
	}
	// A link to another version isn't this binary's.
	other := filepath.Join(dir, "Caskroom", "burner", "0.2.0", "burner")
	os.MkdirAll(filepath.Dir(other), 0o755)
	os.WriteFile(other, []byte("y"), 0o755)
	if got := brewLink(other); got != other {
		t.Fatal(got)
	}
	if got := brewLink("/home/you/.local/bin/burner"); got != "/home/you/.local/bin/burner" {
		t.Fatal(got)
	}
}

func TestPseudoVersion(t *testing.T) {
	for v, pseudo := range map[string]bool{"v0.0.0-20261202000504-568e37e87ed8": true, "v0.1.1-0.20261202000504-568e37e87ed8": true,
		"v0.0.0-20261202000504-568e37e87ed8+dirty": true, "v0.1.0": false, "v0.1.0-rc.1": false} {
		if pseudoRE.MatchString(v) != pseudo {
			t.Errorf("%s: %v", v, !pseudo)
		}
	}
}
