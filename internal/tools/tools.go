// Package tools finds the programs burner runs (docker, gh) where they are
// installed, without a login shell's PATH: a service doesn't have one.
package tools

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
)

// Dirs are where a program is looked for after the PATH, in order.
func Dirs(home string) []string {
	return []string{"/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin",
		filepath.Join(home, ".docker", "bin"), "/Applications/Docker.app/Contents/Resources/bin",
		filepath.Join(home, ".local", "bin"), "/snap/bin"}
}

// ErrNotFound is a program found nowhere.
var ErrNotFound = errors.New("not found on the PATH or where it is usually installed")

// Find is the absolute path of a program: from the PATH, or else from Dirs.
func Find(name string) (string, error) {
	if p, err := exec.LookPath(name); err == nil {
		if abs, err := filepath.Abs(p); err == nil {
			return abs, nil
		}
	}
	home, _ := os.UserHomeDir()
	for _, d := range Dirs(home) {
		p := filepath.Join(d, name)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", ErrNotFound
}
