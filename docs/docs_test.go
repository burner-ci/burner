// Package docs holds burner's documentation, and the tests that keep it from
// going stale: every command, flag, config.toml key, attention item and doctor
// line in the code must be in the pages, and the other way round; every link
// between the pages must lead somewhere; the example config files must parse.
package docs

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/burner-ci/burner/internal/config"
	"github.com/burner-ci/burner/internal/fsys"
)

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// code is the Go source of a folder, test files left out.
func code(t *testing.T, dirs ...string) string {
	t.Helper()
	var b strings.Builder
	for _, dir := range dirs {
		files, _ := filepath.Glob(filepath.Join(dir, "*.go"))
		for _, f := range files {
			if !strings.HasSuffix(f, "_test.go") {
				b.WriteString(read(t, f))
			}
		}
	}
	return b.String()
}

func set(items ...string) map[string]bool {
	m := map[string]bool{}
	for _, i := range items {
		m[i] = true
	}
	return m
}

func keys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// usage is burner's help text, from the code.
func usage(t *testing.T) string {
	src := read(t, "../internal/cli/cli.go")
	i := strings.Index(src, "const usage = `")
	if i < 0 {
		t.Fatal("no usage text in internal/cli/cli.go")
	}
	rest := src[i+len("const usage = `"):]
	return rest[:strings.Index(rest, "`")]
}

// The commands: each one of the help text has its section in commands.md, and
// each section is a command.
func TestCommands(t *testing.T) {
	inCode := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^  burner ([a-z]+)(?: ([a-z]+ \| [a-z]+))?`).FindAllStringSubmatch(usage(t), -1) {
		if m[2] == "" {
			inCode[m[1]] = true
			continue
		}
		for _, sub := range strings.Split(m[2], " | ") {
			inCode[m[1]+" "+sub] = true
		}
	}
	inCode["help"] = true
	page := read(t, "commands.md")
	inPage := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^## (.+)$`).FindAllStringSubmatch(page, -1) {
		for _, c := range strings.Split(m[1], ", ") {
			if !strings.HasPrefix(c, "burner ") {
				t.Errorf("commands.md: the section %q isn't a command", m[1])
				continue
			}
			inPage[strings.TrimPrefix(c, "burner ")] = true
		}
	}
	for _, c := range keys(inCode) {
		if !inPage[c] {
			t.Errorf("commands.md has no section for burner %s", c)
		}
	}
	for _, c := range keys(inPage) {
		if !inCode[c] {
			t.Errorf("commands.md has a section for burner %s, which the code doesn't have", c)
		}
	}
}

// The flags: each flag the code takes is in commands.md, and each flag there is
// one the code takes.
func TestFlags(t *testing.T) {
	flagRE := regexp.MustCompile(`(?:^|[\s\[\(|"` + "`" + `])(--[a-z][a-z-]*|-[a-z])\b`)
	inCode := map[string]bool{}
	for _, m := range flagRE.FindAllStringSubmatch(usage(t), -1) {
		inCode[m[1]] = true
	}
	// And the flags the commands read that the help text doesn't show: each a
	// string of its own in the code.
	cli := code(t, "../internal/cli")
	for _, m := range regexp.MustCompile(`"(--[a-z][a-z-]*|-[a-z])"`).FindAllStringSubmatch(cli, -1) {
		inCode[m[1]] = true
	}
	// add's and remove's flags, by the names parse is given, and each case
	// of its switch.
	for _, m := range regexp.MustCompile(`parse\(args((?:, "[a-z-]+")+)\)`).FindAllStringSubmatch(cli, -1) {
		for _, n := range regexp.MustCompile(`"([a-z-]+)"`).FindAllStringSubmatch(m[1], -1) {
			inCode["--"+n[1]] = true
		}
	}
	parse := cli[strings.Index(cli, "func parse("):]
	parse = parse[:strings.Index(parse, "\n}\n")]
	for _, m := range regexp.MustCompile(`case ((?:"[a-z-]+",? ?)+):`).FindAllStringSubmatch(parse, -1) {
		for _, n := range regexp.MustCompile(`"([a-z-]+)"`).FindAllStringSubmatch(m[1], -1) {
			inCode["--"+n[1]] = true
		}
	}
	delete(inCode, "-h") // burner help's other spelling
	page := read(t, "commands.md")
	inPage := map[string]bool{}
	for _, m := range flagRE.FindAllStringSubmatch(page, -1) {
		inPage[m[1]] = true
	}
	for _, f := range keys(inCode) {
		if !inPage[f] && f != "--help" {
			t.Errorf("commands.md doesn't mention %s", f)
		}
	}
	for _, f := range keys(inPage) {
		if !inCode[f] {
			t.Errorf("commands.md mentions %s, which burner doesn't take", f)
		}
	}
}

// allowed is the keys config.go accepts in a file: the first list is
// config.toml's, the second repos.toml's.
func allowed(t *testing.T) (settings, repos []string) {
	src := read(t, "../internal/config/config.go")
	ms := regexp.MustCompile(`allowed := \[\]string\{([^}]*)\}`).FindAllStringSubmatch(src, -1)
	if len(ms) != 2 {
		t.Fatalf("config.go has %d lists of allowed keys, not 2", len(ms))
	}
	parse := func(s string) []string {
		var out []string
		for _, m := range regexp.MustCompile(`"([a-z.-]+)"`).FindAllStringSubmatch(s, -1) {
			if strings.Contains(m[1], ".") {
				out = append(out, m[1])
			}
		}
		return out
	}
	return parse(ms[0][1]), parse(ms[1][1])
}

// The keys of config.toml and repos.toml: each one is in configuration.md, and
// each one there is a key burner reads.
func TestConfigKeys(t *testing.T) {
	settings, repos := allowed(t)
	page := read(t, "configuration.md")
	inPage := map[string]bool{}
	for _, m := range regexp.MustCompile("`((?:pools|templates|disk|container|attention|repo)\\.[a-z-]+)`").FindAllStringSubmatch(page, -1) {
		inPage[m[1]] = true
	}
	inCode := set(append(settings, repos...)...)
	for _, k := range keys(inCode) {
		if !inPage[k] {
			t.Errorf("configuration.md doesn't list the key %s", k)
		}
	}
	for _, k := range keys(inPage) {
		if !inCode[k] {
			t.Errorf("configuration.md lists %s, which burner doesn't read", k)
		}
	}
}

// The example files on the configuration page are files burner takes.
func TestConfigExamples(t *testing.T) {
	page := read(t, "configuration.md")
	blocks := regexp.MustCompile("(?s)```toml\n(.*?)```").FindAllStringSubmatch(page, -1)
	if len(blocks) != 2 {
		t.Fatalf("configuration.md has %d toml examples, not 2", len(blocks))
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, config.SettingsFile), []byte(blocks[0][1]), 0o600)
	os.WriteFile(filepath.Join(dir, config.ReposFile), []byte(blocks[1][1]), 0o600)
	s, err := config.LoadSettings(fsys.OS{}, dir)
	if err != nil {
		t.Fatalf("the config.toml example: %v", err)
	}
	if s.Pools.Size(config.EnvMacOS) != 1 || s.Templates.Name(config.EnvMacOS) == "" {
		t.Fatalf("the config.toml example read as %+v", s)
	}
	if _, err := config.LoadServed(fsys.OS{}, dir); err != nil {
		t.Fatalf("the repos.toml example: %v", err)
	}
}

// The defaults the configuration page states are the code's.
func TestConfigDefaults(t *testing.T) {
	page := read(t, "configuration.md")
	for key, want := range map[string]int{
		"pools.containers": config.DefaultContainers, "pools.linux-vm": config.DefaultLinuxVMs, "pools.macos": config.DefaultMacOSVMs,
		"disk.containers": config.DefaultDiskContainers, "disk.linux-vm": config.DefaultDiskLinuxVMs, "disk.macos": config.DefaultDiskMacOSVMs,
	} {
		re := regexp.MustCompile("\\| `" + regexp.QuoteMeta(key) + "` \\| ([0-9]+) \\|")
		m := re.FindStringSubmatch(page)
		if m == nil || m[1] != itoa(want) {
			t.Errorf("configuration.md: %s's default should be %d (%v)", key, want, m)
		}
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}

// The attention list: each item the code raises has its section in
// troubleshooting.md, and each section there is one burner raises.
func TestAttentionItems(t *testing.T) {
	src := code(t, "../internal/engine", "../internal/serve", "../internal/attention")
	inCode := map[string]bool{}
	for _, m := range regexp.MustCompile(`[rR]aise\("([a-z-]+)"`).FindAllStringSubmatch(src, -1) {
		inCode[m[1]] = true
	}
	// Keys made of a prefix and a name: "ready:" + the environment.
	for _, m := range regexp.MustCompile(`(?:[rR]aise\(|:= |, )"([a-z-]+):"\s*\+`).FindAllStringSubmatch(src, -1) {
		inCode[m[1]+":"] = true
	}
	page := read(t, "troubleshooting.md")
	section := page[strings.Index(page, "## The attention list"):]
	section = section[:strings.Index(section[3:], "\n## ")+3]
	inPage := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^### (.+)$`).FindAllStringSubmatch(section, -1) {
		for _, k := range strings.Split(m[1], ", ") {
			if i := strings.Index(k, ":"); i >= 0 {
				k = k[:i+1]
			}
			inPage[k] = true
		}
	}
	for _, k := range keys(inCode) {
		if !inPage[k] {
			t.Errorf("troubleshooting.md has no section for the attention item %s", k)
		}
	}
	for _, k := range keys(inPage) {
		if !inCode[k] {
			t.Errorf("troubleshooting.md has a section for %s, which burner never raises", k)
		}
	}
}

// doctor: each line it prints is in troubleshooting.md, by its name.
func TestDoctorLines(t *testing.T) {
	src := code(t, "../internal/serve", "../internal/cli")
	inCode := map[string]bool{}
	for _, m := range regexp.MustCompile(`add\("([a-z-]+(?: [a-z-]+)?) ?"`).FindAllStringSubmatch(src, -1) {
		inCode[m[1]] = true
	}
	for _, n := range []string{"burner run", "service", "binary", "attention"} {
		if !strings.Contains(src, `Name: "`+n+`"`) {
			t.Errorf("doctor no longer has the line %q: fix this test and the page", n)
		}
		inCode[n] = true
	}
	page := read(t, "troubleshooting.md")
	section := page[strings.Index(page, "## burner doctor"):]
	for _, n := range keys(inCode) {
		if n == "repo" {
			n = "repo octo/demo"
		}
		if !strings.Contains(section, "`"+n+"`") && !strings.Contains(section, "`"+n+" ") {
			t.Errorf("troubleshooting.md's doctor section doesn't name the line %q", n)
		}
	}
	// And each line of the page's table is one doctor has.
	table := section[:strings.Index(section, "\n## ")]
	for _, m := range regexp.MustCompile("(?m)^\\| `([a-z -]+?)(?: octo/demo)?(?: [a-z-]+)?` \\|").FindAllStringSubmatch(table, -1) {
		n := m[1]
		if strings.HasPrefix(m[0], "| `repo ") {
			n = "repo"
		}
		if !inCode[n] {
			t.Errorf("troubleshooting.md's doctor table has the line %q, which doctor doesn't print", n)
		}
	}
}

// slug is GitHub's anchor for a heading.
func slug(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	var b strings.Builder
	for _, r := range h {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		case r == ' ':
			b.WriteRune('-')
		}
	}
	return b.String()
}

func anchors(t *testing.T, path string) map[string]bool {
	out := map[string]bool{}
	text := read(t, path)
	inCode := false
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(l, "```") {
			inCode = !inCode
		}
		if !inCode && strings.HasPrefix(l, "#") {
			out[slug(strings.TrimLeft(l, "#"))] = true
		}
	}
	return out
}

// Every link from a page to a page, a heading or a file leads somewhere.
func TestLinks(t *testing.T) {
	pages, _ := filepath.Glob("*.md")
	for _, p := range []string{"../README.md", "../CONTRIBUTING.md", "../SECURITY.md", "../CHANGELOG.md"} {
		pages = append(pages, p)
	}
	linkRE := regexp.MustCompile(`\]\(([^)\s]+)\)|(?:src|srcset)="([^"]+)"`)
	checked := 0
	for _, p := range pages {
		text := read(t, p)
		for _, m := range linkRE.FindAllStringSubmatch(text, -1) {
			target := m[1] + m[2]
			if strings.Contains(target, "://") || strings.HasPrefix(target, "mailto:") {
				continue
			}
			file, anchor, _ := strings.Cut(target, "#")
			dest := p
			if file != "" {
				dest = filepath.Join(filepath.Dir(p), file)
			}
			if _, err := os.Stat(dest); err != nil {
				t.Errorf("%s: the link %s leads nowhere", p, target)
				continue
			}
			if anchor != "" && !anchors(t, dest)[anchor] {
				t.Errorf("%s: the link %s names a heading %s doesn't have", p, target, dest)
			}
			checked++
		}
	}
	if checked < 30 {
		t.Fatalf("only %d links checked: the test reads the pages wrong", checked)
	}
}

// Every page is linked from the README.
func TestEveryPageLinked(t *testing.T) {
	readme := read(t, "../README.md")
	pages, _ := filepath.Glob("*.md")
	for _, p := range pages {
		if !strings.Contains(readme, "(docs/"+p+")") {
			t.Errorf("the README doesn't link docs/%s", p)
		}
	}
	if !slices.Contains(pages, "getting-started.md") {
		t.Fatal("no getting-started page")
	}
}

// Nothing private in the pages: the examples' names only.
func TestNoPrivateNames(t *testing.T) {
	pages, _ := filepath.Glob("*.md")
	pages = append(pages, "../README.md", "../CONTRIBUTING.md", "../SECURITY.md", "../CHANGELOG.md")
	bad := regexp.MustCompile(`/Users/[a-z]+[0-9]*/|/home/[a-z]+/`)
	for _, p := range pages {
		for _, m := range bad.FindAllString(read(t, p), -1) {
			if m != "/Users/you/" && m != "/home/you/" {
				t.Errorf("%s: a path of a real machine, %s", p, m)
			}
		}
	}
}
