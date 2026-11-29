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
	"fmt"
	"net"
	"os/exec"
	"runtime"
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
func TestNetworkRule(t *testing.T) {
	d := New(Options{})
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
	d := New(Options{})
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

// If the rule can't be put in place, or only in part, the job doesn't start
// and nothing is left.
func TestNoRuleNoJob(t *testing.T) {
	base := New(Options{})
	img := holderImageID(t, base)
	partial := strings.Replace(RuleScript(), "iptables -w -A OUTPUT -d 169.254.0.0/16 -j REJECT\n", "", 1)
	for name, script := range map[string]string{
		"fails":   "echo no firewall here >&2; exit 3",
		"partial": partial,
		"no ipv6 off": strings.Replace(RuleScript(), "[ \"$(cat /proc/sys/net/ipv6/conf/all/disable_ipv6)\" = 1 ]\n",
			"echo 0 > /dev/null; [ 0 = 1 ]\n", 1),
	} {
		d := New(Options{HolderScript: script, ReadyTimeout: 15 * time.Second})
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
	}
}

// A container with an instance's name but not its label is someone else's: it
// is reported and left alone.
func TestSomeoneElsesNameIsLeftAlone(t *testing.T) {
	d := New(Options{})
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
