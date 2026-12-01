package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/burner-ci/burner/internal/disk"
	"github.com/burner-ci/burner/internal/env"
)

// fakeDocker answers the docker commands this package uses, from a table of
// objects by kind and exact name. It records every command, and fails a test
// that lists, filters or prunes.
type fakeDocker struct {
	t       *testing.T
	mu      sync.Mutex
	objects map[string]object // "container/name" or "network/name"
	calls   [][]string
	envs    [][]string
	failRun string // a command (args[0], or args[0]+" "+args[1]) that fails
	// failWith is the stderr of failRun; empty is "boom".
	failWith string
	// rules is what iptables -S answers in the holder; empty is the listing
	// burner's rule makes, written out here by hand.
	rules     string
	ipv6      string              // disable_ipv6 in the holder; empty is "1"
	execCode  int                 // the command's own exit code
	execLost  bool                // docker exec fails and the wrapper writes nothing
	execBlock bool                // docker exec runs until its context ends
	stderr    string              // what the command writes on stderr
	state     string              // the job container's state; empty is running
	killed    bool                // a kill -KILL -1 ran in the job's container
	asked     bool                // docker stop ran first: PID 1 passes it on as SIGINT
	stopStops bool                // docker stop leaves the container exited, as PID 1's trap does
	holderTag string              // what the holder's tag points to; empty is burner's holder
	before    func(args []string) // called first, for each command
	noFile    bool                // docker exec succeeds, and the wrapper's file isn't there
	fileCode  string              // what the file holds, when set
	streams   bool                // docker exec writes stdout and stderr at once, as the real one's two copiers do
	next      int
	df        string // what df -Pk / answers in a probe container
	info      string // what docker info answers for its CPUs
}

func newFake(t *testing.T) *fakeDocker {
	return &fakeDocker{t: t, objects: map[string]object{}}
}

// Section 10's list, written out again: a range taken out of the code's list
// fails the tests.
var wantBlocked = []string{
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
	"192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15",
	"198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4", "255.255.255.255/32",
	"168.63.129.16/32",
}

func handListing() string {
	l := "-P INPUT DROP\n-P FORWARD DROP\n-P OUTPUT ACCEPT\n-A INPUT -i lo -j ACCEPT\n" +
		"-A INPUT -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT\n-A OUTPUT -o lo -j ACCEPT\n"
	for _, n := range wantBlocked {
		l += "-A OUTPUT -d " + n + " -j REJECT --reject-with icmp-port-unreachable\n"
	}
	return l
}

const holderID = "sha256:136c4d8c71689e227ed8f3c658c1d3d748d03002b24028865574ef9e24f4d263"

func (f *fakeDocker) Run(ctx context.Context, args, extra []string, _ io.Reader, stdout, stderr io.Writer) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, args)
	f.envs = append(f.envs, extra)
	if f.before != nil {
		f.before(args)
	}
	if err := ctx.Err(); err != nil && !(args[0] == "exec" && f.execBlock && !slices.Contains(args, "kill -KILL -1 2>/dev/null; true")) {
		return err // as exec.CommandContext: a command with its context ended doesn't run
	}
	for _, a := range args {
		if a == "prune" || a == "ls" || a == "ps" || strings.HasPrefix(a, "--filter") {
			f.t.Errorf("docker %v: burner never lists, filters or prunes", args)
		}
	}
	if args[0] == f.failRun || (len(args) > 1 && args[0]+" "+args[1] == f.failRun) {
		msg := f.failWith
		if msg == "" {
			msg = "boom"
		}
		fmt.Fprintln(stderr, msg)
		return errors.New("exit status 1")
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
	exitFile := ""
	for i, a := range args {
		if a == "--env" && strings.HasPrefix(args[i+1], "BURNER_EXIT_FILE=") {
			exitFile = args[i+1]
		}
	}
	switch {
	case args[0] == "info":
		fmt.Fprintln(stdout, f.info)
	case args[0] == "run" && slices.Contains(args, "df"):
		if !slices.Contains(args, "--rm") || args[slices.Index(args, "--network")+1] != "none" || !slices.Contains(args, holderID) {
			f.t.Errorf("the disk probe ran as %v", args)
		}
		fmt.Fprint(stdout, f.df)
	case args[0] == "image" && args[1] == "inspect" && args[len(args)-1] == HolderImage():
		if f.holderTag != "" {
			fmt.Fprintln(stdout, f.holderTag)
		} else {
			fmt.Fprintln(stdout, holderID+"|holder")
		}
	case args[0] == "container" && args[1] == "inspect" && strings.Contains(args[3], ".Config.Labels"),
		args[0] == "network" && args[1] == "inspect":
		kind, name := args[0], args[len(args)-1]
		o, ok := f.objects[kind+"/"+name]
		if !ok {
			fmt.Fprintln(stderr, "Error: No such "+kind+": "+name)
			return errors.New("exit status 1")
		}
		fmt.Fprintf(stdout, "%s|%s\n", o.id, o.label)
	case args[0] == "container" && args[1] == "inspect":
		if f.state != "" {
			fmt.Fprintln(stdout, f.state)
		} else {
			fmt.Fprintln(stdout, "running")
		}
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
	case args[0] == "exec" && strings.HasSuffix(args[1], "-holder"):
		switch {
		case args[2] == "iptables" && args[4] == "-S":
			if len(args) != 5 {
				f.t.Errorf("the rule read back in part: %v", args)
			}
			if f.rules != "" {
				fmt.Fprint(stdout, f.rules)
			} else {
				fmt.Fprint(stdout, handListing())
			}
		case args[2] == "cat":
			if f.ipv6 != "" {
				fmt.Fprintln(stdout, f.ipv6)
			} else {
				fmt.Fprintln(stdout, "1")
			}
		}
	case args[0] == "stop":
		if args[1] != "--time" {
			f.t.Errorf("docker stop without a grace: %v", args)
		}
		f.asked = true
		if f.stopStops {
			f.state = "exited"
		}
	case args[0] == "exec" && slices.Contains(args, "kill -KILL -1 2>/dev/null; true"):
		if !f.asked {
			f.t.Errorf("killed before it was asked to stop")
		}
		if args[1] != "--user" || args[2] != "0" {
			f.t.Errorf("the kill doesn't run as root, and can't reach the job's processes: %v", args)
		}
		f.killed = true
	case args[0] == "exec" && slices.Contains(args, "burner-exit"):
		if args[1] != "--user" || args[2] != "0" {
			f.t.Errorf("the exit code isn't read as root: %v", args)
		}
		if f.execLost || f.noFile {
			return nil // nothing to read: head prints nothing
		}
		if f.fileCode != "" {
			fmt.Fprintln(stdout, f.fileCode)
			return nil
		}
		fmt.Fprintln(stdout, f.execCode)
	case args[0] == "exec":
		if exitFile == "" {
			f.t.Errorf("an exec without the wrapper's exit file: %v", args)
		}
		fmt.Fprint(stderr, f.stderr)
		if f.streams {
			var wg sync.WaitGroup
			for _, w := range []io.Writer{stdout, stderr} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for range 500 {
						fmt.Fprintln(w, "line")
					}
				}()
			}
			wg.Wait()
		}
		if f.execBlock {
			f.mu.Unlock()
			<-ctx.Done()
			f.mu.Lock()
			return ctx.Err()
		}
		if f.execLost {
			fmt.Fprintln(stderr, "Error response from daemon: OCI runtime exec failed")
			return exitErr(126)
		}
		if f.execCode != 0 {
			return exitErr(f.execCode)
		}
	}
	return nil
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
	d := New(Options{HostAddrs: noAddrs, Docker: newFake(t)})
	for _, bad := range []string{"ghcr.io/actions/actions-runner:2.338.2", "alpine", "sha256:abc"} {
		if _, err := d.Create(context.Background(), bad, "burner-x-1"); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := d.Profile(img); err != nil {
		t.Fatal(err)
	}
}

func TestBlockedIsSection10(t *testing.T) {
	if !slices.Equal(blocked, wantBlocked) {
		t.Fatalf("blocked: %v", blocked)
	}
	for _, n := range wantBlocked {
		if !strings.Contains(RuleScript(), "-A OUTPUT -d "+n+" -j REJECT\n") {
			t.Errorf("the holder's script doesn't refuse %s", n)
		}
	}
}

func TestCreateAndDestroy(t *testing.T) {
	f := newFake(t)
	d := New(Options{HostAddrs: noAddrs, Docker: f})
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
	netw := strings.Join(f.ran("network", "create")[0], " ")
	if !strings.Contains(netw, "enable_icc=false") {
		t.Errorf("the network lets containers talk: %s", netw)
	}
	holder := strings.Join(f.ran("run")[0], " ")
	for _, want := range []string{"--pull never", " " + holderID + " ", "--sysctl net.ipv6.conf.all.disable_ipv6=1", "--restart no"} {
		if !strings.Contains(holder, want) {
			t.Errorf("the holder lacks %q: %s", want, holder)
		}
	}
	job := f.ran("create")[0]
	joined := strings.Join(job, " ")
	for _, want := range []string{"--network container:" + h + "-holder", "--cap-drop NET_RAW", "--cap-drop NET_ADMIN",
		"--memory 4g", "--cpus 2", "--restart no", "--user runner", "--pull never", "-c " + pid1} {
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
	rms := append(f.ran("rm"), f.ran("network", "rm")...)
	for _, c := range rms {
		if last := c[len(c)-1]; len(last) != 64 {
			t.Errorf("removed by %q, not by ID", last)
		}
		if c[0] == "rm" && !slices.Contains(c, "--volumes") {
			t.Errorf("removed without its volumes: %v", c)
		}
	}
	if err := d.Destroy(context.Background(), h, id); err != nil {
		t.Fatalf("gone already: %v", err)
	}
}

// Only Docker saying this object doesn't exist is "gone": any other failure
// leaves it owed.
func TestOnlyNoSuchIsGone(t *testing.T) {
	h := "burner-linux-abcdefghij"
	for _, msg := range []string{
		`context "x" not found`,
		"Error: No such container: burner-linux-other",
		"Cannot connect to the Docker daemon. Is the docker daemon running? No such file or directory",
		"Error response from daemon: No such container: " + h + "\nand something else",
	} {
		f := newFake(t)
		f.put("container", h, strings.Repeat("a", 64), h)
		f.failRun, f.failWith = "container inspect", msg
		d := New(Options{HostAddrs: noAddrs, Docker: f})
		if found, err := d.Find(context.Background(), h); err == nil {
			t.Errorf("%q: find says %v with no error", msg, found)
		}
		if err := d.Destroy(context.Background(), h, ""); err == nil {
			t.Errorf("%q: destroy says done", msg)
		}
	}
	for kind, msgs := range map[string][]string{
		"container": {"Error: No such container: " + h, "Error response from daemon: No such container: " + h, "Error: No such object: " + h},
		"network":   {"Error: No such network: " + h, "Error response from daemon: network " + h + " not found"},
	} {
		for _, msg := range msgs {
			if !notFound(&dockerError{stderr: msg}, kind, h) {
				t.Errorf("%s: %q not read as gone", kind, msg)
			}
		}
	}
	if notFound(&dockerError{stderr: "Error response from daemon: container " + h + " not found"}, "container", h) {
		t.Error("a container 'not found' form taken as gone")
	}
}

func TestDestroyLeavesOthersAlone(t *testing.T) {
	f := newFake(t)
	d := New(Options{HostAddrs: noAddrs, Docker: f})
	h := "burner-linux-abcdefghij"
	other := func(c byte) string { return strings.Repeat(string(c), 64) }
	f.put("container", h, other('a'), "")                     // someone else's, with our name
	f.put("container", h+"-holder", other('b'), "burner-x-2") // another instance's label
	f.put("network", h, other('c'), h)                        // ours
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
	f2.put("container", h, other('d'), h)
	if err := New(Options{HostAddrs: noAddrs, Docker: f2}).Destroy(context.Background(), h, other('e')); err == nil {
		t.Fatal("destroyed a container whose ID isn't the instance's")
	}
	if _, ok := f2.objects["container/"+h]; !ok {
		t.Fatal("removed it")
	}
	// Start and Exec refuse someone else's container under our name.
	f3 := newFake(t)
	f3.put("container", h, other('f'), "")
	d3 := New(Options{HostAddrs: noAddrs, Docker: f3})
	if err := d3.Start(context.Background(), h); err == nil {
		t.Error("started someone else's container")
	}
	if _, err := d3.Exec(context.Background(), h, env.Command{Args: []string{"x"}}, io.Discard); err == nil {
		t.Error("ran in someone else's container")
	}
	if len(f3.ran("start")) != 0 || len(f3.ran("exec")) != 0 {
		t.Fatalf("touched it: %v", f3.calls)
	}
}

func TestCreateFailureLeavesNothing(t *testing.T) {
	for _, fail := range []string{"network create", "run", "create"} {
		f := newFake(t)
		f.failRun = fail
		d := New(Options{HostAddrs: noAddrs, Docker: f})
		if _, err := d.Create(context.Background(), img, "burner-linux-abcdefghij"); err == nil {
			t.Fatalf("%s failing: no error", fail)
		}
		if len(f.objects) != 0 {
			t.Fatalf("%s failing: left %+v", fail, f.objects)
		}
		if _, err := d.Create(context.Background(), img, "burner-linux-abcdefghij"); !errors.Is(err, env.ErrNothingMade) {
			t.Fatalf("%s failing and cleaned up: %v", fail, err)
		}
	}
	// A cleanup that fails: not "nothing made".
	f0 := newFake(t)
	f0.failRun = "create"
	f0.before = func(args []string) {
		if args[0] == "rm" {
			f0.failRun = "rm"
		}
	}
	if _, err := New(Options{HostAddrs: noAddrs, Docker: f0}).Create(context.Background(), img, "burner-linux-abcdefghij"); errors.Is(err, env.ErrNothingMade) {
		t.Fatalf("a cleanup that failed said nothing was left: %v", err)
	}
	// A context that ends mid-create: the cleanup goes on all the same.
	f := newFake(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.before = func(args []string) {
		if args[0] == "create" {
			cancel()
		}
	}
	if _, err := New(Options{HostAddrs: noAddrs, Docker: f}).Create(ctx, img, "burner-linux-abcdefghij"); err == nil {
		t.Fatal("a cancelled create succeeded")
	}
	if len(f.objects) != 0 {
		t.Fatalf("a cancelled create left %+v", f.objects)
	}
}

// The rule is read back whole: one that also accepts, one missing a range, or
// IPv6 left on, and no job starts.
func TestRuleReadBackWhole(t *testing.T) {
	cases := map[string]func(f *fakeDocker){
		"an ACCEPT first": func(f *fakeDocker) {
			f.rules = strings.Replace(handListing(), "-A OUTPUT -o lo -j ACCEPT\n", "-A OUTPUT -j ACCEPT\n-A OUTPUT -o lo -j ACCEPT\n", 1)
		},
		"a range missing": func(f *fakeDocker) {
			f.rules = strings.Replace(handListing(), "-A OUTPUT -d 100.64.0.0/10 -j REJECT --reject-with icmp-port-unreachable\n", "", 1)
		},
		"INPUT open": func(f *fakeDocker) {
			f.rules = strings.Replace(handListing(), "-P INPUT DROP", "-P INPUT ACCEPT", 1)
		},
		"IPv6 on": func(f *fakeDocker) { f.ipv6 = "0" },
	}
	for name, set := range cases {
		f := newFake(t)
		set(f)
		_, err := New(Options{HostAddrs: noAddrs, Docker: f}).Create(context.Background(), img, "burner-linux-abcdefghij")
		if err == nil || !strings.Contains(err.Error(), "doesn't start") {
			t.Errorf("%s: %v", name, err)
		}
		if len(f.ran("create")) != 0 {
			t.Errorf("%s: the job's container was made", name)
		}
	}
}

// The holder runs by the ID of burner's holder image, never by its tag, and an
// image under that tag that isn't burner's is refused.
func TestHolderByID(t *testing.T) {
	f := newFake(t)
	f.holderTag = "sha256:" + strings.Repeat("9", 64) + "|"
	if _, err := New(Options{HostAddrs: noAddrs, Docker: f}).Create(context.Background(), img, "burner-linux-abcdefghij"); err == nil {
		t.Fatal("ran a holder image that isn't burner's")
	}
	if len(f.ran("run")) != 0 {
		t.Fatal("it ran")
	}
}

func TestExecKeepsValuesOffTheCommandLine(t *testing.T) {
	f := newFake(t)
	d := New(Options{HostAddrs: noAddrs, Docker: f})
	h := "burner-linux-abcdefghij"
	f.put("container", h, strings.Repeat("a", 64), h)
	var out bytes.Buffer
	if _, err := d.Exec(context.Background(), h, env.Command{Args: []string{"./run.sh"},
		Env: map[string]string{"ACTIONS_RUNNER_INPUT_JITCONFIG": "c2VjcmV0"}}, &out); err != nil {
		t.Fatal(err)
	}
	c := f.ran("exec", "--user", "runner")[0]
	if strings.Contains(strings.Join(c, " "), "c2VjcmV0") {
		t.Fatalf("the value is on docker's command line: %v", c)
	}
	if !strings.Contains(strings.Join(c, " "), "--env ACTIONS_RUNNER_INPUT_JITCONFIG") {
		t.Fatalf("the name isn't passed: %v", c)
	}
	if e := f.envs[slices.IndexFunc(f.calls, func(x []string) bool { return slices.Equal(x, c) })]; len(e) != 1 || e[0] != "ACTIONS_RUNNER_INPUT_JITCONFIG=c2VjcmV0" {
		t.Fatalf("docker's own environment: %v", e)
	}
	for _, name := range []string{"A=B", "PATH", "HOME", "DOCKER_HOST", "docker_context", "BURNER_EXIT_FILE"} {
		if _, err := d.Exec(context.Background(), h, env.Command{Args: []string{"x"}, Env: map[string]string{name: "c"}}, &out); err == nil {
			t.Errorf("the name %q passed", name)
		}
	}
	if _, err := d.Exec(context.Background(), "burner-linux-nosuchthing", env.Command{Args: []string{"x"}}, &out); !errors.Is(err, env.ErrNoExitCode) {
		t.Fatalf("exec in a missing instance: %v", err)
	}
}

// Exec's exit code is the command's own, read from what its wrapper wrote;
// when there is none, the outcome isn't known: ErrNoExitCode, never a number.
// The command's stderr reaches out.
func TestExecExitCodes(t *testing.T) {
	h := "burner-linux-abcdefghij"
	setup := func() (*fakeDocker, *Docker) {
		f := newFake(t)
		f.put("container", h, strings.Repeat("a", 64), h)
		return f, New(Options{HostAddrs: noAddrs, Docker: f})
	}
	for _, want := range []int{0, 1, 7, 125, 126, 127, 137} {
		f, d := setup()
		f.execCode = want
		f.stderr = "warning: something\n"
		var out bytes.Buffer
		code, err := d.Exec(context.Background(), h, env.Command{Args: []string{"x"}}, &out)
		if err != nil || code != want {
			t.Errorf("exit %d: %d %v", want, code, err)
		}
		if !strings.Contains(out.String(), "warning: something") {
			t.Errorf("stderr didn't reach the output: %q", out.String())
		}
	}
	f, d := setup()
	f.execLost = true
	if code, err := d.Exec(context.Background(), h, env.Command{Args: []string{"x"}}, io.Discard); !errors.Is(err, env.ErrNoExitCode) || code != -1 {
		t.Errorf("no exit code written: %d %v", code, err)
	}
	f, d = setup()
	f.state = "exited"
	if _, err := d.Exec(context.Background(), h, env.Command{Args: []string{"x"}}, io.Discard); !errors.Is(err, env.ErrNoExitCode) {
		t.Errorf("a stopped instance: %v", err)
	}
	if len(f.ran("exec")) != 0 {
		t.Error("ran in a stopped instance")
	}
}

// stdout and stderr reach out whole, though written at once.
func TestExecStreamsTogether(t *testing.T) {
	h := "burner-linux-abcdefghij"
	f := newFake(t)
	f.put("container", h, strings.Repeat("a", 64), h)
	f.streams = true
	var out bytes.Buffer
	if _, err := New(Options{HostAddrs: noAddrs, Docker: f}).Exec(context.Background(), h, env.Command{Args: []string{"x"}}, &out); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(out.String(), "line\n"); n != 1000 {
		t.Fatalf("%d lines of 1000", n)
	}
}

// A cancelled Exec kills what it started in the instance.
func TestCancelledExecKills(t *testing.T) {
	h := "burner-linux-abcdefghij"
	f := newFake(t)
	f.put("container", h, strings.Repeat("a", 64), h)
	f.execBlock = true
	d := New(Options{HostAddrs: noAddrs, Docker: f})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := d.Exec(ctx, h, env.Command{Args: []string{"sleep", "300"}}, io.Discard); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.killed {
		t.Fatal("the command was left running")
	}
	if !f.asked {
		t.Fatal("killed without being asked to stop first: the runner can't tell GitHub its job ended")
	}
}

func TestCancelledExecStopsFirst(t *testing.T) {
	h := "burner-linux-abcdefghij"
	f := newFake(t)
	f.stopStops = true // PID 1 passes the stop on, and the container ends
	f.put("container", h, strings.Repeat("a", 64), h)
	f.execBlock = true
	d := New(Options{HostAddrs: noAddrs, Docker: f})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := d.Exec(ctx, h, env.Command{Args: []string{"sleep", "300"}}, io.Discard); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.asked || f.killed {
		t.Fatalf("asked %v, killed %v: a container that stopped needs no kill", f.asked, f.killed)
	}
}

func TestBadHandles(t *testing.T) {
	d := New(Options{HostAddrs: noAddrs, Docker: newFake(t)})
	for _, h := range []string{"", "Burner", "a b", "../x", "-x", "burner-", strings.Repeat("a", 64),
		"deadbeef", "abc123", "burner-" + strings.Repeat("a", 60)} {
		if _, err := d.Find(context.Background(), h); err == nil {
			t.Errorf("find %q", h)
		}
		if err := d.Destroy(context.Background(), h, ""); err == nil {
			t.Errorf("destroy %q", h)
		}
		if _, err := d.Create(context.Background(), img, h); err == nil {
			t.Errorf("create %q", h)
		}
	}
}

// Docker's answer to a create is an ID, or the create failed.
func TestCreateChecksTheID(t *testing.T) {
	f := newFake(t)
	f.next = -1 << 40 // makes the next "ID" a negative number's hex: not 64 hex digits
	if _, err := New(Options{HostAddrs: noAddrs, Docker: f}).Create(context.Background(), img, "burner-linux-abcdefghij"); err == nil {
		t.Fatal("a non-ID taken")
	}
}

// What the docker command takes of burner's environment, a command's own
// environment can't set: it would reach the docker command too.
func TestCLIEnvironmentIsReserved(t *testing.T) {
	for _, k := range cliEnv {
		if !reservedEnv(k) {
			t.Errorf("%s reaches the docker command, but a command's environment could set it", k)
		}
	}
}

// What burner takes in of a docker command's answer is bounded: some of it
// comes from inside the instance (a job can make its exit file endless).
func TestAnswersBounded(t *testing.T) {
	big := &bigDocker{}
	d := New(Options{HostAddrs: noAddrs, Docker: big})
	if _, err := d.run(context.Background(), "exec", "x"); !errors.Is(err, errTooLong) {
		t.Fatalf("%v", err)
	}
}

type bigDocker struct{}

func (bigDocker) Run(_ context.Context, _, _ []string, _ io.Reader, stdout, _ io.Writer) error {
	chunk := make([]byte, 64<<10)
	for range 1 << 10 { // 64 MiB, if all of it were taken
		if _, err := stdout.Write(chunk); err != nil {
			return err
		}
	}
	return nil
}

// exitErr is a real *exec.ExitError with code, as the docker command gives.
func exitErr(code int) error {
	err := exec.Command("sh", "-c", fmt.Sprintf("exit %d", code)).Run()
	return err
}

// Never docker's own exit status: no file, or a file that isn't a code, is
// ErrNoExitCode, whatever docker exec exited with.
func TestNoFileNoCode(t *testing.T) {
	h := "burner-linux-abcdefghij"
	for name, set := range map[string]func(*fakeDocker){
		"docker failed (126)":    func(f *fakeDocker) { f.execLost = true },
		"docker said 0, no file": func(f *fakeDocker) { f.noFile = true },
		"a code over 255":        func(f *fakeDocker) { f.fileCode = "300" },
		"not a number":           func(f *fakeDocker) { f.fileCode = "x" },
	} {
		f := newFake(t)
		f.put("container", h, strings.Repeat("a", 64), h)
		set(f)
		if code, err := New(Options{HostAddrs: noAddrs, Docker: f}).Exec(context.Background(), h, env.Command{Args: []string{"x"}}, io.Discard); !errors.Is(err, env.ErrNoExitCode) || code != -1 {
			t.Errorf("%s: %d %v", name, code, err)
		}
	}
}

// A removal that fails leaves the object owed.
func TestFailedRemovalIsOwed(t *testing.T) {
	for _, fail := range []string{"rm", "network rm"} {
		f := newFake(t)
		d := New(Options{HostAddrs: noAddrs, Docker: f})
		h := "burner-linux-abcdefghij"
		if _, err := d.Create(context.Background(), img, h); err != nil {
			t.Fatal(err)
		}
		f.failRun = fail
		if err := d.Destroy(context.Background(), h, ""); err == nil {
			t.Errorf("%s failing: Destroy says done", fail)
		}
	}
}

// Ready asks for the holder image again: one removed since is built anew.
func TestReadyAsksAgain(t *testing.T) {
	f := newFake(t)
	d := New(Options{HostAddrs: noAddrs, Docker: f})
	if err := d.Ready(context.Background(), img); err != nil {
		t.Fatal(err)
	}
	f.holderTag = "sha256:" + strings.Repeat("7", 64) + "|holder" // rebuilt meanwhile
	if err := d.Ready(context.Background(), img); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Create(context.Background(), img, "burner-linux-abcdefghij"); err != nil {
		t.Fatal(err)
	}
	if run := strings.Join(f.ran("run")[0], " "); !strings.Contains(run, strings.Repeat("7", 64)) {
		t.Fatalf("ran the old holder: %s", run)
	}
}

func TestReservedNames(t *testing.T) {
	for _, n := range []string{"PATH", "HOME", "DOCKER_HOST", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "NO_PROXY",
		"SSL_CERT_FILE", "LD_PRELOAD", "DYLD_INSERT_LIBRARIES", "SSH_AUTH_SOCK", "GODEBUG", "TMPDIR", "XDG_CONFIG_HOME"} {
		if !reservedEnv(n) {
			t.Errorf("%s accepted", n)
		}
	}
	for _, n := range []string{"ACTIONS_RUNNER_INPUT_JITCONFIG", "RUNNER_NAME", "CI"} {
		if reservedEnv(n) {
			t.Errorf("%s refused", n)
		}
	}
}

func TestTemplateNotAnOption(t *testing.T) {
	for _, bad := range []string{"--volume=/:/host@sha256:" + strings.Repeat("a", 64), "a b@sha256:" + strings.Repeat("a", 64)} {
		if err := checkTemplate(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestImageNotFoundShortForm(t *testing.T) {
	ref := "docker.io/library/alpine:3.22@sha256:" + strings.Repeat("0", 64)
	if !notFound(&dockerError{stderr: "Error response from daemon: No such image: alpine:3.22@sha256:" + strings.Repeat("0", 64)}, "image", ref) {
		t.Fatal("Docker's short form not read as missing")
	}
}

func TestErrorsArePrintable(t *testing.T) {
	if got := printable("a\x1b[31mred\x07\nb\u0085c"); got != "a[31mred\nbc" {
		t.Fatalf("%q", got)
	}
}

func noAddrs() ([]net.IP, error) { return nil, nil }

// The host's own public addresses are refused too, each as a /32, asked at
// each create; private, loopback and IPv6 ones are left to the ranges.
func TestHostAddressesRefused(t *testing.T) {
	f := newFake(t)
	host := []string{"1.2.3.4/32", "8.8.4.4/32"}
	f.rules = handListing() + "-A OUTPUT -d 1.2.3.4/32 -j REJECT --reject-with icmp-port-unreachable\n" +
		"-A OUTPUT -d 8.8.4.4/32 -j REJECT --reject-with icmp-port-unreachable\n"
	addrs := func() ([]net.IP, error) {
		return []net.IP{net.ParseIP("8.8.4.4"), net.ParseIP("10.0.0.5"), net.ParseIP("127.0.0.1"),
			net.ParseIP("1.2.3.4"), net.ParseIP("2001:db8::1"), net.ParseIP("8.8.4.4")}, nil
	}
	d := New(Options{HostAddrs: addrs, Docker: f})
	if _, err := d.Create(context.Background(), img, "burner-linux-abcdefghij"); err != nil {
		t.Fatal(err)
	}
	script := f.ran("run")[0]
	for _, h := range host {
		if !strings.Contains(script[len(script)-1], "-d "+h+" -j REJECT") {
			t.Errorf("the holder doesn't refuse %s", h)
		}
	}
	if strings.Contains(script[len(script)-1], "10.0.0.5") {
		t.Error("a private address listed on its own")
	}
	// Without them in place, no job.
	f2 := newFake(t)
	if _, err := New(Options{HostAddrs: addrs, Docker: f2}).Create(context.Background(), img, "burner-linux-abcdefghij"); err == nil {
		t.Fatal("a rule without the host's addresses accepted")
	}
}

// The host's addresses are asked at each create; a listing that fails makes
// no instance.
func TestHostAddressesAskedEachCreate(t *testing.T) {
	calls := 0
	addrs := func() ([]net.IP, error) {
		calls++
		if calls == 2 {
			return nil, errors.New("no listing")
		}
		return nil, nil
	}
	f := newFake(t)
	d := New(Options{HostAddrs: addrs, Docker: f})
	if _, err := d.Create(context.Background(), img, "burner-linux-abcdefghij"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Create(context.Background(), img, "burner-linux-bbbbbbbbbb"); err == nil {
		t.Fatal("made without knowing the host's addresses")
	}
	if calls != 2 {
		t.Fatalf("asked %d times for two creates", calls)
	}
	if _, ok := f.objects["container/burner-linux-bbbbbbbbbb"]; ok {
		t.Fatal("left")
	}
}

// Destroy asks the job's container to stop before removing it (a runner whose
// burner was killed tells GitHub its job ended), and only that container: not
// someone else's of our name.
func TestDestroyAsksFirst(t *testing.T) {
	f := newFake(t)
	d := New(Options{HostAddrs: noAddrs, Docker: f})
	h := "burner-linux-abcdefghij"
	id := func(c byte) string { return strings.Repeat(string(c), 64) }
	f.put("container", h, id('a'), h)
	f.put("container", h+"-holder", id('b'), h)
	f.put("network", h, id('c'), h)
	if err := d.Destroy(context.Background(), h, id('a')); err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, c := range f.calls {
		switch {
		case c[0] == "stop":
			order = append(order, "stop "+c[len(c)-1])
		case c[0] == "rm":
			order = append(order, "rm "+c[len(c)-1])
		}
	}
	if strings.Join(order, ",") != "stop "+id('a')+",rm "+id('a')+",rm "+id('b') {
		t.Fatal(order)
	}
	g := newFake(t)
	d = New(Options{HostAddrs: noAddrs, Docker: g})
	g.put("container", h, id('d'), "") // not ours
	d.Destroy(context.Background(), h, "")
	if g.asked {
		t.Fatal("asked someone else's container to stop")
	}
}

// A full disk is a Ready failure in words, with its remedy, and no instance
// is made of it (section 6).
func TestReadyFullDisk(t *testing.T) {
	f := newFake(t)
	ctx := context.Background()
	f.df = "Filesystem           1024-blocks    Used Available Capacity Mounted on\noverlay               61202244 58000000   2097152  97% /\n"
	d := New(Options{HostAddrs: noAddrs, Docker: f, MinFree: 5 * disk.GB})
	err := d.Ready(ctx, img)
	var nr *env.NotReady
	if !errors.As(err, &nr) || nr.Key != "disk" || !strings.Contains(nr.Cause, "2.0 GB left") || !strings.Contains(nr.Cause, "needs 5.0 GB") ||
		!strings.Contains(nr.Remedy, "disk.containers") {
		t.Fatalf("got %v (%+v)", err, nr)
	}
	// Room again: ready.
	f.df = "Filesystem 1024-blocks Used Available Capacity Mounted on\noverlay 61202244 1 41943040 1% /\n"
	if err := d.Ready(ctx, img); err != nil {
		t.Fatal(err)
	}
	// An answer that can't be read isn't taken for room.
	f.df = "df: not found\n"
	if err := d.Ready(ctx, img); !errors.As(err, &nr) || nr.Key != "disk" {
		t.Fatalf("got %v", err)
	}
	// 0 doesn't ask.
	calls := len(f.calls)
	if err := New(Options{HostAddrs: noAddrs, Docker: f}).Ready(ctx, img); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.calls[calls:] {
		if c[0] == "run" {
			t.Fatal("the disk was asked about with MinFree 0")
		}
	}
}

// A container's share of Docker's CPUs: divided among the pool's places, and
// at least 2.
func TestShare(t *testing.T) {
	for _, c := range []struct {
		cpus, places int
		want         string
	}{{18, 2, "9"}, {18, 1, "18"}, {4, 2, "2"}, {3, 4, "2"}, {16, 0, "16"}, {10, 3, "3"}, {1, 2, "1"}} {
		if got := Share(c.cpus, c.places); got != c.want {
			t.Errorf("%d CPUs, %d places: %s, want %s", c.cpus, c.places, got, c.want)
		}
	}
	// What a container is made with is what Limits says.
	f := newFake(t)
	d := New(Options{HostAddrs: noAddrs, Docker: f, CPUs: "9", Memory: "6g"})
	f.info = "18"
	if cpus, mem := d.Limits(context.Background()); cpus != "9" || mem != "6g" {
		t.Fatal(cpus, mem)
	}
	if cpus, mem := New(Options{Docker: f}).Limits(context.Background()); cpus != "2" || mem != "4g" {
		t.Fatal(cpus, mem)
	}
	// More than Docker has can't be given: what it has.
	f.info = "8"
	if cpus, _ := New(Options{Docker: f, CPUs: "12"}).Limits(context.Background()); cpus != "8" {
		t.Fatal(cpus)
	}
	if cpus, _ := New(Options{Docker: f, CPUs: "1.5"}).Limits(context.Background()); cpus != "1.5" {
		t.Fatal(cpus)
	}
	// The share: Docker is asked when a container is to be made, not before,
	// and once; when it can't say, 2, and it is asked again next time.
	calls := len(f.calls)
	f.info = ""
	shared := New(Options{HostAddrs: noAddrs, Docker: f, Places: 2})
	if len(f.calls) != calls {
		t.Fatal("Docker was asked when the environment was made")
	}
	if cpus, _ := shared.KnownLimits(); cpus != "" {
		t.Fatalf("CPUs known before Docker was asked: %q", cpus)
	}
	f.info = "18"
	if cpus, _ := shared.Limits(context.Background()); cpus != "9" {
		t.Fatal(cpus)
	}
	shared.Limits(context.Background())
	if cpus, mem := shared.KnownLimits(); cpus != "9" || mem != "4g" {
		t.Fatal(cpus, mem)
	}
	asked := 0
	for _, c := range f.calls[calls:] {
		if c[0] == "info" {
			asked++
		}
	}
	if asked != 1 {
		t.Fatalf("Docker was asked %d times", asked)
	}
	down := New(Options{HostAddrs: noAddrs, Docker: f, Places: 2})
	f.info = "not a number"
	if cpus, _ := down.Limits(context.Background()); cpus != "2" {
		t.Fatal(cpus)
	}
	f.info = "4"
	if cpus, _ := down.Limits(context.Background()); cpus != "2" {
		t.Fatal(cpus)
	}
	f.info = "32"
	if cpus, _ := New(Options{HostAddrs: noAddrs, Docker: f, Places: 2}).Limits(context.Background()); cpus != "16" {
		t.Fatal(cpus)
	}
	if _, err := d.Create(context.Background(), img, "burner-linux-abcdefghij"); err != nil {
		t.Fatal(err)
	}
	made := ""
	for _, c := range f.calls {
		if j := strings.Join(c, " "); strings.Contains(j, "--cpus") {
			made = j
		}
	}
	if !strings.Contains(made, "--cpus 9") || !strings.Contains(made, "--memory 6g") {
		t.Fatalf("the job's container was made with %q", made)
	}
}

// Reading the limits never waits on Docker: KnownLimits answers while Limits
// still asks.
func TestKnownLimitsDoesntWait(t *testing.T) {
	f := newFake(t)
	release := make(chan struct{})
	f.before = func(args []string) {
		if args[0] == "info" {
			<-release
		}
	}
	d := New(Options{HostAddrs: noAddrs, Docker: &unlocked{f}, Places: 2})
	go d.Limits(context.Background())
	time.Sleep(50 * time.Millisecond)
	done := make(chan struct{})
	go func() { d.KnownLimits(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("KnownLimits waited for Docker")
	}
	close(release)
}

// unlocked lets the fake's before-hook block without holding the fake's lock.
type unlocked struct{ f *fakeDocker }

func (u *unlocked) Run(ctx context.Context, args, extra []string, in io.Reader, out, errw io.Writer) error {
	u.f.mu.Lock()
	b := u.f.before
	u.f.mu.Unlock()
	if b != nil {
		b(args)
	}
	u.f.mu.Lock()
	saved := u.f.before
	u.f.before = nil
	u.f.mu.Unlock()
	defer func() { u.f.mu.Lock(); u.f.before = saved; u.f.mu.Unlock() }()
	return u.f.Run(ctx, args, extra, in, out, errw)
}
