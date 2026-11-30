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
	repos   map[int64]forge.RepoInfo
	names   map[string]int64 // lower-case owner/name -> ID
	down    bool
	err     error  // returned by the next Check
	onCheck func() // runs during the next Check
	calls   int
}

func (f *fakeChecker) Check(_ context.Context, r forge.Repo) (forge.RepoInfo, error) {
	f.calls++
	if h := f.onCheck; h != nil {
		f.onCheck = nil
		h()
	}
	if err := f.err; err != nil {
		f.err = nil
		return forge.RepoInfo{}, err
	}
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
	// answer is what the person types when asked; asked counts the
	// questions; noTerminal: there is nobody to ask.
	answer     string
	asked      []string
	noTerminal bool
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
		Ask: func(q string) (string, bool) {
			e.asked = append(e.asked, q)
			return e.answer, !e.noTerminal
		},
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
	out, _ := e.must(0, "add", "--env", "macos,linux-vm", "OCTO/demo", "--allow-local-network")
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
	e.must(0, "add", "octo/open", "--env", "macos", "--allow-local-network")
	if s := e.served(); !s.Repos[0].Public || strings.Join(s.Repos[0].Envs, ",") != "linux,macos" {
		t.Fatalf("%+v", s.Repos)
	}
}

// A renamed repository is the same entry: found by its ID, its name updated.
func TestRename(t *testing.T) {
	e := newEnv(t)
	e.must(0, "add", "octo/demo")
	e.gh.rename(10, "octo/renamed")
	out, _ := e.must(0, "add", "octo/demo", "--env", "macos", "--allow-local-network") // by the old name, which GitHub redirects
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

// remove by the new name of a renamed repository, before any add updated it:
// found by its ID.
func TestRemoveByNewName(t *testing.T) {
	e := newEnv(t)
	e.must(0, "add", "octo/demo")
	e.gh.rename(10, "octo/renamed")
	out, _ := e.must(0, "remove", "octo/renamed")
	if !strings.Contains(out, "repository 10, listed as Octo/Demo") {
		t.Fatal(out)
	}
	if s := e.served(); len(s.Repos) != 0 {
		t.Fatalf("%+v", s.Repos)
	}
}

// A name served here that GitHub now gives to another repository: nothing is
// taken by the name; the entry is named by its ID.
func TestNameNowAnotherRepository(t *testing.T) {
	e := newEnv(t)
	e.must(0, "add", "octo/demo")
	delete(e.gh.names, "octo/demo")
	e.gh.put(99, "octo/demo", private) // the old one deleted, a new one with its name
	_, errOut := e.must(1, "add", "octo/demo", "--env", "macos")
	if !strings.Contains(errOut, "repository 10") || !strings.Contains(errOut, "repository 99") || !strings.Contains(errOut, "--id 10") {
		t.Fatal(errOut)
	}
	_, errOut = e.must(1, "remove", "octo/demo")
	if !strings.Contains(errOut, "--id 10") {
		t.Fatal(errOut)
	}
	if s := e.served(); len(s.Repos) != 1 || s.Repos[0].ID != 10 || len(s.Repos[0].Envs) != 1 {
		t.Fatalf("changed: %+v", s.Repos)
	}
	out, _ := e.must(0, "remove", "--id", "10")
	if !strings.Contains(out, "Octo/Demo (repository 10)") {
		t.Fatal(out)
	}
	e.must(0, "add", "octo/demo")
	if s := e.served(); s.Repos[0].ID != 99 {
		t.Fatalf("%+v", s.Repos)
	}
}

// Two entries, one repo deleted and the other renamed into its name: the
// remedy given leads to the dead entry, and the live one keeps its settings.
func TestRenamedIntoADeletedOnesName(t *testing.T) {
	e := newEnv(t)
	e.gh.put(1, "o/a", private)
	e.gh.put(2, "o/b", private)
	e.must(0, "add", "o/a", "--env", "linux,macos", "--allow-local-network")
	e.must(0, "add", "o/b")
	delete(e.gh.repos, 2)
	delete(e.gh.names, "o/b")
	e.gh.rename(1, "o/b")
	_, errOut := e.must(1, "add", "o/b")
	if !strings.Contains(errOut, "burner remove --id 2") {
		t.Fatal(errOut)
	}
	e.must(0, "remove", "--id", "2")
	out, _ := e.must(0, "add", "o/b")
	if !strings.Contains(out, "renamed o/a to o/b") {
		t.Fatal(out)
	}
	if s := e.served(); len(s.Repos) != 1 || s.Repos[0].ID != 1 || len(s.Repos[0].Envs) != 2 {
		t.Fatalf("%+v", s.Repos)
	}
}

// One entry is listed under the name, and GitHub gives the name to another
// entry's repository: remove refuses rather than guess which is meant.
func TestRemoveWhenNameAndIDDisagree(t *testing.T) {
	e := newEnv(t)
	e.gh.put(1, "o/x", private)
	e.gh.put(2, "o/y", private)
	e.must(0, "add", "o/x")
	e.must(0, "add", "o/y")
	e.gh.rename(1, "o/z")
	e.gh.rename(2, "o/x") // repo 2 now has the name listed for repo 1
	_, errOut := e.must(1, "remove", "o/x")
	if !strings.Contains(errOut, "Nothing was removed") || !strings.Contains(errOut, "--id") {
		t.Fatal(errOut)
	}
	if s := e.served(); len(s.Repos) != 2 {
		t.Fatalf("%+v", s.Repos)
	}
}

// remove when GitHub has no repo of that name: the entry listed under it.
// When GitHub can't be asked, or the asking is cancelled: nothing.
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
	if _, errOut := e.must(1, "remove", "octo/open"); !strings.Contains(errOut, "Nothing was removed") {
		t.Fatal(errOut)
	}
	e.gh.down = false
	e.gh.err = context.Canceled // Ctrl-C while asking
	e.must(1, "remove", "octo/open")
	if s := e.served(); len(s.Repos) != 1 {
		t.Fatalf("removed without an answer: %+v", s.Repos)
	}
	e.gh.down = true
	e.must(0, "remove", "--id", "20") // by ID, GitHub not asked
	if s := e.served(); len(s.Repos) != 0 {
		t.Fatalf("%+v", s.Repos)
	}
	e.must(1, "remove", "--id", "20")
}

// Another add, in another shell, writes a conflicting entry while this one asks
// GitHub: the check under the lock refuses, and nothing is written.
func TestNameTakenWhileAsking(t *testing.T) {
	e := newEnv(t)
	e.gh.onCheck = func() {
		config.UpdateServed(fsys.OS{}, e.dir, func(s *config.Served) error {
			s.Repos = append(s.Repos, config.Repo{Name: "Octo/Demo", ID: 77, Forge: "github", Envs: []string{"linux"}})
			return nil
		})
	}
	_, errOut := e.must(1, "add", "octo/demo")
	if !strings.Contains(errOut, "repository 77") {
		t.Fatal(errOut)
	}
	if s := e.served(); len(s.Repos) != 1 || s.Repos[0].ID != 77 {
		t.Fatalf("%+v", s.Repos)
	}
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
		{[]string{"add", ""}, 2, "empty"},
		{[]string{"remove", ""}, 2, "empty"},
		{[]string{"remove", "--id", "x"}, 2, "not a repository ID"},
		{[]string{"remove", "--id", "0"}, 2, "not a repository ID"},
		{[]string{"remove", "--id"}, 2, "needs a repository ID"},
		{[]string{"remove", "--id", "5", "octo/demo"}, 2, "not both"},
		{[]string{"remove", "--id", "5", "--id", "6"}, 2, "one --id"},
		{[]string{"add", "--id", "5"}, 2, "unknown flag"},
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
	e.must(0, "add", "octo/demo", "--env", "linux,macos", "--allow-local-network")
	e.must(0, "add", "octo/open", "--public")
	out, _ := e.must(0, "list")
	if !strings.Contains(out, "Octo/Demo  linux, macos  (id 10)") || !strings.Contains(out, "octo/open  linux  (id 20, public allowed)") {
		t.Fatalf("list:\n%s", out)
	}
	if _, errOut := e.must(1, "remove", "octo/nope"); !strings.Contains(errOut, "isn't served") {
		t.Fatal(errOut)
	}
	if out, _ := e.must(0, "remove"); !strings.Contains(out, "octo/demo (repository 10") { // from the checkout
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

// A public repo's opt-in that goes, with its entry, while an add without
// --public waits on GitHub: the add is admitted on what the file holds when it
// writes, and refused.
func TestAddAdmitsUnderTheLock(t *testing.T) {
	e := newEnv(t)
	e.must(0, "add", "octo/open", "--public")
	e.gh.onCheck = func() { e.must(0, "remove", "octo/open") } // another shell, meanwhile
	_, errOut := e.must(1, "add", "octo/open")
	if !strings.Contains(errOut, "--public") {
		t.Fatalf("refused, but not for the opt-in: %s", errOut)
	}
	if s := e.served(); s.FindID("github", 20) >= 0 {
		t.Fatalf("served again without its opt-in: %+v", s.Repos)
	}
}

// burner run calls the engine; it takes no arguments.
func TestRunCommand(t *testing.T) {
	called := 0
	var out, errOut bytes.Buffer
	d := Deps{ConfigDir: t.TempDir(), FS: fsys.OS{}, Stdout: &out, Stderr: &errOut,
		Serve: func(context.Context) error { called++; return nil }}
	if code := Run(context.Background(), []string{"run"}, d); code != 0 || called != 1 {
		t.Fatalf("exit %d, called %d: %s", code, called, errOut.String())
	}
	if code := Run(context.Background(), []string{"run", "x"}, d); code != 2 || called != 1 {
		t.Fatalf("with an argument: exit %d", code)
	}
	d.Serve = func(context.Context) error { return errors.New("no docker") }
	if code := Run(context.Background(), []string{"run"}, d); code != 1 || !strings.Contains(errOut.String(), "no docker") {
		t.Fatalf("a failing run: exit %d: %s", code, errOut.String())
	}
}

// A VM job's network can't be kept to the internet: add says what such a job
// reaches, and serves a repository on a VM only on an explicit yes (section
// 10).
func TestAddVMAsksForAYes(t *testing.T) {
	e := newEnv(t)
	// Nobody to ask, and no flag: nothing is added, and the words are said.
	e.noTerminal = true
	out, errOut := e.must(1, "add", "octo/demo", "--env", "linux,macos")
	if !strings.Contains(out, "your local network") || !strings.Contains(out, "this Mac's own services") ||
		!strings.Contains(errOut, "--allow-local-network") {
		t.Fatalf("stdout: %s\nstderr: %s", out, errOut)
	}
	if len(e.served().Repos) != 0 {
		t.Fatal("added without a yes")
	}
	// Asked, and anything but yes is a no.
	e.noTerminal = false
	for _, no := range []string{"", "y", "no", "YES", "yes please"} {
		e.answer = no
		if _, errOut := e.must(1, "add", "octo/demo", "--env", "macos"); !strings.Contains(errOut, "wasn't a yes") {
			t.Fatalf("%q: %s", no, errOut)
		}
	}
	if len(e.served().Repos) != 0 {
		t.Fatal("added without a yes")
	}
	// A container environment asks nothing.
	e.asked = nil
	e.must(0, "add", "octo/demo")
	if len(e.asked) != 0 || e.served().Repos[0].LocalNetwork {
		t.Fatalf("asked %v for linux, or agreed by itself", e.asked)
	}
	// Yes: served, and the yes is kept with the repository.
	e.answer = "yes"
	out, _ = e.must(0, "add", "octo/demo", "--env", "linux-vm")
	if len(e.asked) != 1 || !strings.Contains(e.asked[0], "Octo/Demo on linux-vm") || !strings.Contains(out, "A linux-vm job runs in a VM") {
		t.Fatalf("asked %v\n%s", e.asked, out)
	}
	if r := e.served().Repos[0]; !r.LocalNetwork || strings.Join(r.Envs, ",") != "linux,linux-vm" {
		t.Fatalf("%+v", r)
	}
	// Given once, it isn't asked again for that repository; another one is.
	e.asked, e.answer = nil, "no"
	out, _ = e.must(0, "add", "octo/demo", "--env", "macos")
	if len(e.asked) != 0 || strings.Contains(out, "your local network") {
		t.Fatalf("asked again: %v", e.asked)
	}
	e.must(1, "add", "octo/open", "--public", "--env", "macos")
	// The flag is the yes, with nobody to ask.
	e.noTerminal = true
	e.must(0, "add", "octo/open", "--public", "--env", "macos", "--allow-local-network")
	if r := e.served().Repos[1]; !r.LocalNetwork {
		t.Fatalf("%+v", r)
	}
	e.must(2, "add", "octo/open", "--allow-local-network=yes")
}

// A VM environment whose template isn't named is added, and add says what is
// still to do.
func TestAddVMWithoutTemplate(t *testing.T) {
	e := newEnv(t)
	out, _ := e.must(0, "add", "octo/demo", "--env", "macos", "--allow-local-network")
	if !strings.Contains(out, "no macos template is named yet") || !strings.Contains(out, "[templates] macos") {
		t.Fatal(out)
	}
	os.MkdirAll(e.dir, 0o700)
	os.WriteFile(filepath.Join(e.dir, config.SettingsFile), []byte("format = 1\n[templates]\nmacos = \"golden\"\n"), 0o600)
	out, _ = e.must(0, "add", "octo/demo", "--env", "macos")
	if strings.Contains(out, "template is named yet") {
		t.Fatal(out)
	}
}
