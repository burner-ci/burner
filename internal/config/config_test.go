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

func tmp(t *testing.T) string { return filepath.Join(t.TempDir(), "burner", "config.toml") }

func TestMissingIsEmpty(t *testing.T) {
	c, err := Load(fsys.OS{}, tmp(t))
	if err != nil || len(c.Repos) != 0 || c.Pools.Size(EnvLinux) != DefaultContainers ||
		c.Pools.Size(EnvMacOS) != DefaultMacOSVMs || c.Pools.Size(EnvLinuxVM) != DefaultLinuxVMs {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestRoundTrip(t *testing.T) {
	path := tmp(t)
	two := 2
	err := Update(fsys.OS{}, path, func(c *Config) error {
		c.Pools.MacOSVMs = &two
		c.Repos = append(c.Repos, Repo{Name: "octo/demo", Forge: "github", Envs: []string{"linux", "macos"}, Public: true},
			Repo{Name: "octo/other", Forge: "github", Envs: []string{"linux"}})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := Load(fsys.OS{}, path)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Repos) != 2 || !c.Repos[0].Public || c.Pools.Size(EnvMacOS) != 2 || c.Pools.Size(EnvLinux) != DefaultContainers {
		t.Fatalf("%+v", c)
	}
	if i := c.Find("github", forge.Repo{Owner: "OCTO", Name: "Other"}); i != 1 {
		t.Fatalf("find in any case: %d", i)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), "format = 1") || !strings.HasPrefix(string(data), "#") {
		t.Fatalf("file:\n%s", data)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
}

// A hand-written config, as the README will show it.
func TestHandWritten(t *testing.T) {
	path := tmp(t)
	os.MkdirAll(filepath.Dir(path), 0o700)
	os.WriteFile(path, []byte(`format = 1

[pools]
containers = 4

[[repo]]
name = "octo/demo"
envs = ["linux"]
`), 0o600)
	c, err := Load(fsys.OS{}, path)
	if err != nil || c.Pools.Size(EnvLinux) != 4 || c.Repos[0].Forge != "github" {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestUnusable(t *testing.T) {
	cases := map[string]string{
		"not toml":        "format = 1\n[[repo]\n",
		"no format":       "[[repo]]\nname = \"octo/demo\"\nenvs = [\"linux\"]\n",
		"newer":           "format = 2\n",
		"unknown key":     "format = 1\ncolour = \"blue\"\n",
		"unknown in repo": "format = 1\n[[repo]]\nname = \"octo/demo\"\nenvs = [\"linux\"]\nlabel = \"x\"\n",
		"bad name":        "format = 1\n[[repo]]\nname = \"octo\"\nenvs = [\"linux\"]\n",
		"twice":           "format = 1\n[[repo]]\nname = \"octo/demo\"\nenvs = [\"linux\"]\n[[repo]]\nname = \"Octo/Demo\"\nenvs = [\"macos\"]\n",
		"no env":          "format = 1\n[[repo]]\nname = \"octo/demo\"\nenvs = []\n",
		"bad env":         "format = 1\n[[repo]]\nname = \"octo/demo\"\nenvs = [\"windows\"]\n",
		"three macs":      "format = 1\n[pools]\nmacos = 3\n",
		"negative":        "format = 1\n[pools]\ncontainers = -1\n",
		"other forge":     "format = 1\n[[repo]]\nname = \"octo/demo\"\nforge = \"gitlab\"\nenvs = [\"linux\"]\n",
	}
	for name, content := range cases {
		path := tmp(t)
		os.MkdirAll(filepath.Dir(path), 0o700)
		os.WriteFile(path, []byte(content), 0o600)
		_, err := Load(fsys.OS{}, path)
		var ue *UnreadableError
		if !errors.As(err, &ue) {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if name == "newer" && !errors.Is(err, ErrNewerFormat) {
			t.Errorf("newer: %v", err)
		}
		called := false
		err = Update(fsys.OS{}, path, func(c *Config) error { called = true; c.Repos = nil; return nil })
		if !errors.As(err, &ue) || called {
			t.Errorf("%s: update over an unusable config: %v, fn called %v", name, err, called)
		}
		if after, _ := os.ReadFile(path); string(after) != content {
			t.Errorf("%s: an unusable config was written over", name)
		}
	}
}

func TestUpdateRefusesInvalid(t *testing.T) {
	path := tmp(t)
	err := Update(fsys.OS{}, path, func(c *Config) error {
		c.Repos = append(c.Repos, Repo{Name: "octo/demo", Forge: "github"})
		return nil
	})
	if err == nil {
		t.Fatal("wrote a repo with no environment")
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("a file was written")
	}
}

// Several adds at once, as from separate shells: none is lost.
func TestConcurrentUpdates(t *testing.T) {
	path := tmp(t)
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := Update(fsys.OS{}, path, func(c *Config) error {
				c.Repos = append(c.Repos, Repo{Name: fmt.Sprintf("octo/r%d", i), Forge: "github", Envs: []string{"linux"}})
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	c, err := Load(fsys.OS{}, path)
	if err != nil || len(c.Repos) != 10 {
		t.Fatalf("%d repos, %v", len(c.Repos), err)
	}
}

func TestDefaultPath(t *testing.T) {
	t.Setenv("HOME", "/home/u")
	t.Setenv("XDG_CONFIG_HOME", "")
	if p, _ := DefaultPath(); p != "/home/u/.config/burner/config.toml" {
		t.Fatal(p)
	}
	t.Setenv("XDG_CONFIG_HOME", "/x/cfg")
	if p, _ := DefaultPath(); p != "/x/cfg/burner/config.toml" {
		t.Fatal(p)
	}
	t.Setenv("XDG_CONFIG_HOME", "relative") // not absolute: ignored, as the XDG spec says
	if p, _ := DefaultPath(); p != "/home/u/.config/burner/config.toml" {
		t.Fatal(p)
	}
}
