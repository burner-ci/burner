// Package config is burner's per-machine configuration: the repositories served
// here, their environments, and the pools' sizes. It is a TOML file that
// `burner add` and `burner remove` write and the user may edit by hand.
//
// A config that can't be read changes nothing: it is never written over, and
// what reads it keeps what it had.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/burner-ci/burner/internal/forge"
	"github.com/burner-ci/burner/internal/fsys"
)

// Format is the version of the config this code writes, and the newest it reads.
const Format = 1

// The environments, as section 4 of the design names them.
const (
	EnvLinux   = "linux"    // a container
	EnvLinuxVM = "linux-vm" // a Linux VM
	EnvMacOS   = "macos"    // a macOS VM
)

// Envs are the environment names, in the order they are shown.
var Envs = []string{EnvLinux, EnvLinuxVM, EnvMacOS}

// Default pool sizes.
const (
	DefaultContainers = 2
	DefaultLinuxVMs   = 1
	DefaultMacOSVMs   = 1
	// MaxMacOSVMs is what Apple's licence allows on one Mac.
	MaxMacOSVMs = 2
)

// Config is the file.
type Config struct {
	Format int    `toml:"format"`
	Pools  Pools  `toml:"pools,omitempty"`
	Repos  []Repo `toml:"repo"`
}

// Pools are the limits. Absent means the default.
type Pools struct {
	Containers *int `toml:"containers,omitempty"`
	LinuxVMs   *int `toml:"linux-vm,omitempty"`
	MacOSVMs   *int `toml:"macos,omitempty"`
}

// Size is the size of the pool an environment draws from.
func (p Pools) Size(env string) int {
	get := func(v *int, def int) int {
		if v == nil {
			return def
		}
		return *v
	}
	switch env {
	case EnvLinux:
		return get(p.Containers, DefaultContainers)
	case EnvLinuxVM:
		return get(p.LinuxVMs, DefaultLinuxVMs)
	case EnvMacOS:
		return get(p.MacOSVMs, DefaultMacOSVMs)
	}
	return 0
}

// Repo is one repository served here.
type Repo struct {
	Name  string   `toml:"name"`  // owner/name
	Forge string   `toml:"forge"` // "github"
	Envs  []string `toml:"envs"`
	// Public is the opt-in for a public repository (burner add --public).
	Public bool `toml:"public,omitempty"`
}

// Find returns the index of a repository, compared in any case, or -1.
func (c *Config) Find(forgeName string, r forge.Repo) int {
	for i, x := range c.Repos {
		if x.Forge != forgeName {
			continue
		}
		if xr, err := forge.ParseRepo(x.Name); err == nil && xr.Equal(r) {
			return i
		}
	}
	return -1
}

// UnreadableError is a config that can't be used. Nothing is written over it.
type UnreadableError struct {
	Path   string
	Reason string
	Err    error
}

func (e *UnreadableError) Error() string {
	return fmt.Sprintf("the config %s can't be used: %s. Nothing was changed: fix the file, and burner reads it again",
		e.Path, e.Reason)
}

func (e *UnreadableError) Unwrap() error { return e.Err }

// ErrNewerFormat is a config written by a newer burner.
var ErrNewerFormat = errors.New("written by a newer version of burner")

// DefaultPath is ~/.config/burner/config.toml, or under $XDG_CONFIG_HOME when
// that is set to an absolute path.
func DefaultPath() (string, error) {
	if x := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(x) {
		return filepath.Join(x, "burner", "config.toml"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "burner", "config.toml"), nil
}

// Load reads the config at path. A missing file is an empty config.
func Load(fsy fsys.FS, path string) (*Config, error) {
	data, err := fsy.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return &Config{Format: Format}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the config: %w", err)
	}
	return parse(path, data)
}

func parse(path string, data []byte) (*Config, error) {
	bad := func(format string, args ...any) error {
		return &UnreadableError{Path: path, Reason: fmt.Sprintf(format, args...)}
	}
	var head struct {
		Format *int `toml:"format"`
	}
	if _, err := toml.Decode(string(data), &head); err != nil {
		return nil, bad("it isn't valid TOML: %v", err)
	}
	if head.Format == nil {
		return nil, bad("it has no format version (format = %d)", Format)
	}
	if *head.Format > Format {
		return nil, &UnreadableError{Path: path, Err: ErrNewerFormat, Reason: fmt.Sprintf(
			"it is in format %d, %s; this one reads up to format %d", *head.Format, ErrNewerFormat, Format)}
	}
	if *head.Format < 1 {
		return nil, bad("format %d doesn't exist", *head.Format)
	}
	var c Config
	md, err := toml.Decode(string(data), &c)
	if err != nil {
		return nil, bad("%v", err)
	}
	if und := md.Undecoded(); len(und) > 0 {
		keys := make([]string, len(und))
		for i, k := range und {
			keys[i] = k.String()
		}
		return nil, bad("it has settings burner doesn't know: %s", strings.Join(keys, ", "))
	}
	for i := range c.Repos {
		if c.Repos[i].Forge == "" {
			c.Repos[i].Forge = "github"
		}
	}
	if err := c.Validate(); err != nil {
		return nil, bad("%v", err)
	}
	return &c, nil
}

// Validate checks what a config must satisfy.
func (c *Config) Validate() error {
	for _, p := range []struct {
		name string
		v    *int
		max  int
	}{{"containers", c.Pools.Containers, 1000}, {"linux-vm", c.Pools.LinuxVMs, 100}, {"macos", c.Pools.MacOSVMs, MaxMacOSVMs}} {
		if p.v != nil && (*p.v < 0 || *p.v > p.max) {
			return fmt.Errorf("pools.%s is %d; it must be from 0 to %d", p.name, *p.v, p.max)
		}
	}
	seen := map[string]bool{}
	for _, r := range c.Repos {
		repo, err := forge.ParseRepo(r.Name)
		if err != nil {
			return err
		}
		if r.Forge != "github" {
			return fmt.Errorf("%s: forge %q isn't supported (only github, for now)", r.Name, r.Forge)
		}
		key := r.Forge + ":" + strings.ToLower(repo.String())
		if seen[key] {
			return fmt.Errorf("%s is listed twice", r.Name)
		}
		seen[key] = true
		if len(r.Envs) == 0 {
			return fmt.Errorf("%s has no environment", r.Name)
		}
		envs := map[string]bool{}
		for _, e := range r.Envs {
			if !slices.Contains(Envs, e) {
				return fmt.Errorf("%s: unknown environment %q (the environments are %s)", r.Name, e, strings.Join(Envs, ", "))
			}
			if envs[e] {
				return fmt.Errorf("%s lists %s twice", r.Name, e)
			}
			envs[e] = true
		}
	}
	return nil
}

const header = `# burner's configuration for this machine. burner add and burner remove write
# it; it may be edited by hand too, but they keep its settings, not comments.
`

// Encode writes the config as TOML.
func (c *Config) Encode() ([]byte, error) {
	c.Format = Format
	var buf bytes.Buffer
	buf.WriteString(header)
	enc := toml.NewEncoder(&buf)
	enc.Indent = ""
	if err := enc.Encode(c); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Update reads the config, lets fn change it, and writes it back, under a lock
// held across processes. Nothing is written when the config can't be read, when
// fn fails, or when the result isn't valid.
func Update(fsy fsys.FS, path string, fn func(c *Config) error) error {
	if err := fsy.MkdirAll(filepath.Dir(path)); err != nil {
		return err
	}
	unlock, err := fsy.Lock(path + ".lock")
	if err != nil {
		return fmt.Errorf("locking the config: %w", err)
	}
	defer unlock()
	c, err := Load(fsy, path)
	if err != nil {
		return err
	}
	if err := fn(c); err != nil {
		return err
	}
	if err := c.Validate(); err != nil {
		return err
	}
	data, err := c.Encode()
	if err != nil {
		return err
	}
	// What is written must read back the same: a check against encoding bugs.
	if _, err := parse(path, data); err != nil {
		return fmt.Errorf("burner made a config it can't read back (a bug): %w", err)
	}
	return fsys.WriteFileAtomic(fsy, path, data)
}
