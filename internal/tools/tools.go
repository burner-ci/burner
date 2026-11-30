// Package tools finds the programs burner runs (docker, gh) where they are
// installed, without a login shell's PATH: a service doesn't have one.
package tools

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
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

// Found is a program and where it was found.
type Found struct {
	Name, Path string
	Err        error
}

// ExtendPath finds each program and adds the folder it was found in to this
// process's PATH, after what is there, so the programs they run in turn (the
// docker command's credential helper, beside it) are found too. A service
// (launchd's PATH is /usr/bin:/bin:/usr/sbin:/sbin) needs it. It says where
// each was found.
func ExtendPath(names ...string) []Found {
	var out []Found
	path := filepath.SplitList(os.Getenv("PATH"))
	for _, n := range names {
		p, err := Find(n)
		out = append(out, Found{Name: n, Path: p, Err: err})
		if err != nil {
			continue
		}
		for _, d := range []string{filepath.Dir(p), resolvedDir(p)} {
			if d != "" && !slices.Contains(path, d) {
				path = append(path, d)
			}
		}
	}
	os.Setenv("PATH", strings.Join(path, string(os.PathListSeparator)))
	return out
}

// resolvedDir is the folder a link points into (Docker Desktop's
// /usr/local/bin/docker is a link into Docker.app, where its helpers are).
func resolvedDir(p string) string {
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		return ""
	}
	return filepath.Dir(r)
}
