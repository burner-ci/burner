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

type fakeChecker struct {
	repos map[string]forge.RepoInfo // by lower-case owner/name
	calls int
}

func (f *fakeChecker) Check(_ context.Context, r forge.Repo) (forge.RepoInfo, error) {
	f.calls++
	info, ok := f.repos[strings.ToLower(r.String())]
	if !ok {
		return forge.RepoInfo{}, forge.ErrNoRepo
	}
	return info, nil
}

type env struct {
	t      *testing.T
	path   string
	gh     *fakeChecker
	remote string
	goos   string
	goarch string
}

func newEnv(t *testing.T) *env {
	priv := forge.RepoInfo{Repo: forge.Repo{Owner: "Octo", Name: "Demo"}, Visibility: forge.Private, Admin: true, ActionsEnabled: true}
	pub := forge.RepoInfo{Repo: forge.Repo{Owner: "octo", Name: "open"}, Visibility: forge.Public, Admin: true,
		ActionsEnabled: true, ApprovalForAllOutside: true, ApprovalSetting: "all_external_contributors"}
	loose := pub
	loose.Repo.Name, loose.ApprovalForAllOutside, loose.ApprovalSetting = "loose", false, "first_time_contributors"
	return &env{t: t, path: filepath.Join(t.TempDir(), "burner", "config.toml"),
		gh:     &fakeChecker{repos: map[string]forge.RepoInfo{"octo/demo": priv, "octo/open": pub, "octo/loose": loose}},
		remote: "git@github.com:octo/demo.git", goos: "darwin", goarch: "arm64"}
}

func (e *env) run(args ...string) (code int, stdout, stderr string) {
	var out, errOut bytes.Buffer
	code = Run(context.Background(), args, Deps{
		ConfigPath: e.path, FS: fsys.OS{}, GitHub: e.gh,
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

func (e *env) config() *config.Config {
	e.t.Helper()
	c, err := config.Load(fsys.OS{}, e.path)
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

func TestAddFromCheckout(t *testing.T) {
	e := newEnv(t)
	code, out, errOut := e.run("add")
	if code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	c := e.config()
	if len(c.Repos) != 1 || c.Repos[0].Name != "Octo/Demo" || c.Repos[0].Envs[0] != "linux" || c.Repos[0].Public {
		t.Fatalf("%+v", c.Repos)
	}
	if !strings.Contains(out, "[self-hosted, Linux, ARM64, burner-linux]") {
		t.Fatalf("no labels in:\n%s", out)
	}
}

func TestAddTwiceMergesEnvironments(t *testing.T) {
	e := newEnv(t)
	e.run("add", "octo/demo")
	code, out, _ := e.run("--env", "macos,linux-vm", "add") // flags before the command are not flags
	if code != 2 {
		t.Fatalf("flag before the command: %d", code)
	}
	code, out, errOut := e.run("add", "--env", "macos,linux-vm", "OCTO/demo")
	if code != 0 {
		t.Fatal(errOut)
	}
	c := e.config()
	if len(c.Repos) != 1 || strings.Join(c.Repos[0].Envs, ",") != "linux,linux-vm,macos" {
		t.Fatalf("%+v", c.Repos)
	}
	if !strings.Contains(out, "Already served") || !strings.Contains(out, "[self-hosted, macOS, ARM64, burner-macos]") {
		t.Fatal(out)
	}
}

func TestAddPublic(t *testing.T) {
	e := newEnv(t)
	code, _, errOut := e.run("add", "octo/open")
	if code != 1 || !strings.Contains(errOut, "--public") {
		t.Fatalf("public without opt-in: %d %s", code, errOut)
	}
	if _, err := os.Stat(e.path); err == nil {
		t.Fatal("a refused add wrote the config")
	}
	code, _, errOut = e.run("add", "--public", "octo/loose")
	if code != 1 || !strings.Contains(errOut, "first_time_contributors") || !strings.Contains(errOut, "Require approval") {
		t.Fatalf("loose approval: %d %s", code, errOut)
	}
	code, out, errOut := e.run("add", "octo/open", "--public")
	if code != 0 || !strings.Contains(out, "approving one runs it here") {
		t.Fatalf("%d %s %s", code, out, errOut)
	}
	if c := e.config(); !c.Repos[0].Public {
		t.Fatal("opt-in not kept")
	}
	// add again without --public keeps the opt-in
	e.run("add", "octo/open", "--env", "macos")
	if c := e.config(); !c.Repos[0].Public {
		t.Fatal("opt-in dropped")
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
		{[]string{"add", "--colour"}, 2, "unknown flag"},
		{[]string{"add", "a/b", "c/d"}, 2, "one repository"},
		{[]string{"add", "not-a-repo"}, 1, "owner/name"},
	} {
		code, _, errOut := e.run(c.args...)
		if code != c.code || !strings.Contains(errOut, c.text) {
			t.Errorf("%v: %d %s", c.args, code, errOut)
		}
	}
	e.goos, e.goarch = "linux", "amd64"
	for _, env := range []string{"macos", "linux-vm"} {
		if code, _, errOut := e.run("add", "--env", env); code != 1 {
			t.Errorf("%s on a Linux host: %d %s", env, code, errOut)
		}
	}
	e.goos, e.goarch = "darwin", "amd64"
	if code, _, _ := e.run("add", "--env", "macos"); code != 1 {
		t.Error("macos on an Intel Mac")
	}
	e.goos, e.goarch = "linux", "amd64"
	e.remote = "https://gitlab.com/octo/demo.git"
	if code, _, errOut := e.run("add"); code != 1 || !strings.Contains(errOut, "github.com") {
		t.Errorf("non-GitHub origin: %s", errOut)
	}
	e.remote = ""
	if code, _, errOut := e.run("add"); code != 1 || !strings.Contains(errOut, "no origin") {
		t.Errorf("no origin: %s", errOut)
	}
	if _, err := os.Stat(e.path); err == nil {
		t.Fatal("a refused add wrote the config")
	}
	if code, _, errOut := e.run("add"); code == 0 || errOut == "" {
		t.Fatal("no repo at all")
	}
	e.remote = "https://github.com/octo/demo"
	e.goos = "linux"
	if code, out, errOut := e.run("add"); code != 0 || !strings.Contains(out, "[self-hosted, Linux, X64, burner-linux]") {
		t.Fatalf("on a Linux host: %d %s %s", code, out, errOut)
	}
}

// An unusable config: add, remove and list change nothing and ask nothing.
func TestUnusableConfig(t *testing.T) {
	e := newEnv(t)
	os.MkdirAll(filepath.Dir(e.path), 0o700)
	bad := "format = 1\n[[repo]]\nname = \"octo/demo\"\nenvs = [\"windows\"]\n"
	os.WriteFile(e.path, []byte(bad), 0o600)
	for _, args := range [][]string{{"add", "octo/demo"}, {"remove", "octo/demo"}, {"list"}} {
		code, _, errOut := e.run(args...)
		if code != 1 || !strings.Contains(errOut, "can't be used") {
			t.Errorf("%v: %d %s", args, code, errOut)
		}
	}
	if e.gh.calls != 0 {
		t.Fatal("GitHub was asked with an unusable config")
	}
	if after, _ := os.ReadFile(e.path); string(after) != bad {
		t.Fatal("written over")
	}
}

func TestListAndRemove(t *testing.T) {
	e := newEnv(t)
	if code, out, _ := e.run("list"); code != 0 || !strings.Contains(out, "No repository") {
		t.Fatal(out)
	}
	e.run("add", "octo/demo", "--env", "linux,macos")
	e.run("add", "octo/open", "--public")
	code, out, _ := e.run("list")
	if code != 0 || !strings.Contains(out, "Octo/Demo  linux, macos") || !strings.Contains(out, "octo/open  linux  (public allowed)") {
		t.Fatalf("list:\n%s", out)
	}
	if code, _, errOut := e.run("remove", "octo/nope"); code != 1 || !strings.Contains(errOut, "isn't served") {
		t.Fatal(errOut)
	}
	if code, out, _ := e.run("remove"); code != 0 || !strings.Contains(out, "Octo/Demo") { // from the checkout, any case
		t.Fatal(out)
	}
	if c := e.config(); len(c.Repos) != 1 || c.Repos[0].Name != "octo/open" {
		t.Fatalf("%+v", c.Repos)
	}
	if code, _, _ := e.run("list", "x"); code != 2 {
		t.Fatal("list with an argument")
	}
}

func TestUsage(t *testing.T) {
	e := newEnv(t)
	if code, _, _ := e.run(); code != 2 {
		t.Fatal("no command")
	}
	if code, _, errOut := e.run("frobnicate"); code != 2 || !strings.Contains(errOut, "unknown command") {
		t.Fatal(errOut)
	}
	if code, out, _ := e.run("version"); code != 0 || out != "burner test\n" {
		t.Fatal(out)
	}
}
