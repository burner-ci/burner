// Package config is burner's per-machine configuration, in two files in one
// directory (~/.config/burner, or $XDG_CONFIG_HOME/burner):
//
//   - config.toml, the user's settings (the pools' sizes). Edited by hand,
//     never written by burner.
//   - repos.toml, the repositories served here. Written by burner add and
//     burner remove only.
//
// Both are read strictly: a key burner doesn't know, in any case but its own,
// makes the file unusable. A file that can't be used changes nothing: it is
// never written over, and what reads it keeps what it had. Its error names the
// file and the line.
package config

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/burner-ci/burner/internal/forge"
	"github.com/burner-ci/burner/internal/fsys"
)

// Format is the version of both files this code reads up to, and of repos.toml
// as it writes it.
const Format = 1

// File names in the config directory.
const (
	SettingsFile = "config.toml"
	ReposFile    = "repos.toml"
)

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

// DefaultDir is ~/.config/burner, or $XDG_CONFIG_HOME/burner when that is set
// to an absolute path.
func DefaultDir() (string, error) {
	if x := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(x) {
		return filepath.Join(x, "burner"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "burner"), nil
}

// UnreadableError is a file that can't be used. Nothing is written over it.
type UnreadableError struct {
	Path   string
	Line   int // 0 when no one line is at fault
	Reason string
	Err    error
}

func (e *UnreadableError) Error() string {
	at := e.Path
	if e.Line > 0 {
		at = fmt.Sprintf("%s, line %d", e.Path, e.Line)
	}
	return fmt.Sprintf("%s can't be used: %s. Nothing was changed: fix the file, and burner reads it again", at, e.Reason)
}

func (e *UnreadableError) Unwrap() error { return e.Err }

// ErrNewerFormat is a file written by a newer burner.
var ErrNewerFormat = errors.New("written by a newer version of burner")

// Settings is config.toml.
type Settings struct {
	Format    int       `toml:"format"`
	Pools     Pools     `toml:"pools"`
	Templates Templates `toml:"templates"`
	Disk      Disk      `toml:"disk"`
	Container Container `toml:"container"`
	Attention Attention `toml:"attention"`
}

// Container is what each job's container may use. Absent means burner's
// share: Docker's CPUs divided among the containers pool's places (at least
// 2), and 4 GB of memory.
type Container struct {
	CPUs   *float64 `toml:"cpus"`
	Memory string   `toml:"memory"` // a size Docker takes: "4g", "6144m"
}

var memoryRE = regexp.MustCompile(`^[1-9][0-9]*(\.[0-9]+)?[mMgG]$`)

// Templates name the VM each VM environment clones for a job: its name in
// the VM tool, which no other VM there may share.
type Templates struct {
	LinuxVM string `toml:"linux-vm"`
	MacOS   string `toml:"macos"`
}

// Name is the template of a VM environment, or "".
func (t Templates) Name(env string) string {
	switch env {
	case EnvLinuxVM:
		return t.LinuxVM
	case EnvMacOS:
		return t.MacOS
	}
	return ""
}

// Disk is the room, in gigabytes, an instance of each environment needs on
// the disk it goes on: with less, none is made, and its jobs wait (section
// 6). Absent means the default; 0 doesn't ask.
type Disk struct {
	Containers *int `toml:"containers"`
	LinuxVMs   *int `toml:"linux-vm"`
	MacOSVMs   *int `toml:"macos"`
}

// Default room an instance needs, in gigabytes.
const (
	DefaultDiskContainers = 5
	DefaultDiskLinuxVMs   = 15
	DefaultDiskMacOSVMs   = 25
)

// MinFree is the room an instance of an environment needs, in gigabytes.
func (d Disk) MinFree(env string) int {
	get := func(v *int, def int) int {
		if v == nil {
			return def
		}
		return *v
	}
	switch env {
	case EnvLinux:
		return get(d.Containers, DefaultDiskContainers)
	case EnvLinuxVM:
		return get(d.LinuxVMs, DefaultDiskLinuxVMs)
	case EnvMacOS:
		return get(d.MacOSVMs, DefaultDiskMacOSVMs)
	}
	return 0
}

// PoolOf is the pool an environment's instances draw from.
func PoolOf(env string) string {
	if env == EnvLinux {
		return "containers"
	}
	return env
}

// IsVM says whether an environment's jobs run in VMs.
func IsVM(env string) bool { return env == EnvLinuxVM || env == EnvMacOS }

// Attention is what burner runs when an item of its attention list appears,
// and again when it clears (section 6): a program and its arguments, run with
// a short, explicit environment that says which item and what of it.
type Attention struct {
	Command []string `toml:"command"`
}

// Pools are the limits. Absent means the default.
type Pools struct {
	Containers *int `toml:"containers"`
	LinuxVMs   *int `toml:"linux-vm"`
	MacOSVMs   *int `toml:"macos"`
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

// Served is repos.toml.
type Served struct {
	Format int    `toml:"format"`
	Repos  []Repo `toml:"repo"`
}

// Repo is one repository served here. It is the forge's repository with that
// ID: the name is what it was last called, kept for people and for messages.
type Repo struct {
	Name  string   `toml:"name"`  // owner/name, as last seen
	ID    int64    `toml:"id"`    // the forge's numeric ID: what identifies it
	Forge string   `toml:"forge"` // "github"
	Envs  []string `toml:"envs"`
	// Public is the opt-in for a public repository (burner add --public).
	Public bool `toml:"public,omitempty"`
	// LocalNetwork is the explicit yes to what a VM job can reach (burner add
	// --allow-local-network): this machine's own services and its local
	// network, which burner can't refuse a VM (section 10). Without it the
	// repo's VM environments aren't served.
	LocalNetwork bool `toml:"local-network,omitempty"`
}

// FindID returns the index of the repository with that forge ID, or -1.
func (s *Served) FindID(forgeName string, id int64) int {
	return slices.IndexFunc(s.Repos, func(r Repo) bool { return r.Forge == forgeName && r.ID == id })
}

// FindName returns the index of the repository last seen under that name,
// compared in any case, or -1.
func (s *Served) FindName(forgeName string, name forge.Repo) int {
	return slices.IndexFunc(s.Repos, func(r Repo) bool {
		x, err := forge.ParseRepo(r.Name)
		return r.Forge == forgeName && err == nil && x.Equal(name)
	})
}

// LoadSettings reads config.toml in dir. A missing file is all defaults.
func LoadSettings(fsy fsys.FS, dir string) (*Settings, error) {
	path := filepath.Join(dir, SettingsFile)
	data, err := fsy.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return &Settings{Format: Format}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	var s Settings
	allowed := []string{"format", "pools", "pools.containers", "pools.linux-vm", "pools.macos", "attention", "attention.command",
		"templates", "templates.linux-vm", "templates.macos", "disk", "disk.containers", "disk.linux-vm", "disk.macos",
		"container", "container.cpus", "container.memory"}
	if err := decode(path, data, &s, allowed); err != nil {
		return nil, err
	}
	for _, p := range []struct {
		key string
		v   *int
		max int
	}{{"containers", s.Pools.Containers, 1000}, {"linux-vm", s.Pools.LinuxVMs, 100}, {"macos", s.Pools.MacOSVMs, MaxMacOSVMs}} {
		if p.v != nil && (*p.v < 0 || *p.v > p.max) {
			return nil, &UnreadableError{Path: path, Line: keyLine(data, "pools", p.key),
				Reason: fmt.Sprintf("pools.%s is %d; it must be from 0 to %d", p.key, *p.v, p.max)}
		}
	}
	for _, d := range []struct {
		key string
		v   *int
	}{{"containers", s.Disk.Containers}, {"linux-vm", s.Disk.LinuxVMs}, {"macos", s.Disk.MacOSVMs}} {
		if d.v != nil && (*d.v < 0 || *d.v > 100000) {
			return nil, &UnreadableError{Path: path, Line: keyLine(data, "disk", d.key),
				Reason: fmt.Sprintf("disk.%s is %d; it is a number of gigabytes, 0 or more", d.key, *d.v)}
		}
	}
	for _, t := range []struct{ key, v string }{{"linux-vm", s.Templates.LinuxVM}, {"macos", s.Templates.MacOS}} {
		// A VM's name as it is: only what would break a line of the log or a
		// command's words is refused.
		if strings.TrimSpace(t.v) != t.v || strings.ContainsFunc(t.v, func(r rune) bool { return r < 0x20 || r == 0x7f }) || len(t.v) > 200 {
			return nil, &UnreadableError{Path: path, Line: keyLine(data, "templates", t.key),
				Reason: fmt.Sprintf("templates.%s isn't a VM's name: %q", t.key, t.v)}
		}
	}
	if s.Templates.LinuxVM != "" && s.Templates.LinuxVM == s.Templates.MacOS {
		return nil, &UnreadableError{Path: path, Line: keyLine(data, "templates", "macos"),
			Reason: fmt.Sprintf("templates.linux-vm and templates.macos name the same VM, %q", s.Templates.MacOS)}
	}
	if c := s.Container.CPUs; c != nil && (math.IsNaN(*c) || math.IsInf(*c, 0) || *c < 0.5 || *c > 1024) {
		return nil, &UnreadableError{Path: path, Line: keyLine(data, "container", "cpus"),
			Reason: fmt.Sprintf("container.cpus is %v; it is a number of CPUs, from 0.5", *c)}
	}
	if m := s.Container.Memory; m != "" && !memoryRE.MatchString(m) {
		return nil, &UnreadableError{Path: path, Line: keyLine(data, "container", "memory"),
			Reason: fmt.Sprintf("container.memory is %q; it is a size such as \"4g\" or \"6144m\"", m)}
	}
	if c := s.Attention.Command; len(c) > 0 && !filepath.IsAbs(c[0]) {
		return nil, &UnreadableError{Path: path, Line: keyLine(data, "attention", "command"),
			Reason: fmt.Sprintf("attention.command must start with an absolute path (it runs without your PATH): %q", c[0])}
	}
	return &s, nil
}

// LoadServed reads repos.toml in dir. A missing file serves nothing.
func LoadServed(fsy fsys.FS, dir string) (*Served, error) {
	path := filepath.Join(dir, ReposFile)
	data, err := fsy.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		// A link whose target is missing is not "nothing served": the list may
		// be on a disk that isn't there.
		if fi, lerr := os.Lstat(path); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			dest, _ := os.Readlink(path)
			return nil, &UnreadableError{Path: path, Err: err,
				Reason: fmt.Sprintf("it is a link to %s, which can't be reached: if the list is new, create "+
					"that file with the one line 'format = %d'; otherwise bring its disk back, or remove the link", dest, Format)}
		}
		return &Served{Format: Format}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	return parseServed(path, data)
}

func parseServed(path string, data []byte) (*Served, error) {
	var s Served
	allowed := []string{"format", "repo", "repo.name", "repo.id", "repo.forge", "repo.envs", "repo.public", "repo.local-network"}
	if err := decode(path, data, &s, allowed); err != nil {
		return nil, err
	}
	for i := range s.Repos {
		if s.Repos[i].Forge == "" {
			s.Repos[i].Forge = "github"
		}
	}
	if i, err := s.validate(); err != nil {
		return nil, &UnreadableError{Path: path, Line: tableLine(data, "repo", i), Reason: err.Error()}
	}
	return &s, nil
}

// validate checks repos.toml's content; i is the entry at fault.
func (s *Served) validate() (int, error) {
	ids := map[string]bool{}
	names := map[string]bool{}
	for i, r := range s.Repos {
		repo, err := forge.ParseRepo(r.Name)
		if err != nil {
			return i, err
		}
		if r.Forge != "github" {
			return i, fmt.Errorf("%s: forge %q isn't supported (only github, for now)", r.Name, r.Forge)
		}
		if r.ID <= 0 {
			return i, fmt.Errorf("%s has no repository ID", r.Name)
		}
		idKey := fmt.Sprintf("%s:%d", r.Forge, r.ID)
		nameKey := r.Forge + ":" + strings.ToLower(repo.String())
		if ids[idKey] || names[nameKey] {
			return i, fmt.Errorf("%s is listed twice", r.Name)
		}
		ids[idKey], names[nameKey] = true, true
		if len(r.Envs) == 0 {
			return i, fmt.Errorf("%s has no environment", r.Name)
		}
		seen := map[string]bool{}
		for _, e := range r.Envs {
			if !slices.Contains(Envs, e) {
				return i, fmt.Errorf("%s: unknown environment %q (the environments are %s)", r.Name, e, strings.Join(Envs, ", "))
			}
			if seen[e] {
				return i, fmt.Errorf("%s lists %s twice", r.Name, e)
			}
			seen[e] = true
		}
	}
	return -1, nil
}

// decode reads a TOML file into v, strictly: every key must be one of allowed,
// in that exact case (TOML keys are case-sensitive, though the decoder matches
// fields in any case), and the format must be known.
func decode(path string, data []byte, v any, allowed []string) error {
	bad := func(line int, format string, args ...any) error {
		return &UnreadableError{Path: path, Line: line, Reason: fmt.Sprintf(format, args...)}
	}
	var head struct {
		Format *int `toml:"format"`
	}
	md, err := toml.Decode(string(data), &head)
	if err != nil {
		var pe toml.ParseError
		if errors.As(err, &pe) {
			return bad(parseLine(data, pe), "it isn't valid TOML: %s", pe.Message)
		}
		return bad(0, "it isn't valid TOML: %v", err)
	}
	for _, k := range md.Keys() {
		if !slices.Contains(allowed, k.String()) {
			parent, key := "", k.String()
			if len(k) > 1 {
				parent, key = strings.Join(k[:len(k)-1], "."), k[len(k)-1]
			}
			line := keyLine(data, parent, key)
			if line == 0 {
				line = tableLine(data, k.String(), 0)
			}
			return bad(line, "it has a setting burner doesn't know: %q (keys are case-sensitive)", k.String())
		}
	}
	switch f := head.Format; {
	case f == nil || !md.IsDefined("format"):
		return bad(0, "it has no format version (format = %d)", Format)
	case *f > Format:
		return &UnreadableError{Path: path, Line: keyLine(data, "", "format"), Err: ErrNewerFormat,
			Reason: fmt.Sprintf("it is in format %d, %s; this one reads up to format %d", *f, ErrNewerFormat, Format)}
	case *f < 1:
		return bad(keyLine(data, "", "format"), "format %d doesn't exist", *f)
	}
	if _, err := toml.Decode(string(data), v); err != nil {
		var pe toml.ParseError
		if errors.As(err, &pe) {
			return bad(parseLine(data, pe), "%s", pe.Message)
		}
		return bad(0, "%v", err)
	}
	return nil
}

// parseLine is the line of a parse error, from its byte offset: the parser
// counts the newline that ends a line as the next one.
func parseLine(data []byte, pe toml.ParseError) int {
	if st := pe.Position.Start; st >= 0 && st <= len(data) {
		return 1 + bytes.Count(data[:st], []byte("\n"))
	}
	return pe.Position.Line
}

var tableRE = regexp.MustCompile(`^\s*\[\[?\s*([A-Za-z0-9_.-]+)\s*\]\]?`)

// keyLine is the 1-based line where key is set under table (the root for ""),
// or 0. It reads the file as burner and people write it: one key per line.
func keyLine(data []byte, table, key string) int {
	cur := ""
	sc := bufio.NewScanner(bytes.NewReader(data))
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		if m := tableRE.FindStringSubmatch(line); m != nil {
			cur = m[1]
			continue
		}
		k, _, ok := strings.Cut(line, "=")
		if ok && cur == table && strings.Trim(strings.TrimSpace(k), `"'`) == key {
			return n
		}
	}
	return 0
}

// tableLine is the line of the i-th header of table ([table] or [[table]]), or 0.
func tableLine(data []byte, table string, i int) int {
	sc := bufio.NewScanner(bytes.NewReader(data))
	seen := 0
	for n := 1; sc.Scan(); n++ {
		if m := tableRE.FindStringSubmatch(sc.Text()); m != nil && m[1] == table {
			if seen == i {
				return n
			}
			seen++
		}
	}
	return 0
}

const reposHeader = `# The repositories burner serves on this machine. Written by burner add and
# burner remove: change it with them. Settings belong in config.toml.
`

func (s *Served) encode() ([]byte, error) {
	s.Format = Format
	var buf bytes.Buffer
	buf.WriteString(reposHeader)
	enc := toml.NewEncoder(&buf)
	enc.Indent = ""
	if err := enc.Encode(s); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// UpdateServed reads repos.toml, lets fn change it, and writes it back, under a
// lock held across processes. Nothing is written when it can't be read, when fn
// fails, or when the result isn't valid. A repos.toml that is a symbolic link is
// written where it points, and stays a link.
func UpdateServed(fsy fsys.FS, dir string, fn func(s *Served) error) error {
	if err := fsy.MkdirAll(dir); err != nil {
		return err
	}
	unlock, err := fsy.Lock(filepath.Join(dir, ReposFile+".lock"))
	if err != nil {
		return fmt.Errorf("locking %s: %w", ReposFile, err)
	}
	defer unlock()
	s, err := LoadServed(fsy, dir)
	if err != nil {
		return err
	}
	if err := fn(s); err != nil {
		return err
	}
	if _, err := s.validate(); err != nil {
		return err
	}
	data, err := s.encode()
	if err != nil {
		return err
	}
	path := filepath.Join(dir, ReposFile)
	if _, err := parseServed(path, data); err != nil {
		return fmt.Errorf("burner made a %s it can't read back (a bug): %w", ReposFile, err)
	}
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		target, err := filepath.EvalSymlinks(path)
		if err != nil {
			// Writing here would replace the link with a file.
			dest, _ := os.Readlink(path)
			return fmt.Errorf("%s is a link to %s, which can't be reached (%v): create it with the one line "+
				"'format = %d', or remove the link. Nothing was written", path, dest, err, Format)
		}
		path = target
	}
	return fsys.WriteFileAtomic(fsy, path, data)
}
