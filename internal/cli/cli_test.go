package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/burner-ci/burner/internal/config"
	"github.com/burner-ci/burner/internal/forge"
	"github.com/burner-ci/burner/internal/fsys"
)

// fakeChecker is GitHub: repositories by ID, and which ID each name leads to now.
type fakeChecker struct {
	repos map[int64]forge.RepoInfo
	names map[string]int64 // lower-case owner/name -> ID
	down  bool
	calls int
}

func (f *fakeChecker) Check(_ context.Context, r forge.Repo) (forge.RepoInfo, error) {
	f.calls++
	if f.down {
		return forge.RepoInfo{}, errors.New("fake: GitHub can't be reached")
	}
	id, ok := f.names[strings.ToLower(r.String())]
	if !ok {
		return forge.RepoInfo{}, forge.ErrNoRepo
	}
	return f.repos[id], nil
}

func (f *fakeChecker) put(id int64, name string, info forge.RepoInfo) {
	info.ID = id
	info.Repo, _ = forge.ParseRepo(name)
	f.repos[id] = info
	f.names[strings.ToLower(name)] = id
}

// rename is GitHub renaming a repository: the old name still leads to it.
func (f *fakeChecker) rename(id int64, to string) {
	info := f.repos[id]
	f.put(id, to, info)
}

type env struct {
	t      *testing.T
	dir    string
	gh     *fakeChecker
	remote string
	goos   string
	goarch string
}

var (
	private = forge.RepoInfo{Visibility: forge.Private, Admin: true, ActionsEnabled: true}
	public  = forge.RepoInfo{Visibility: forge.Public, Admin: true, ActionsEnabled: true,
		ApprovalForAllOutside: true, ApprovalSetting: "all_external_contributors"}
	loose = forge.RepoInfo{Visibility: forge.Public, Admin: true, ActionsEnabled: true,
		ApprovalSetting: "first_time_contributors"}
)

func newEnv(t *testing.T) *env {
	gh := &fakeChecker{repos: map[int64]forge.RepoInfo{}, names: map[string]int64{}}
	gh.put(10, "Octo/Demo", private)
	gh.put(20, "octo/open", public)
	gh.put(30, "octo/loose", loose)
	return &env{t: t, dir: filepath.Join(t.TempDir(), "burner"), gh: gh,
		remote: "git@github.com:octo/demo.git", goos: "darwin", goarch: "arm64"}
}

func (e *env) run(args ...string) (code int, stdout, stderr string) {
	var out, errOut bytes.Buffer
	code = Run(context.Background(), args, Deps{
		ConfigDir: e.dir, FS: fsys.OS{}, GitHub: e.gh,
		Remote: func(context.Context) (string, error) {
			if e.remote == "" {
				return "", errors.New("no origin")
			}
			return e.remote, nil
		},
		GOOS: e.goos, GOARCH: e.goarch, Stdout: &out, Stderr: &errOut, Version: "test",
	})
	return code, out.String(), errOut.String()
}

// must runs a command that must exit with code, and returns its output.
func (e *env) must(code int, args ...string) (stdout, stderr string) {
	e.t.Helper()
	got, out, errOut := e.run(args...)
	if got != code {
		e.t.Fatalf("%v: exit %d, want %d\nstdout: %s\nstderr: %s", args, got, code, out, errOut)
	}
	return out, errOut
}

func (e *env) served() *config.Served {
	e.t.Helper()
	s, err := config.LoadServed(fsys.OS{}, e.dir)
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

func TestAddFromCheckout(t *testing.T) {
	e := newEnv(t)
	out, _ := e.must(0, "add")
	s := e.served()
	if len(s.Repos) != 1 || s.Repos[0].Name != "Octo/Demo" || s.Repos[0].ID != 10 || s.Repos[0].Envs[0] != "linux" || s.Repos[0].Public {
		t.Fatalf("%+v", s.Repos)
	}
	if !strings.Contains(out, "[self-hosted, Linux, ARM64, burner-linux]") {
		t.Fatalf("no labels in:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(e.dir, config.SettingsFile)); err == nil {
		t.Fatal("add wrote config.toml")
	}
}

func TestAddTwiceMergesEnvironments(t *testing.T) {
	e := newEnv(t)
	e.must(0, "add", "octo/demo")
	e.must(2, "--env", "macos,linux-vm", "add") // flags before the command are not flags
	out, _ := e.must(0, "add", "--env", "macos,linux-vm", "OCTO/demo")
	s := e.served()
	if len(s.Repos) != 1 || strings.Join(s.Repos[0].Envs, ",") != "linux,linux-vm,macos" {
		t.Fatalf("%+v", s.Repos)
	}
	if !strings.Contains(out, "Already served") || !strings.Contains(out, "[self-hosted, macOS, ARM64, burner-macos]") {
		t.Fatal(out)
	}
}

func TestAddPublic(t *testing.T) {
	e := newEnv(t)
	_, errOut := e.must(1, "add", "octo/open")
	if !strings.Contains(errOut, "--public") {
		t.Fatal(errOut)
	}
	if _, err := os.Stat(filepath.Join(e.dir, config.ReposFile)); err == nil {
		t.Fatal("a refused add wrote repos.toml")
	}
	_, errOut = e.must(1, "add", "--public", "octo/loose")
	if !strings.Contains(errOut, "first_time_contributors") || !strings.Contains(errOut, "Require approval") {
		t.Fatal(errOut)
	}
	out, _ := e.must(0, "add", "octo/open", "--public")
	if !strings.Contains(out, "approving one runs it here") {
		t.Fatal(out)
	}
	// A later add without --public: the opt-in, once given, stays and admits it.
	e.must(0, "add", "octo/open", "--env", "macos")
	if s := e.served(); !s.Repos[0].Public || strings.Join(s.Repos[0].Envs, ",") != "linux,macos" {
		t.Fatalf("%+v", s.Repos)
	}
}

// A renamed repository is the same entry: found by its ID, its name updated.
func TestRename(t *testing.T) {
	e := newEnv(t)
	e.must(0, "add", "octo/demo")
	e.gh.rename(10, "octo/renamed")
	out, _ := e.must(0, "add", "octo/demo", "--env", "macos") // by the old name, which GitHub redirects
	if !strings.Contains(out, "renamed Octo/Demo to octo/renamed") {
		t.Fatal(out)
	}
	s := e.served()
	if len(s.Repos) != 1 || s.Repos[0].Name != "octo/renamed" || s.Repos[0].ID != 10 || len(s.Repos[0].Envs) != 2 {
		t.Fatalf("%+v", s.Repos)
	}
	e.must(0, "remove", "octo/renamed")
	if s := e.served(); len(s.Repos) != 0 {
		t.Fatalf("%+v", s.Repos)
	}
}

// A name served here that GitHub now gives to another repository.
func TestNameNowAnotherRepository(t *testing.T) {
	e := newEnv(t)
	e.must(0, "add", "octo/demo")
	delete(e.gh.names, "octo/demo")
	e.gh.put(99, "octo/demo", private) // the old one deleted, a new one with its name
	_, errOut := e.must(1, "add", "octo/demo", "--env", "macos")
	if !strings.Contains(errOut, "repository 10") || !strings.Contains(errOut, "repository 99") {
		t.Fatal(errOut)
	}
	if s := e.served(); s.Repos[0].ID != 10 || len(s.Repos[0].Envs) != 1 {
		t.Fatalf("changed: %+v", s.Repos)
	}
	out, _ := e.must(0, "remove", "octo/demo")
	if !strings.Contains(out, "repository 10") {
		t.Fatal(out)
	}
	e.must(0, "add", "octo/demo")
	if s := e.served(); s.Repos[0].ID != 99 {
		t.Fatalf("%+v", s.Repos)
	}
}

// remove when GitHub has no such repo any more, or can't be asked: by the name
// last seen. Removing serves less, never more.
func TestRemoveWithoutGitHub(t *testing.T) {
	e := newEnv(t)
	e.must(0, "add", "octo/demo")
	e.must(0, "add", "octo/open", "--public")
	delete(e.gh.names, "octo/demo")
	out, _ := e.must(0, "remove", "octo/demo")
	if !strings.Contains(out, "no repository of that name now") {
		t.Fatal(out)
	}
	e.gh.down = true
	out, _ = e.must(0, "remove", "octo/open")
	if !strings.Contains(out, "couldn't be asked") {
		t.Fatal(out)
	}
	if s := e.served(); len(s.Repos) != 0 {
		t.Fatalf("%+v", s.Repos)
	}
	e.must(1, "remove", "octo/open")
}

func TestAddRefusals(t *testing.T) {
	e := newEnv(t)
	for _, c := range []struct {
		args []string
		code int
		text string
	}{
		{[]string{"add", "octo/missing"}, 1, "no such repository"},
		{[]string{"add", "--env", "windows"}, 2, "unknown environment"},
		{[]string{"add", "--env"}, 2, "needs a value"},
		{[]string{"add", "--env="}, 2, "needs a value"},
		{[]string{"add", "--env", ""}, 2, "needs a value"},
		{[]string{"add", "--env", ",linux"}, 2, "empty name"},
		{[]string{"add", "--env", "--public"}, 2, "needs a value"},
		{[]string{"add", "-public"}, 2, "unknown flag"},
		{[]string{"add", "---public"}, 2, "unknown flag"},
		{[]string{"add", "--public=yes"}, 2, "no value"},
		{[]string{"add", "--colour"}, 2, "unknown flag"},
		{[]string{"add", "-"}, 2, "unknown flag"},
		{[]string{"add", "a/b", "c/d"}, 2, "one repository"},
		{[]string{"add", "not-a-repo"}, 1, "owner/name"},
		{[]string{"remove", "--env", "linux"}, 2, "unknown flag"},
	} {
		code, _, errOut := e.run(c.args...)
		if code != c.code || !strings.Contains(errOut, c.text) {
			t.Errorf("%v: %d %s", c.args, code, errOut)
		}
	}
	e.goos, e.goarch = "linux", "amd64"
	for _, env := range []string{"macos", "linux-vm"} {
		e.must(1, "add", "--env", env)
	}
	e.goos, e.goarch = "darwin", "amd64"
	e.must(1, "add", "--env", "macos")
	e.goos, e.goarch = "linux", "amd64"
	e.remote = "https://gitlab.com/octo/demo.git"
	if _, errOut := e.must(1, "add"); !strings.Contains(errOut, "github.com") {
		t.Errorf("non-GitHub origin: %s", errOut)
	}
	e.remote = ""
	if _, errOut := e.must(1, "add"); !strings.Contains(errOut, "no origin") {
		t.Errorf("no origin: %s", errOut)
	}
	if _, err := os.Stat(filepath.Join(e.dir, config.ReposFile)); err == nil {
		t.Fatal("a refused add wrote repos.toml")
	}
	e.remote = "https://github.com/octo/demo"
	if out, _ := e.must(0, "add"); !strings.Contains(out, "[self-hosted, Linux, X64, burner-linux]") {
		t.Fatalf("on a Linux host: %s", out)
	}
}

// An unusable config.toml or repos.toml: add, remove and list change nothing,
// ask nothing, and say which file and line.
func TestUnusableFiles(t *testing.T) {
	for _, c := range []struct{ file, content, line string }{
		{config.SettingsFile, "format = 1\n[pools]\nmacos = 9\n", "line 3"},
		{config.ReposFile, "format = 1\n[[repo]]\nname = \"octo/demo\"\nid = 10\nenvs = [\"windows\"]\n", "line 2"},
	} {
		e := newEnv(t)
		os.MkdirAll(e.dir, 0o700)
		path := filepath.Join(e.dir, c.file)
		os.WriteFile(path, []byte(c.content), 0o600)
		for _, args := range [][]string{{"add", "octo/demo"}, {"remove", "octo/demo"}, {"list"}} {
			_, errOut := e.must(1, args...)
			if !strings.Contains(errOut, path+", "+c.line) || !strings.Contains(errOut, "can't be used") {
				t.Errorf("%s %v: %s", c.file, args, errOut)
			}
		}
		if e.gh.calls != 0 {
			t.Fatalf("%s: GitHub was asked with an unusable file", c.file)
		}
		if after, _ := os.ReadFile(path); string(after) != c.content {
			t.Fatalf("%s: written over", c.file)
		}
	}
}

func TestListAndRemove(t *testing.T) {
	e := newEnv(t)
	if out, _ := e.must(0, "list"); !strings.Contains(out, "No repository") {
		t.Fatal(out)
	}
	e.must(0, "add", "octo/demo", "--env", "linux,macos")
	e.must(0, "add", "octo/open", "--public")
	out, _ := e.must(0, "list")
	if !strings.Contains(out, "Octo/Demo  linux, macos") || !strings.Contains(out, "octo/open  linux  (public allowed)") {
		t.Fatalf("list:\n%s", out)
	}
	if _, errOut := e.must(1, "remove", "octo/nope"); !strings.Contains(errOut, "isn't served") {
		t.Fatal(errOut)
	}
	if out, _ := e.must(0, "remove"); !strings.Contains(out, "Octo/Demo") { // from the checkout
		t.Fatal(out)
	}
	if s := e.served(); len(s.Repos) != 1 || s.Repos[0].Name != "octo/open" {
		t.Fatalf("%+v", s.Repos)
	}
	e.must(2, "list", "x")
}

func TestUsage(t *testing.T) {
	e := newEnv(t)
	e.must(2)
	if _, errOut := e.must(2, "frobnicate"); !strings.Contains(errOut, "unknown command") {
		t.Fatal(errOut)
	}
	if out, _ := e.must(0, "version"); out != "burner test\n" {
		t.Fatal(out)
	}
	e.must(0, "help")
}
