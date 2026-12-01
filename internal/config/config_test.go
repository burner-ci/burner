package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/burner-ci/burner/internal/forge"
	"github.com/burner-ci/burner/internal/fsys"
)

func tmp(t *testing.T) string { return filepath.Join(t.TempDir(), "burner") }

func write(t *testing.T, dir, name, content string) string {
	t.Helper()
	os.MkdirAll(dir, 0o700)
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestMissingIsEmpty(t *testing.T) {
	dir := tmp(t)
	s, err := LoadSettings(fsys.OS{}, dir)
	if err != nil || s.Pools.Size(EnvLinux) != DefaultContainers || s.Pools.Size(EnvMacOS) != DefaultMacOSVMs ||
		s.Pools.Size(EnvLinuxVM) != DefaultLinuxVMs {
		t.Fatalf("%+v %v", s, err)
	}
	r, err := LoadServed(fsys.OS{}, dir)
	if err != nil || len(r.Repos) != 0 {
		t.Fatalf("%+v %v", r, err)
	}
}

// config.toml as a person writes it, comments included: read, never written.
func TestSettingsHandWritten(t *testing.T) {
	dir := tmp(t)
	content := "# my settings\nformat = 1\n\n[pools]\ncontainers = 4 # a big machine\nmacos = 0\n"
	p := write(t, dir, SettingsFile, content)
	s, err := LoadSettings(fsys.OS{}, dir)
	if err != nil || s.Pools.Size(EnvLinux) != 4 || s.Pools.Size(EnvMacOS) != 0 || s.Pools.Size(EnvLinuxVM) != 1 {
		t.Fatalf("%+v %v", s, err)
	}
	// adds and removes don't touch it
	UpdateServed(fsys.OS{}, dir, func(s *Served) error {
		s.Repos = append(s.Repos, Repo{Name: "octo/demo", ID: 1, Forge: "github", Envs: []string{"linux"}})
		return nil
	})
	if after, _ := os.ReadFile(p); string(after) != content {
		t.Fatal("config.toml was written")
	}
}

func TestServedRoundTrip(t *testing.T) {
	dir := tmp(t)
	err := UpdateServed(fsys.OS{}, dir, func(s *Served) error {
		s.Repos = append(s.Repos, Repo{Name: "octo/demo", ID: 10, Forge: "github", Envs: []string{"linux", "macos"}, Public: true},
			Repo{Name: "octo/other", ID: 11, Forge: "github", Envs: []string{"linux"}})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := LoadServed(fsys.OS{}, dir)
	if err != nil || len(s.Repos) != 2 || !s.Repos[0].Public || s.Repos[1].ID != 11 {
		t.Fatalf("%+v %v", s, err)
	}
	if i := s.FindName("github", forge.Repo{Owner: "OCTO", Name: "Other"}); i != 1 {
		t.Fatalf("by name in any case: %d", i)
	}
	if i := s.FindID("github", 10); i != 0 {
		t.Fatalf("by ID: %d", i)
	}
	fi, _ := os.Stat(filepath.Join(dir, ReposFile))
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
}

// Errors name the file and the line.
func TestUnusable(t *testing.T) {
	settings := map[string]struct {
		content string
		line    int
	}{
		"not toml":      {"format = 1\n[pools\n", 2},
		"no format":     {"[pools]\ncontainers = 1\n", 0},
		"newer":         {"format = 2\n", 1},
		"unknown key":   {"format = 1\ncolour = \"blue\"\n", 2},
		"unknown pool":  {"format = 1\n[pools]\ncontainers = 1\ngpus = 2\n", 4},
		"wrong case":    {"Format = 1\n", 1},
		"case in table": {"format = 1\n[Pools]\ncontainers = 1\n", 2},
		"three macs":    {"format = 1\n# comment\n[pools]\nmacos = 3\n", 4},
		"negative":      {"format = 1\n[pools]\ncontainers = -1\n", 3},
		"float":         {"format = 1\n[pools]\ncontainers = 1.5\n", 0},
	}
	for name, c := range settings {
		dir := tmp(t)
		p := write(t, dir, SettingsFile, c.content)
		_, err := LoadSettings(fsys.OS{}, dir)
		var ue *UnreadableError
		if !errors.As(err, &ue) || ue.Path != p || (c.line > 0 && ue.Line != c.line) {
			t.Errorf("settings %s: %v", name, err)
			continue
		}
		if c.line > 0 && !strings.Contains(err.Error(), fmt.Sprintf("%s, line %d", p, c.line)) {
			t.Errorf("settings %s: message without file and line: %v", name, err)
		}
		if name == "newer" && !errors.Is(err, ErrNewerFormat) {
			t.Errorf("newer: %v", err)
		}
	}
	repos := map[string]struct {
		content string
		line    int
	}{
		"bad name":    {"format = 1\n[[repo]]\nname = \"octo\"\nid = 1\nenvs = [\"linux\"]\n", 2},
		"no id":       {"format = 1\n[[repo]]\nname = \"octo/demo\"\nenvs = [\"linux\"]\n", 2},
		"same id":     {"format = 1\n[[repo]]\nname = \"octo/a\"\nid = 1\nenvs = [\"linux\"]\n[[repo]]\nname = \"octo/b\"\nid = 1\nenvs = [\"linux\"]\n", 6},
		"same name":   {"format = 1\n[[repo]]\nname = \"octo/a\"\nid = 1\nenvs = [\"linux\"]\n[[repo]]\nname = \"Octo/A\"\nid = 2\nenvs = [\"linux\"]\n", 6},
		"bad env":     {"format = 1\n[[repo]]\nname = \"octo/demo\"\nid = 1\nenvs = [\"windows\"]\n", 2},
		"no env":      {"format = 1\n[[repo]]\nname = \"octo/demo\"\nid = 1\nenvs = []\n", 2},
		"other forge": {"format = 1\n[[repo]]\nname = \"octo/demo\"\nid = 1\nforge = \"gitlab\"\nenvs = [\"linux\"]\n", 2},
		"unknown key": {"format = 1\n[[repo]]\nname = \"octo/demo\"\nid = 1\nenvs = [\"linux\"]\nlabel = \"x\"\n", 6},
		"key case":    {"format = 1\n[[repo]]\nName = \"octo/demo\"\nid = 1\nenvs = [\"linux\"]\n", 3},
		"table case":  {"format = 1\n[[Repo]]\nname = \"octo/demo\"\nid = 1\nenvs = [\"linux\"]\n", 2},
	}
	for name, c := range repos {
		dir := tmp(t)
		p := write(t, dir, ReposFile, c.content)
		_, err := LoadServed(fsys.OS{}, dir)
		var ue *UnreadableError
		if !errors.As(err, &ue) || ue.Path != p || ue.Line != c.line {
			t.Errorf("repos %s: %v (line %d)", name, err, lineOf(ue))
			continue
		}
		called := false
		err = UpdateServed(fsys.OS{}, dir, func(s *Served) error { called = true; s.Repos = nil; return nil })
		if !errors.As(err, &ue) || called {
			t.Errorf("repos %s: update over an unusable file: %v, fn called %v", name, err, called)
		}
		if after, _ := os.ReadFile(p); string(after) != c.content {
			t.Errorf("repos %s: written over", name)
		}
	}
}

func lineOf(e *UnreadableError) int {
	if e == nil {
		return -1
	}
	return e.Line
}

func TestUpdateRefusesInvalid(t *testing.T) {
	dir := tmp(t)
	err := UpdateServed(fsys.OS{}, dir, func(s *Served) error {
		s.Repos = append(s.Repos, Repo{Name: "octo/demo", ID: 1, Forge: "github"})
		return nil
	})
	if err == nil {
		t.Fatal("wrote a repo with no environment")
	}
	if _, err := os.Stat(filepath.Join(dir, ReposFile)); err == nil {
		t.Fatal("a file was written")
	}
}

// repos.toml as a symbolic link (a dotfiles setup) stays one, and its target
// gets the content.
func TestServedSymlink(t *testing.T) {
	dir := tmp(t)
	os.MkdirAll(dir, 0o700)
	target := filepath.Join(t.TempDir(), "dotfiles-repos.toml")
	os.WriteFile(target, []byte("format = 1\n"), 0o600)
	link := filepath.Join(dir, ReposFile)
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	err := UpdateServed(fsys.OS{}, dir, func(s *Served) error {
		s.Repos = append(s.Repos, Repo{Name: "octo/demo", ID: 1, Forge: "github", Envs: []string{"linux"}})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("the link was replaced by a file")
	}
	if data, _ := os.ReadFile(target); !strings.Contains(string(data), "octo/demo") {
		t.Fatalf("target:\n%s", data)
	}
}

// Several adds at once, as from separate shells: none is lost.
func TestConcurrentUpdates(t *testing.T) {
	dir := tmp(t)
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := UpdateServed(fsys.OS{}, dir, func(s *Served) error {
				s.Repos = append(s.Repos, Repo{Name: fmt.Sprintf("octo/r%d", i), ID: int64(100 + i), Forge: "github", Envs: []string{"linux"}})
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	s, err := LoadServed(fsys.OS{}, dir)
	if err != nil || len(s.Repos) != 10 {
		t.Fatalf("%d repos, %v", len(s.Repos), err)
	}
}

func TestDefaultDir(t *testing.T) {
	t.Setenv("HOME", "/home/u")
	t.Setenv("XDG_CONFIG_HOME", "")
	if p, _ := DefaultDir(); p != "/home/u/.config/burner" {
		t.Fatal(p)
	}
	t.Setenv("XDG_CONFIG_HOME", "/x/cfg")
	if p, _ := DefaultDir(); p != "/x/cfg/burner" {
		t.Fatal(p)
	}
	t.Setenv("XDG_CONFIG_HOME", "relative") // not absolute: ignored, as the XDG spec says
	if p, _ := DefaultDir(); p != "/home/u/.config/burner" {
		t.Fatal(p)
	}
}

// A link whose target doesn't exist yet is refused, not replaced by a file.
func TestServedDanglingSymlink(t *testing.T) {
	dir := tmp(t)
	os.MkdirAll(dir, 0o700)
	target := filepath.Join(t.TempDir(), "not-yet", "repos.toml")
	link := filepath.Join(dir, ReposFile)
	os.Symlink(target, link)
	err := UpdateServed(fsys.OS{}, dir, func(s *Served) error {
		s.Repos = append(s.Repos, Repo{Name: "octo/demo", ID: 1, Forge: "github", Envs: []string{"linux"}})
		return nil
	})
	var ue *UnreadableError
	if !errors.As(err, &ue) || !strings.Contains(err.Error(), "can't be reached") {
		t.Fatalf("%v", err)
	}
	if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("the link was replaced")
	}
	// Read, it is not "nothing served" either.
	if _, err := LoadServed(fsys.OS{}, dir); !errors.As(err, &ue) {
		t.Fatalf("a dangling link read as an empty list: %v", err)
	}
	// The remedy the message gives works: the line it names, in the file.
	line := fmt.Sprintf("'format = %d'", Format)
	if !strings.Contains(err.Error(), line) || !strings.Contains(err.Error(), "remove the link") {
		t.Fatalf("the message gives no remedy: %v", err)
	}
	os.MkdirAll(filepath.Dir(target), 0o700)
	os.WriteFile(target, []byte(strings.Trim(line, "'")+"\n"), 0o600)
	if err := UpdateServed(fsys.OS{}, dir, func(s *Served) error {
		s.Repos = append(s.Repos, Repo{Name: "octo/demo", ID: 1, Forge: "github", Envs: []string{"linux"}})
		return nil
	}); err != nil {
		t.Fatalf("after the remedy: %v", err)
	}
}

func TestAttentionCommand(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, SettingsFile), []byte("format = 1\n[attention]\ncommand = [\"/usr/local/bin/notify\", \"burner\"]\n"), 0o600)
	s, err := LoadSettings(fsys.OS{}, dir)
	if err != nil || len(s.Attention.Command) != 2 {
		t.Fatalf("%+v %v", s, err)
	}
	os.WriteFile(filepath.Join(dir, SettingsFile), []byte("format = 1\n[attention]\ncommand = [\"notify\"]\n"), 0o600)
	if _, err := LoadSettings(fsys.OS{}, dir); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("a command by name accepted: %v", err)
	}
}

// The templates and the room an instance needs are settings of config.toml.
func TestTemplatesAndDisk(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, SettingsFile), []byte("format = 1\n"+body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s, err := LoadSettings(fsys.OS{}, dir)
	if err != nil {
		t.Fatal(err)
	}
	if s.Templates.Name(EnvMacOS) != "" || s.Disk.MinFree(EnvMacOS) != DefaultDiskMacOSVMs || s.Disk.MinFree(EnvLinux) != DefaultDiskContainers {
		t.Fatalf("defaults: %+v", s)
	}
	write("[templates]\nmacos = \"golden mac\"\nlinux-vm = \"golden-linux\"\n[disk]\nmacos = 40\ncontainers = 0\n")
	s, err = LoadSettings(fsys.OS{}, dir)
	if err != nil {
		t.Fatal(err)
	}
	if s.Templates.Name(EnvMacOS) != "golden mac" || s.Templates.Name(EnvLinuxVM) != "golden-linux" || s.Templates.Name(EnvLinux) != "" {
		t.Fatalf("templates: %+v", s.Templates)
	}
	if s.Disk.MinFree(EnvMacOS) != 40 || s.Disk.MinFree(EnvLinux) != 0 || s.Disk.MinFree(EnvLinuxVM) != DefaultDiskLinuxVMs {
		t.Fatalf("disk: %+v", s.Disk)
	}
	for _, bad := range []string{
		"[templates]\nmacos = \" padded\"\n", "[templates]\nmacos = \"a\\nb\"\n", "[templates]\nmacos = \"x\"\nlinux-vm = \"x\"\n",
		"[templates]\nwindows = \"x\"\n", "[disk]\nmacos = -1\n", "[disk]\nmacos = \"lots\"\n",
	} {
		write(bad)
		var ue *UnreadableError
		if _, err := LoadSettings(fsys.OS{}, dir); !errors.As(err, &ue) {
			t.Errorf("%q was taken: %v", bad, err)
		}
	}
	if PoolOf(EnvLinux) != "containers" || PoolOf(EnvMacOS) != "macos" || !IsVM(EnvLinuxVM) || IsVM(EnvLinux) {
		t.Fatal("pools")
	}
}

// The yes to a VM job's network is kept with the repo.
func TestLocalNetworkKept(t *testing.T) {
	dir := t.TempDir()
	err := UpdateServed(fsys.OS{}, dir, func(s *Served) error {
		s.Repos = append(s.Repos, Repo{Name: "o/r", ID: 7, Forge: "github", Envs: []string{EnvMacOS}, LocalNetwork: true})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := LoadServed(fsys.OS{}, dir)
	if err != nil || len(s.Repos) != 1 || !s.Repos[0].LocalNetwork {
		t.Fatalf("%+v %v", s, err)
	}
}

// What a job's container may use is a setting; absent, burner's share.
func TestContainerSettings(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) {
		t.Helper()
		os.WriteFile(filepath.Join(dir, SettingsFile), []byte("format = 1\n"+body), 0o600)
	}
	s, err := LoadSettings(fsys.OS{}, dir)
	if err != nil || s.Container.CPUs != nil || s.Container.Memory != "" {
		t.Fatalf("%+v %v", s, err)
	}
	write("[container]\ncpus = 6\nmemory = \"6g\"\n")
	if s, err = LoadSettings(fsys.OS{}, dir); err != nil || *s.Container.CPUs != 6 || s.Container.Memory != "6g" {
		t.Fatalf("%+v %v", s, err)
	}
	write("[container]\ncpus = 1.5\nmemory = \"6144m\"\n")
	if s, err = LoadSettings(fsys.OS{}, dir); err != nil || *s.Container.CPUs != 1.5 {
		t.Fatalf("%+v %v", s, err)
	}
	for _, bad := range []string{"[container]\ncpus = 0\n", "[container]\ncpus = -2\n", "[container]\ncpus = nan\n", "[container]\ncpus = inf\n", "[container]\nmemory = \"lots\"\n",
		"[container]\nmemory = \"4\"\n", "[container]\nmemory = \"--privileged\"\n", "[container]\nmemory = 4\n", "[container]\ngpus = 1\n"} {
		write(bad)
		var ue *UnreadableError
		if _, err := LoadSettings(fsys.OS{}, dir); !errors.As(err, &ue) {
			t.Errorf("%q was taken: %v", bad, err)
		}
	}
}
