//go:build docker

// Tests against the real Docker, with throwaway instances only:
//
//	go test -tags docker ./internal/env/docker
//
// Everything is named burner-test-<random>; the tests remove what they make by
// its exact name and check, by label, that nothing of theirs is left. They
// never list-and-delete and never prune.
package docker

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/burner-ci/burner/internal/env"
)

// RunnerImage is GitHub's runner image 2.338.2, by the digest ghcr.io gives for
// that tag (2026-11-29).
const RunnerImage = "ghcr.io/actions/actions-runner:2.338.2@sha256:6d0b2d80d80f143f77dcb676e50920100bbb547e39e883454d57f45ab8c31300"

var ctx = context.Background()

func handle(t *testing.T) string {
	b := make([]byte, 5)
	rand.Read(b)
	return "burner-test-" + hex.EncodeToString(b)
}

func sh(t *testing.T, args ...string) (string, error) {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// leftOf lists, read-only, what carries a handle's label.
func leftOf(t *testing.T, h string) string {
	t.Helper()
	c, _ := sh(t, "ps", "-a", "--filter", "label="+LabelHandle+"="+h, "--format", "{{.Names}}")
	n, _ := sh(t, "network", "ls", "--filter", "label="+LabelHandle+"="+h, "--format", "{{.Name}}")
	return strings.TrimSpace(c + " " + n)
}

// cleanup destroys an instance by its handle and checks nothing is left.
func cleanup(t *testing.T, d *Docker, h string) {
	if err := d.Destroy(context.Background(), h, ""); err != nil {
		t.Errorf("destroy %s: %v", h, err)
	}
	if left := leftOf(t, h); left != "" {
		t.Errorf("left behind: %s", left)
	}
}

// holderImageID is the local holder image, by its ID: a template by digest that
// has the tools the network tests need.
func holderImageID(t *testing.T, d *Docker) string {
	t.Helper()
	if err := d.Ready(ctx, RunnerImage); err != nil {
		t.Fatal(err)
	}
	id, err := sh(t, "image", "inspect", "--format", "{{.Id}}", HolderImage())
	if err != nil {
		t.Fatal(id, err)
	}
	return id
}

func instance(t *testing.T, d *Docker, template string) string {
	t.Helper()
	h := handle(t)
	t.Cleanup(func() { cleanup(t, d, h) })
	if _, err := d.Create(ctx, template, h); err != nil {
		t.Fatal(err)
	}
	if err := d.Start(ctx, h); err != nil {
		t.Fatal(err)
	}
	return h
}

func run(t *testing.T, d *Docker, h string, user string, script string) (int, string) {
	t.Helper()
	var out bytes.Buffer
	code, err := d.Exec(ctx, h, env.Command{Args: []string{"sh", "-c", script}, User: user}, &out)
	if err != nil {
		t.Fatal(err)
	}
	return code, strings.TrimSpace(out.String())
}

func TestRunnerImageLifecycle(t *testing.T) {
	d := New(Options{})
	if err := d.Ready(ctx, RunnerImage); err != nil {
		t.Fatal(err)
	}
	h := handle(t)
	t.Cleanup(func() { cleanup(t, d, h) }) // before the create: a failed test leaves nothing either
	id, err := d.Create(ctx, RunnerImage, h)
	if err != nil {
		t.Fatal(err)
	}
	if found, err := d.Find(ctx, h); !found || err != nil {
		t.Fatal(found, err)
	}
	if err := d.Start(ctx, h); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code, err := d.Exec(ctx, h, env.Command{Args: []string{"bash", "-lc",
		`echo "secret=$JIT"; whoami; /home/runner/bin/Runner.Listener --version | grep -xE '[0-9]+\.[0-9]+\.[0-9]+'`},
		Env: map[string]string{"JIT": "s3cr3t-value"}}, &out)
	if err != nil || code != 0 {
		t.Fatal(code, err, out.String())
	}
	got := out.String()
	if !strings.Contains(got, "secret=s3cr3t-value") || !strings.Contains(got, "runner\n") || !strings.Contains(got, "2.338.2") {
		t.Fatalf("exec output:\n%s", got)
	}
	// The value reached the command, and is nowhere in the container's settings.
	if cfg, _ := sh(t, "container", "inspect", "--format", "{{json .Config.Env}}", h); strings.Contains(cfg, "s3cr3t") {
		t.Fatalf("the secret is in the container's settings: %s", cfg)
	}
	// Exit codes come back as the command's.
	if code, err := d.Exec(ctx, h, env.Command{Args: []string{"sh", "-c", "exit 7"}}, &out); code != 7 || err != nil {
		t.Fatal(code, err)
	}
	if err := d.Destroy(ctx, h, id); err != nil {
		t.Fatal(err)
	}
	if found, err := d.Find(ctx, h); found || err != nil {
		t.Fatal("still there", found, err)
	}
	if err := d.Destroy(ctx, h, id); err != nil {
		t.Fatalf("destroying what is gone: %v", err)
	}
	if left := leftOf(t, h); left != "" {
		t.Fatalf("left behind: %s", left)
	}
}

// The network rule, as section 10 tested it, automated: each target is tried
// from a control container without the rule (it must be reachable there, or
// the case is inconclusive and says so) and from a job behind the rule (it must
// be refused). The internet must work behind the rule.
// alpine is the environment for tests whose template is the holder's own
// image: Alpine, with root as its only account.
func alpine() *Docker { return New(Options{User: "root"}) }

func TestNetworkRule(t *testing.T) {
	d := alpine()
	img := holderImageID(t, d)
	h := instance(t, d, img)

	// A service on the host, on every interface.
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	hostPort := fmt.Sprint(ln.Addr().(*net.TCPAddr).Port)

	// Another container, on its own network, listening.
	tgt, tnet := handle(t)+"-target", handle(t)+"-tnet"
	ctl, cnet := handle(t)+"-control", handle(t)+"-cnet"
	t.Cleanup(func() {
		for _, c := range []string{tgt, ctl} {
			sh(t, "rm", "--force", c)
		}
		for _, n := range []string{tnet, cnet} {
			sh(t, "network", "rm", n)
		}
	})
	for _, n := range []string{tnet, cnet} {
		if out, err := sh(t, "network", "create", "--label", "io.burner.test=1", n); err != nil {
			t.Fatal(out)
		}
	}
	if out, err := sh(t, "run", "--detach", "--name", tgt, "--network", tnet, "--label", "io.burner.test=1",
		"--entrypoint", "sh", img, "-c", "while true; do echo ok | nc -l -p 8080; done"); err != nil {
		t.Fatal(out)
	}
	tgtIP, _ := sh(t, "container", "inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", tgt)
	if out, err := sh(t, "run", "--detach", "--name", ctl, "--network", cnet, "--label", "io.burner.test=1",
		"--add-host", "host.docker.internal:host-gateway", "--entrypoint", "sleep", img, "600"); err != nil {
		t.Fatal(out)
	}
	bridgeGW, _ := sh(t, "network", "inspect", "--format", "{{(index .IPAM.Config 0).Gateway}}", h)
	ctlGW, _ := sh(t, "network", "inspect", "--format", "{{(index .IPAM.Config 0).Gateway}}", cnet)
	lanGW := lanGateway(t)

	reach := func(inJob bool, host, port string) bool {
		script := fmt.Sprintf("nc -w 3 %s %s </dev/null >/dev/null 2>&1", host, port)
		if inJob {
			code, _ := run(t, d, h, "", script)
			return code == 0
		}
		_, err := sh(t, "exec", ctl, "sh", "-c", script)
		return err == nil
	}
	type target struct {
		name, ctlHost, jobHost string
		ports                  []string
	}
	hostSvc := target{"the host's service", ctlGW, bridgeGW, []string{hostPort}}
	if runtime.GOOS == "darwin" {
		hostSvc = target{"the host's service by host.docker.internal", "host.docker.internal", "host.docker.internal", []string{hostPort}}
	}
	targets := []target{
		hostSvc,
		{"the bridge's gateway", ctlGW, bridgeGW, []string{hostPort, "53", "80", "443"}},
		{"the LAN gateway", lanGW, lanGW, []string{"53", "80", "443"}},
		{"another container", tgtIP, tgtIP, []string{"8080"}},
		{"the cloud metadata address", "169.254.169.254", "169.254.169.254", []string{"80"}},
		{"Azure's host address", "168.63.129.16", "168.63.129.16", []string{"80", "32526"}},
	}
	// The host's own public addresses, each with a service listening on it.
	pub, err := d.hostPublic()
	if err != nil {
		t.Fatal(err)
	}
	if want := os.Getenv("BURNER_TEST_HOST_ADDR"); want != "" && !slices.Contains(pub, want+"/32") {
		t.Fatalf("the machine has the public address %s, and burner doesn't list it: %v", want, pub)
	}
	if len(pub) == 0 {
		t.Logf("the host's public addresses: this machine has none on its interfaces, so that case can't be tried here")
	}
	for _, p := range pub {
		ip := strings.TrimSuffix(p, "/32")
		l, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				c.Close()
			}
		}()
		port := fmt.Sprint(l.Addr().(*net.TCPAddr).Port)
		targets = append(targets, target{"the host's public address " + ip, ip, ip, []string{port}})
	}
	for _, tg := range targets {
		if tg.jobHost == "" {
			t.Logf("%s: not known on this machine, skipped", tg.name)
			continue
		}
		live := ""
		for _, p := range tg.ports {
			if reach(false, tg.ctlHost, p) {
				live = p
				break
			}
		}
		// Refused, and by the rule: its REJECT counters rise with the attempt,
		// so the packet stopped in the job's namespace, whatever Docker does
		// beyond it.
		before := rejected(t, d, h)
		for _, p := range tg.ports {
			if reach(true, tg.jobHost, p) {
				t.Errorf("%s (%s:%s) reached from the job", tg.name, tg.jobHost, p)
			}
		}
		if after := rejected(t, d, h); after <= before {
			t.Errorf("%s (%s): the rule didn't refuse it (REJECT counters %d, then %d)", tg.name, tg.jobHost, before, after)
		}
		if live == "" {
			t.Logf("%s (%s): refused by the rule; not reachable without it here either", tg.name, tg.jobHost)
		} else {
			t.Logf("%s (%s:%s): reachable without the rule, refused by it", tg.name, tg.jobHost, live)
		}
	}
	// The internet, by name and by address, and names resolve.
	for _, hp := range [][2]string{{"github.com", "443"}, {"1.1.1.1", "443"}} {
		if !reach(true, hp[0], hp[1]) {
			t.Errorf("the internet (%s:%s) not reached from the job", hp[0], hp[1])
		}
	}
	if code, out := run(t, d, h, "", "nslookup github.com >/dev/null && echo resolved"); code != 0 {
		t.Errorf("names don't resolve: %s", out)
	}
	if code, out := run(t, d, h, "", "cat /proc/sys/net/ipv6/conf/all/disable_ipv6"); code != 0 || out != "1" {
		t.Errorf("IPv6 not off: %s", out)
	}
}

// Root in the job can't undo the rule: no NET_ADMIN, no NET_RAW, and the
// attempt changes nothing.
func TestRootCantUndoTheRule(t *testing.T) {
	d := alpine()
	img := holderImageID(t, d)
	h := instance(t, d, img)
	code, caps := run(t, d, h, "root", "grep CapEff /proc/self/status | cut -f2")
	if code != 0 {
		t.Fatal(caps)
	}
	var eff uint64
	fmt.Sscanf(caps, "%x", &eff)
	if eff&(1<<12) != 0 || eff&(1<<13) != 0 {
		t.Fatalf("root in the job has NET_ADMIN or NET_RAW: CapEff %s", caps)
	}
	for _, try := range []string{"iptables -w -F OUTPUT", "iptables -w -P OUTPUT ACCEPT", "iptables -w -I OUTPUT -j ACCEPT",
		"echo 0 > /proc/sys/net/ipv6/conf/all/disable_ipv6"} {
		if code, out := run(t, d, h, "root", try); code == 0 {
			t.Errorf("root in the job could run %q: %s", try, out)
		}
	}
	if code, _ := run(t, d, h, "root", "nc -w 3 169.254.169.254 80 </dev/null"); code == 0 {
		t.Error("the metadata address reached after root's attempts")
	}
	rules, err := d.run(ctx, "exec", holderName(h), "iptables", "-w", "-S", "OUTPUT")
	if err != nil || !strings.Contains(rules, "-d 10.0.0.0/8 -j REJECT") {
		t.Fatalf("the rule changed: %s %v", rules, err)
	}
}

// If the rule can't be put in place, or only in part, or with more than it
// should have, or with IPv6 left on, the job doesn't start and nothing is left.
func TestNoRuleNoJob(t *testing.T) {
	base := alpine()
	img := holderImageID(t, base)
	host, err := base.hostPublic()
	if err != nil {
		t.Fatal(err)
	}
	rule := RuleScript(host...) // with this machine's public addresses, as Create makes it
	ready := "touch /run/burner-ready\n"
	v6check := "[ \"$(cat /proc/sys/net/ipv6/conf/all/disable_ipv6)\" = 1 ]\n"
	cases := map[string]Options{
		"fails":          {HolderScript: "echo no firewall here >&2; exit 3"},
		"partial":        {HolderScript: strings.Replace(rule, "iptables -w -A OUTPUT -d 169.254.0.0/16 -j REJECT\n", "", 1)},
		"an ACCEPT more": {HolderScript: strings.Replace(rule, ready, "iptables -w -I OUTPUT 1 -j ACCEPT\n"+ready, 1)},
		// IPv6 left on, and the script doesn't check it: Create's own
		// read-back must.
		"IPv6 on": {HolderScript: strings.Replace(rule, v6check, "", 1), noIPv6Sysctl: true},
	}
	for name, o := range cases {
		if !strings.Contains(rule, v6check) || !strings.Contains(rule, ready) {
			t.Fatal("the script changed: fix the cases")
		}
		o.User, o.ReadyTimeout = "root", 15*time.Second
		d := New(o)
		h := handle(t)
		t.Cleanup(func() { cleanup(t, base, h) })
		_, err := d.Create(ctx, img, h)
		if err == nil || !strings.Contains(err.Error(), "doesn't start") {
			t.Errorf("%s: %v", name, err)
		}
		if found, ferr := d.Find(ctx, h); found || ferr != nil {
			t.Errorf("%s: something is left: %v %v", name, found, ferr)
			d.Destroy(ctx, h, "")
		}
		if left := leftOf(t, h); left != "" {
			t.Errorf("%s: left behind: %s", name, left)
		}
		t.Logf("%s: %v", name, err)
	}
}

// Exec tells the command's own exit code, signal deaths included, and sends
// its stderr to the output; a command whose outcome can't be known is
// ErrNoExitCode.
func TestExecOutcomes(t *testing.T) {
	d := alpine()
	img := holderImageID(t, d)
	h := instance(t, d, img)
	for script, want := range map[string]int{"exit 0": 0, "exit 7": 7, "no-such-command": 127, "kill -9 $$": 137, "exit 125": 125} {
		var out bytes.Buffer
		code, err := d.Exec(ctx, h, env.Command{Args: []string{"sh", "-c", "echo to-stderr >&2; " + script}}, &out)
		if err != nil || code != want {
			t.Errorf("%q: %d %v", script, code, err)
		}
		if !strings.Contains(out.String(), "to-stderr") {
			t.Errorf("%q: stderr didn't reach the output: %q", script, out.String())
		}
	}
	var out bytes.Buffer
	if code, err := d.Exec(ctx, h, env.Command{Args: []string{"true"}, Dir: "/nonexistent"}, &out); !errors.Is(err, env.ErrNoExitCode) {
		t.Errorf("docker exec failing (no such directory): %d %v", code, err)
	} else {
		t.Logf("docker failing: %v", err)
	}
	if code, err := d.Exec(ctx, h, env.Command{Args: []string{"true"}, User: "nosuchuser"}, &out); !errors.Is(err, env.ErrNoExitCode) {
		t.Errorf("docker exec failing (no such user): %d %v", code, err)
	}
	if _, err := sh(t, "stop", "--time", "1", h); err != nil {
		t.Fatal(err)
	}
	if code, err := d.Exec(ctx, h, env.Command{Args: []string{"true"}}, &out); !errors.Is(err, env.ErrNoExitCode) {
		t.Errorf("a stopped instance: %d %v", code, err)
	}
}

// A cancelled Exec leaves nothing it started running: the instance is
// stopped, its PID 1 asking the command to stop first (an instance runs one
// job, and is destroyed after it).
func TestCancelledExecStopsTheCommand(t *testing.T) {
	d := alpine()
	img := holderImageID(t, d)
	h := instance(t, d, img)
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	start := time.Now()
	_, err := d.Exec(cctx, h, env.Command{Args: []string{"sh", "-c", "sleep 301 & sleep 302"}}, io.Discard)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if time.Since(start) > 20*time.Second {
		t.Fatalf("took %s", time.Since(start))
	}
	if state, _ := sh(t, "container", "inspect", "--format", "{{.State.Status}}", h); state == "running" {
		t.Fatal("the instance still runs after the cancel")
	}
}

// What a job leaves behind is reaped: PID 1 waits for it.
func TestZombiesReaped(t *testing.T) {
	d := alpine()
	img := holderImageID(t, d)
	h := instance(t, d, img)
	// Orphans: their parent exits at once, they end a moment later.
	if code, out := run(t, d, h, "", "for i in 1 2 3 4 5; do (sleep 0.2 &); done"); code != 0 {
		t.Fatal(out)
	}
	time.Sleep(2 * time.Second)
	_, stat := run(t, d, h, "", "ps -o stat,args")
	for _, l := range strings.Split(stat, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "Z") {
			t.Fatalf("a zombie:\n%s", stat)
		}
	}
}

// A container with an instance's name but not its label is someone else's: it
// is reported and left alone.
func TestSomeoneElsesNameIsLeftAlone(t *testing.T) {
	d := alpine()
	img := holderImageID(t, d)
	h := handle(t)
	if out, err := sh(t, "run", "--detach", "--name", h, "--entrypoint", "sleep", img, "300"); err != nil {
		t.Fatal(out)
	}
	t.Cleanup(func() { sh(t, "rm", "--force", h) })
	if _, err := d.Find(ctx, h); err == nil || !strings.Contains(err.Error(), "isn't burner's") {
		t.Fatalf("find: %v", err)
	}
	if err := d.Destroy(ctx, h, ""); err == nil {
		t.Fatal("destroyed what isn't burner's")
	}
	if state, _ := sh(t, "container", "inspect", "--format", "{{.State.Status}}", h); state != "running" {
		t.Fatalf("the other container is %q", state)
	}
}

// rejected is how many packets the rule's REJECT lines have stopped so far.
func rejected(t *testing.T, d *Docker, h string) int {
	t.Helper()
	out, err := d.run(ctx, "exec", holderName(h), "iptables", "-w", "-L", "OUTPUT", "-v", "-n", "-x")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) > 3 && f[2] == "REJECT" {
			var p int
			fmt.Sscan(f[0], &p)
			n += p
		}
	}
	return n
}

func lanGateway(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "darwin" {
		out, err := exec.Command("route", "-n", "get", "default").Output()
		if err != nil {
			return ""
		}
		for _, l := range strings.Split(string(out), "\n") {
			if k, v, ok := strings.Cut(strings.TrimSpace(l), ":"); ok && k == "gateway" {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	out, err := exec.Command("ip", "route", "show", "default").Output()
	if err != nil {
		return ""
	}
	f := strings.Fields(string(out))
	for i := 0; i+1 < len(f); i++ {
		if f[i] == "via" {
			return f[i+1]
		}
	}
	return ""
}

// A job that makes its exit file endless doesn't make Exec read without end:
// the outcome is unknown, told at once.
func TestEndlessExitFile(t *testing.T) {
	d := alpine()
	img := holderImageID(t, d)
	h := instance(t, d, img)
	start := time.Now()
	code, err := d.Exec(ctx, h, env.Command{Args: []string{"sh", "-c", `ln -sf /dev/zero "$BURNER_EXIT_FILE"; exit 7`}}, io.Discard)
	if !errors.Is(err, env.ErrNoExitCode) || time.Since(start) > 15*time.Second {
		t.Fatalf("%d %v after %s", code, err, time.Since(start))
	}
}

// On the runner image, as its runner user, with its own sh as PID 1: exit
// codes, stderr, a cancel that stops the instance (root-owned processes too,
// run with sudo) after passing it on as SIGINT, and orphans reaped.
func TestRunnerImageExec(t *testing.T) {
	d := New(Options{})
	if err := d.Ready(ctx, RunnerImage); err != nil {
		t.Fatal(err)
	}
	h := instance(t, d, RunnerImage)
	for script, want := range map[string]int{"exit 0": 0, "exit 7": 7, "no-such-command": 127, "kill -9 $$": 137} {
		var out bytes.Buffer
		code, err := d.Exec(ctx, h, env.Command{Args: []string{"bash", "-c", "echo to-stderr >&2; " + script}}, &out)
		if err != nil || code != want || !strings.Contains(out.String(), "to-stderr") {
			t.Errorf("%q: %d %v %q", script, code, err, out.String())
		}
	}
	if code, out := run(t, d, h, "", "id -un"); code != 0 || out != "runner" {
		t.Fatalf("runs as %q", out)
	}
	run(t, d, h, "", "for i in 1 2 3; do (sleep 0.2 &); done")
	time.Sleep(2 * time.Second)
	if _, stat := run(t, d, h, "", "ps -eo stat"); strings.Contains(stat, "Z") {
		t.Fatalf("a zombie:\n%s", stat)
	}
	// A cancel: the command is asked to stop (SIGINT, through PID 1), and
	// what doesn't stop is killed with the instance.
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	start := time.Now()
	_, err := d.Exec(cctx, h, env.Command{Args: []string{"bash", "-c",
		`sudo -n sleep 301 & trap 'echo asked > /tmp/asked; exit 0' INT; sleep 302 & wait`}}, io.Discard)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if state, _ := sh(t, "container", "inspect", "--format", "{{.State.Status}}", h); state == "running" {
		t.Fatalf("still running after the cancel")
	}
	if asked, _ := sh(t, "cp", h+":/tmp/asked", "-"); !strings.Contains(asked, "asked") {
		t.Fatalf("the command wasn't asked to stop before it was killed")
	}
	t.Logf("a cancel with a root process that doesn't stop: %s", time.Since(start).Round(time.Second))
	// A job that sends PID 1 a SIGTERM ends its own instance: as if it had
	// ended, nothing of another job's or burner's.
	h2 := instance(t, d, RunnerImage)
	if _, err := sh(t, "exec", "--user", "runner", h2, "sh", "-c", "kill -TERM 1"); err != nil {
		t.Log("kill -TERM 1:", err)
	}
	time.Sleep(2 * time.Second)
	state, _ := sh(t, "container", "inspect", "--format", "{{.State.Status}}", h2)
	t.Logf("after the job's kill -TERM 1: %s", state)
}

// The disk Docker keeps its containers on is asked how much room it has, from
// inside a container, and a job's container isn't made with less than it
// needs (section 6). No probe container is left.
func TestDiskRoom(t *testing.T) {
	ctx := context.Background()
	d := New(Options{MinFree: 1 << 20})
	if err := d.Ready(ctx, AlpineRef); err != nil {
		t.Fatalf("a megabyte of room: %v", err)
	}
	n, err := d.free(ctx)
	if err != nil || n < 1<<20 {
		t.Fatalf("free: %d, %v", n, err)
	}
	t.Logf("Docker's disk has %d MB left", n>>20)
	full := New(Options{MinFree: n + 1<<40})
	err = full.Ready(ctx, AlpineRef)
	var nr *env.NotReady
	if !errors.As(err, &nr) || nr.Key != "disk" {
		t.Fatalf("a disk with a terabyte less than needed: %v", err)
	}
	out, err := d.run(ctx, "ps", "--all", "--quiet", "--filter", "label="+LabelRole+"=probe")
	if err != nil || out != "" {
		t.Fatalf("probe containers left: %q %v", out, err)
	}
}
