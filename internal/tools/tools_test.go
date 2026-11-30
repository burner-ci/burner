package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Under launchd's PATH, a program installed elsewhere is found, and its
// folder, and the one its link points into, join the PATH.
func TestExtendPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	real := filepath.Join(home, "app", "bin")
	os.MkdirAll(real, 0o755)
	os.WriteFile(filepath.Join(real, "burner-test-tool"), []byte("#!/bin/sh\n"), 0o755)
	link := filepath.Join(home, ".local", "bin")
	os.MkdirAll(link, 0o755)
	os.Symlink(filepath.Join(real, "burner-test-tool"), filepath.Join(link, "burner-test-tool"))
	t.Setenv("PATH", "/usr/bin:/bin:/usr/sbin:/sbin")
	got := ExtendPath("burner-test-tool", "burner-no-such-tool")
	if got[0].Err != nil || got[0].Path != filepath.Join(link, "burner-test-tool") || got[1].Err == nil {
		t.Fatalf("%+v", got)
	}
	p := os.Getenv("PATH")
	if !strings.HasPrefix(p, "/usr/bin:/bin:/usr/sbin:/sbin:") || !strings.Contains(p, link) || !strings.Contains(p, real) {
		t.Fatal(p)
	}
	ExtendPath("burner-test-tool")
	if os.Getenv("PATH") != p {
		t.Fatal("added twice")
	}
}
