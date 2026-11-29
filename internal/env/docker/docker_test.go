package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/burner-ci/burner/internal/env"
)

// fakeDocker answers the docker commands this package uses, from a table of
// objects by kind and exact name. It records every command, and fails a test
// that lists, filters or prunes.
type fakeDocker struct {
	t        *testing.T
	mu       sync.Mutex
	objects  map[string]object // "container/name" or "network/name"
	calls    [][]string
	envs     [][]string
	failRun  string // a command (args[0]) that fails
	execCode int
	next     int
}

func newFake(t *testing.T) *fakeDocker {
	return &fakeDocker{t: t, objects: map[string]object{}}
}

func (f *fakeDocker) Run(_ context.Context, args, extra []string, _ io.Reader, stdout io.Writer) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, args)
	f.envs = append(f.envs, extra)
	for _, a := range args {
		if a == "prune" || a == "ls" || a == "ps" || strings.HasPrefix(a, "--filter") {
			f.t.Errorf("docker %v: burner never lists, filters or prunes", args)
		}
	}
	if args[0] == f.failRun || (len(args) > 1 && args[0]+" "+args[1] == f.failRun) {
		return "boom", errors.New("exit status 1")
	}
	label := func(a []string) string {
		for i := range a {
			if a[i] == "--label" && strings.HasPrefix(a[i+1], LabelHandle+"=") {
				return strings.TrimPrefix(a[i+1], LabelHandle+"=")
			}
		}
		return ""
	}
	nameOf := func(a []string) string {
		for i := range a {
			if a[i] == "--name" {
				return a[i+1]
			}
		}
		return ""
	}
	newID := func() string { f.next++; return fmt.Sprintf("%064x", f.next) }
	switch {
	case args[0] == "container" && args[1] == "inspect" && strings.Contains(args[3], ".Config.Labels"),
		args[0] == "network" && args[1] == "inspect":
		kind, name := args[0], args[len(args)-1]
		o, ok := f.objects[kind+"/"+name]
		if !ok {
			return "Error: No such " + kind + ": " + name, errors.New("exit status 1")
		}
		fmt.Fprintf(stdout, "%s|%s\n", o.id, o.label)
	case args[0] == "container" && args[1] == "inspect":
		fmt.Fprintln(stdout, "running")
	case args[0] == "network" && args[1] == "create":
		f.objects["network/"+args[len(args)-1]] = object{newID(), label(args)}
	case args[0] == "network" && args[1] == "rm", args[0] == "rm":
		id := args[len(args)-1]
		for k, o := range f.objects {
			if o.id == id {
				delete(f.objects, k)
			}
		}
	case args[0] == "run", args[0] == "create":
		id := newID()
		f.objects["container/"+nameOf(args)] = object{id, label(args)}
		fmt.Fprintln(stdout, id)
	case args[0] == "exec" && args[1] != "--interactive" && strings.HasSuffix(args[1], "-holder"):
		if args[2] == "iptables" {
			fmt.Fprint(stdout, RuleScript()) // contains every "-d n -j REJECT"
		}
	case args[0] == "exec":
		if f.execCode != 0 {
			return "", &exec.ExitError{}
		}
	}
	return "", nil
}

func (f *fakeDocker) put(kind, name, id, label string) { f.objects[kind+"/"+name] = object{id, label} }

func (f *fakeDocker) ran(prefix ...string) [][]string {
	var out [][]string
	for _, c := range f.calls {
		if len(c) >= len(prefix) && strings.Join(c[:len(prefix)], " ") == strings.Join(prefix, " ") {
			out = append(out, c)
		}
	}
	return out
}

const img = "ghcr.io/actions/actions-runner:2.338.2@sha256:6d0b2d80d80f143f77dcb676e50920100bbb547e39e883454d57f45ab8c31300"

func TestTemplatesByDigestOnly(t *testing.T) {
	d := New(Options{Docker: newFake(t)})
	for _, bad := range []string{"ghcr.io/actions/actions-runner:2.338.2", "alpine", "sha256:abc"} {
		if _, err := d.Create(context.Background(), bad, "burner-x-1"); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := d.Profile(img); err != nil {
		t.Fatal(err)
	}
}

func TestCreateAndDestroy(t *testing.T) {
	f := newFake(t)
	d := New(Options{Docker: f})
	h := "burner-linux-abcdefghij"
	id, err := d.Create(context.Background(), img, h)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"container/" + h, "container/" + h + "-holder", "network/" + h} {
		if f.objects[k].label != h {
			t.Fatalf("%s: %+v", k, f.objects[k])
		}
	}
	job := f.ran("create")[0]
	joined := strings.Join(job, " ")
	for _, want := range []string{"--network container:" + h + "-holder", "--cap-drop NET_RAW", "--cap-drop NET_ADMIN",
		"--memory 4g", "--cpus 2", "--restart no"} {
		if !strings.Contains(joined, want) {
			t.Errorf("job container lacks %q: %s", want, joined)
		}
	}
	for _, never := range []string{"--privileged", "docker.sock", "--volume", "-v ", "--mount", "--cap-add"} {
		if strings.Contains(joined, never) {
			t.Errorf("job container has %q: %s", never, joined)
		}
	}
	if err := d.Destroy(context.Background(), h, id); err != nil {
		t.Fatal(err)
	}
	if len(f.objects) != 0 {
		t.Fatalf("left: %+v", f.objects)
	}
	// Removed by the IDs inspected, not by name.
	for _, c := range append(f.ran("rm"), f.ran("network", "rm")...) {
		if last := c[len(c)-1]; len(last) != 64 {
			t.Errorf("removed by %q, not by ID", last)
		}
	}
	if err := d.Destroy(context.Background(), h, id); err != nil {
		t.Fatalf("gone already: %v", err)
	}
}

func TestDestroyLeavesOthersAlone(t *testing.T) {
	f := newFake(t)
	d := New(Options{Docker: f})
	h := "burner-linux-abcdefghij"
	f.put("container", h, "aaa", "")                     // someone else's, with our name
	f.put("container", h+"-holder", "bbb", "burner-x-2") // another instance's label
	f.put("network", h, "ccc", h)                        // ours
	err := d.Destroy(context.Background(), h, "")
	if err == nil || !strings.Contains(err.Error(), "isn't burner's") {
		t.Fatalf("%v", err)
	}
	if _, ok := f.objects["container/"+h]; !ok {
		t.Fatal("removed someone else's container")
	}
	if _, ok := f.objects["container/"+h+"-holder"]; !ok {
		t.Fatal("removed another instance's container")
	}
	if _, ok := f.objects["network/"+h]; ok {
		t.Fatal("our network was left")
	}
	if found, err := d.Find(context.Background(), h); err == nil {
		t.Fatalf("find with someone else's object under our name: %v %v", found, err)
	}
	// A job container with our label but another ID than the ledger's.
	f2 := newFake(t)
	f2.put("container", h, "ddd", h)
	if err := New(Options{Docker: f2}).Destroy(context.Background(), h, "eee"); err == nil {
		t.Fatal("destroyed a container whose ID isn't the instance's")
	}
	if _, ok := f2.objects["container/"+h]; !ok {
		t.Fatal("removed it")
	}
}

func TestCreateFailureLeavesNothing(t *testing.T) {
	for _, fail := range []string{"run", "create"} {
		f := newFake(t)
		f.failRun = fail
		d := New(Options{Docker: f})
		if _, err := d.Create(context.Background(), img, "burner-linux-abcdefghij"); err == nil {
			t.Fatalf("%s failing: no error", fail)
		}
		if len(f.objects) != 0 {
			t.Fatalf("%s failing: left %+v", fail, f.objects)
		}
	}
}

func TestExecKeepsValuesOffTheCommandLine(t *testing.T) {
	f := newFake(t)
	d := New(Options{Docker: f})
	h := "burner-linux-abcdefghij"
	f.put("container", h, strings.Repeat("a", 64), h)
	var out bytes.Buffer
	if _, err := d.Exec(context.Background(), h, env.Command{Args: []string{"./run.sh"},
		Env: map[string]string{"ACTIONS_RUNNER_INPUT_JITCONFIG": "c2VjcmV0"}}, &out); err != nil {
		t.Fatal(err)
	}
	c := f.calls[len(f.calls)-1]
	if strings.Contains(strings.Join(c, " "), "c2VjcmV0") {
		t.Fatalf("the value is on docker's command line: %v", c)
	}
	if !strings.Contains(strings.Join(c, " "), "--env ACTIONS_RUNNER_INPUT_JITCONFIG") {
		t.Fatalf("the name isn't passed: %v", c)
	}
	if e := f.envs[len(f.envs)-1]; len(e) != 1 || e[0] != "ACTIONS_RUNNER_INPUT_JITCONFIG=c2VjcmV0" {
		t.Fatalf("docker's own environment: %v", e)
	}
	if _, err := d.Exec(context.Background(), h, env.Command{Args: []string{"x"}, Env: map[string]string{"A=B": "c"}}, &out); err == nil {
		t.Fatal("an invalid name passed")
	}
	if _, err := d.Exec(context.Background(), "burner-linux-nosuchthing", env.Command{Args: []string{"x"}}, &out); err == nil {
		t.Fatal("exec in a missing instance")
	}
}

func TestBadHandles(t *testing.T) {
	d := New(Options{Docker: newFake(t)})
	for _, h := range []string{"", "Burner", "a b", "../x", "-x", strings.Repeat("a", 64)} {
		if _, err := d.Find(context.Background(), h); err == nil {
			t.Errorf("find %q", h)
		}
		if err := d.Destroy(context.Background(), h, ""); err == nil {
			t.Errorf("destroy %q", h)
		}
	}
}
