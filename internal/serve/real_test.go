//go:build github && docker

// Real jobs on a private test repository the person running them administers,
// in throwaway containers on this machine's Docker:
//
//	BURNER_TEST_REPO=owner/name go test -tags 'github docker' -run TestRealJob -v -timeout 2h ./internal/serve
//
// The repository needs the workflows jobs.yml (inputs label, n, sleep) and
// netcheck.yml (inputs label, targets), each with run-name set to the label.
// Every scale set a test makes, it deletes; every run it starts, it ends.
package serve

import (
	"bufio"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/burner-ci/burner/internal/api"
	"github.com/burner-ci/burner/internal/engine"
	"github.com/burner-ci/burner/internal/forge"
	"github.com/burner-ci/burner/internal/forge/github"
	"github.com/burner-ci/burner/internal/ledger"
)

func testRepo(t *testing.T) string {
	r := os.Getenv("BURNER_TEST_REPO")
	if r == "" {
		t.Skip("set BURNER_TEST_REPO to a private repository you administer")
	}
	return r
}

func gh(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("gh", args...).Output()
	if err != nil {
		msg := ""
		if ee, ok := err.(*exec.ExitError); ok {
			msg = string(ee.Stderr)
		}
		t.Fatalf("gh %v: %v %s", args, err, msg)
	}
	return strings.TrimSpace(string(out))
}

func rnd() string {
	b := make([]byte, 4)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// setup is a config and a state directory for one test: the repo served, a
// pool of size, and a machine name of its own.
type setup struct {
	repo, label, machine string
	config, state        string
}

func newSetup(t *testing.T, pool int) *setup {
	repo := testRepo(t)
	id := gh(t, "api", "repos/"+repo, "--jq", ".id")
	s := &setup{repo: repo, label: "burner-test-" + rnd(), machine: "t" + rnd(),
		config: t.TempDir(), state: t.TempDir()}
	os.WriteFile(filepath.Join(s.config, "config.toml"), []byte(fmt.Sprintf("format = 1\n[pools]\ncontainers = %d\n", pool)), 0o600)
	os.WriteFile(filepath.Join(s.config, "repos.toml"), []byte(fmt.Sprintf(
		"format = 1\n\n[[repo]]\nname = %q\nid = %s\nforge = \"github\"\nenvs = [\"linux\"]\n", repo, id)), 0o600)
	os.WriteFile(filepath.Join(s.state, "machine"), []byte(s.machine+"\n"), 0o600)
	return s
}

// proc is a burner running in its own process, its output in a file.
type proc struct {
	cmd  *exec.Cmd
	out  string
	done chan error
}

func (s *setup) logPath(name string) string { return filepath.Join(s.state, name+".log") }

// start runs the helper (serve.Run, as burner run does) with queues, or the
// default target when none are given.
func (s *setup) start(t *testing.T, name string, queues []string, extraEnv ...string) *proc {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperServe$", "-test.v")
	cmd.Env = append(os.Environ(), "BURNER_HELPER=1", "BURNER_CONFIG="+s.config, "BURNER_STATE="+s.state,
		"BURNER_LABEL="+s.label, "BURNER_QUEUES="+strings.Join(queues, ","))
	cmd.Env = append(cmd.Env, extraEnv...)
	return s.launch(t, cmd, name)
}

func (s *setup) launch(t *testing.T, cmd *exec.Cmd, name string) *proc {
	t.Helper()
	f, err := os.Create(s.logPath(name))
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = f, f
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &proc{cmd: cmd, out: s.logPath(name), done: make(chan error, 1)}
	go func() { p.done <- cmd.Wait(); f.Close() }()
	t.Cleanup(func() {
		if d := os.Getenv("BURNER_TEST_LOGS"); d != "" {
			os.WriteFile(filepath.Join(d, t.Name()+"-"+name+".log"), []byte(p.log()), 0o600)
		}
	})
	t.Cleanup(func() {
		cmd.Process.Signal(syscall.SIGINT)
		select {
		case <-p.done:
		case <-time.After(2 * time.Minute):
			cmd.Process.Kill()
		}
	})
	return p
}

func (p *proc) log() string {
	b, _ := os.ReadFile(p.out)
	return string(b)
}

func (p *proc) wait(t *testing.T, what string, within time.Duration, cond func(log string) bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !cond(p.log()) {
		select {
		case err := <-p.done:
			p.done <- err
			t.Fatalf("burner ended (%v) before: %s\n%s", err, what, p.log())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("not within %s: %s\n%s", within, what, p.log())
		}
		time.Sleep(2 * time.Second)
	}
}

var servingRE = regexp.MustCompile(`serving scale set (\S+) \((\d+)\)`)

// deleteScaleSets deletes every scale set the logs say were made.
func (s *setup) deleteScaleSets(t *testing.T, logs ...string) {
	f := github.NewForge()
	r, _ := forge.ParseRepo(s.repo)
	seen := map[int]bool{}
	for _, l := range logs {
		for _, m := range servingRE.FindAllStringSubmatch(l, -1) {
			id, _ := strconv.Atoi(m[2])
			if seen[id] {
				continue
			}
			seen[id] = true
			if err := f.DeleteQueue(context.Background(), r, id); err != nil {
				t.Errorf("deleting scale set %s (%d): %v", m[1], id, err)
			}
		}
	}
}

// dispatch starts a workflow and returns its run's ID; the run is ended when
// the test ends.
func (s *setup) dispatch(t *testing.T, workflow, label string, inputs map[string]string) int64 {
	t.Helper()
	args := []string{"api", "-X", "POST", "repos/" + s.repo + "/actions/workflows/" + workflow + "/dispatches",
		"-f", "ref=main", "-f", "inputs[label]=" + label}
	for k, v := range inputs {
		args = append(args, "-f", "inputs["+k+"]="+v)
	}
	since := time.Now().UTC().Add(-5 * time.Second).Format(time.RFC3339)
	gh(t, args...)
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		out := gh(t, "api", "repos/"+s.repo+"/actions/runs?event=workflow_dispatch&per_page=30",
			"--jq", fmt.Sprintf(`.workflow_runs[] | select(.display_title == %q and .created_at >= %q) | .id`, label, since))
		if out != "" {
			id, _ := strconv.ParseInt(strings.Fields(out)[0], 10, 64)
			t.Cleanup(func() { s.endRun(t, id) })
			return id
		}
		time.Sleep(3 * time.Second)
	}
	t.Fatalf("no run for %s", label)
	return 0
}

func (s *setup) run(t *testing.T, id int64) (status, conclusion string) {
	out := gh(t, "api", fmt.Sprintf("repos/%s/actions/runs/%d", s.repo, id), "--jq", `.status + " " + (.conclusion // "")`)
	f := strings.Fields(out + " ")
	if len(f) == 1 {
		return f[0], ""
	}
	return f[0], f[1]
}

type jobInfo struct {
	Status, Conclusion, Runner string
}

func (s *setup) jobs(t *testing.T, id int64) []jobInfo {
	out := gh(t, "api", fmt.Sprintf("repos/%s/actions/runs/%d/jobs", s.repo, id), "--jq",
		`.jobs[] | [.status, (.conclusion // "-"), (.runner_name // "-")] | join(" ")`)
	var js []jobInfo
	for _, l := range strings.Split(out, "\n") {
		if f := strings.Fields(l); len(f) == 3 {
			js = append(js, jobInfo{f[0], f[1], f[2]})
		}
	}
	return js
}

func (s *setup) endRun(t *testing.T, id int64) {
	for i := 0; i < 60; i++ {
		if st, _ := s.run(t, id); st == "completed" {
			return
		}
		if i%15 == 0 {
			kind := "cancel"
			if i > 0 {
				kind = "force-cancel"
			}
			exec.Command("gh", "api", "-X", "POST", fmt.Sprintf("repos/%s/actions/runs/%d/%s", s.repo, id, kind)).Run()
		}
		time.Sleep(4 * time.Second)
	}
	t.Errorf("run %d didn't end", id)
}

func (s *setup) waitRun(t *testing.T, id int64, within time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if st, c := s.run(t, id); st == "completed" {
			return c
		}
		time.Sleep(4 * time.Second)
	}
	t.Fatalf("run %d not completed within %s", id, within)
	return ""
}

func (s *setup) waitJob(t *testing.T, id int64, status string, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		for _, j := range s.jobs(t, id) {
			if j.Status == status {
				return
			}
		}
		time.Sleep(3 * time.Second)
	}
	t.Fatalf("no job %s within %s: %+v", status, within, s.jobs(t, id))
}

// attempts is what the ledger holds, read only.
func (s *setup) attempts(t *testing.T) []ledger.Attempt {
	l, err := ledger.Open(s.state, ledger.Options{Self: ledger.ProcessOwner(1, "reader")})
	if err != nil {
		return nil
	}
	all, err := l.Attempts()
	if err != nil {
		t.Fatal(err)
	}
	return all
}

// docker lists what carries burner's label: read only, to show what is left.
func dockerLeft(t *testing.T) string {
	c, _ := exec.Command("docker", "ps", "-a", "--filter", "label=io.burner.handle", "--format", "{{.Names}} {{.Status}}").Output()
	n, _ := exec.Command("docker", "network", "ls", "--filter", "label=io.burner.handle", "--format", "{{.Name}}").Output()
	return strings.TrimSpace(strings.TrimSpace(string(c)) + "\n" + strings.TrimSpace(string(n)))
}

func (s *setup) runnersLeft(t *testing.T) string {
	return gh(t, "api", "repos/"+s.repo+"/actions/runners", "--jq", `[.runners[].name] | join(",")`)
}

// clean waits until the ledger, Docker and GitHub hold nothing of the test's.
func (s *setup) clean(t *testing.T, within time.Duration, p *proc) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		at, dl, rl := len(s.attempts(t)), dockerLeft(t), s.runnersLeft(t)
		if at == 0 && dl == "" && rl == "" {
			t.Logf("afterwards: ledger empty; Docker: nothing with burner's label; GitHub: no runner")
			return
		}
		if time.Now().After(deadline) {
			log := ""
			if p != nil {
				log = p.log()
			}
			t.Fatalf("left after %s: %d attempts, Docker %q, runners %q\n%s", within, at, dl, rl, log)
		}
		time.Sleep(3 * time.Second)
	}
}

func count(log, s string) int { return strings.Count(log, s) }

// TestHelperServe is burner run, in a process of its own, for the tests.
func TestHelperServe(t *testing.T) {
	if os.Getenv("BURNER_HELPER") == "" {
		t.Skip("run by the TestRealJob tests")
	}
	ctx, stop := signalContext()
	defer stop()
	label := os.Getenv("BURNER_LABEL")
	queues := strings.Split(os.Getenv("BURNER_QUEUES"), ",")
	var f *github.Forge
	if path := os.Getenv("BURNER_RECORD"); path != "" {
		// Each request to GitHub, and the permissions GitHub says it takes.
		rec := &recorder{base: http.DefaultTransport, path: path}
		f = github.NewForge()
		f.Transport = rec
		f.API.HTTP.Transport = rec
	}
	err := Run(ctx, Options{ConfigDir: os.Getenv("BURNER_CONFIG"), StateDir: os.Getenv("BURNER_STATE"), Out: os.Stdout, Forge: f,
		Targets: func(machine string, d []engine.Target) []engine.Target {
			arch := map[string]string{"arm64": "ARM64", "amd64": "X64"}[runtime.GOARCH]
			if len(queues) == 1 && queues[0] == "" {
				queues = []string{"burner-test-" + machine}
			}
			var ts []engine.Target
			for _, q := range queues {
				x := d[0]
				x.Queue, x.Labels = q, []string{label, "self-hosted", "Linux", arch}
				ts = append(ts, x)
			}
			return ts
		}})
	if err != nil {
		fmt.Println("burner:", err)
		os.Exit(1)
	}
}

// 1. A job goes from queued to green, by burner run itself; its container,
// network and runner go. A second burner run is refused; Ctrl-C stops it.
func TestRealJob1Green(t *testing.T) {
	s := newSetup(t, 1)
	bin := filepath.Join(t.TempDir(), "burner")
	if out, err := exec.Command("go", "build", "-o", bin, "../../cmd/burner").CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	// burner's dirs are XDG_*_HOME/burner: links to the test's, each in a
	// home of its own.
	cfgHome, stateHome := t.TempDir(), t.TempDir()
	if err := os.Symlink(s.config, filepath.Join(cfgHome, "burner")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(s.state, filepath.Join(stateHome, "burner")); err != nil {
		t.Fatal(err)
	}
	xdg := func(cmd *exec.Cmd) *exec.Cmd {
		cmd.Env = append(os.Environ(), "XDG_CONFIG_HOME="+cfgHome, "XDG_STATE_HOME="+stateHome)
		return cmd
	}
	p := s.launch(t, xdg(exec.Command(bin, "run")), "run")
	p.wait(t, "serving", 2*time.Minute, func(l string) bool { return strings.Contains(l, "serving scale set") })
	defer s.deleteScaleSets(t, p.log())
	second, _ := xdg(exec.Command(bin, "run")).CombinedOutput()
	if !strings.Contains(string(second), "already running") {
		t.Errorf("a second burner run: %s", second)
	} else {
		t.Logf("a second burner run: %s", strings.TrimSpace(string(second)))
	}
	id := s.dispatch(t, "jobs.yml", "burner-linux", map[string]string{"n": "[1]", "sleep": "5"})
	start := time.Now()
	if c := s.waitRun(t, id, 6*time.Minute); c != "success" {
		t.Fatalf("the run: %s\n%s", c, p.log())
	}
	t.Logf("queued to green in %s; jobs %+v", time.Since(start).Round(time.Second), s.jobs(t, id))
	s.clean(t, 2*time.Minute, p)
	p.cmd.Process.Signal(syscall.SIGINT)
	select {
	case err := <-p.done:
		p.done <- err
		t.Logf("Ctrl-C: burner run ended (%v)", err)
	case <-time.After(time.Minute):
		t.Fatal("Ctrl-C didn't stop burner run")
	}
	t.Logf("burner's log:\n%s", p.log())
}

// 2. burner killed with -9 in the middle of a job: after a restart, recovery
// leaves nothing behind.
func TestRealJob2Killed(t *testing.T) {
	s := newSetup(t, 1)
	p := s.start(t, "first", nil)
	p.wait(t, "serving", 2*time.Minute, func(l string) bool { return strings.Contains(l, "serving scale set") })
	id := s.dispatch(t, "jobs.yml", s.label, map[string]string{"n": "[1]", "sleep": "600"})
	s.waitJob(t, id, "in_progress", 4*time.Minute)
	p.cmd.Process.Signal(syscall.SIGKILL)
	<-p.done
	p.done <- nil
	t.Logf("killed with -9 mid-job; what it left: ledger %d attempts, Docker:\n%s", len(s.attempts(t)), dockerLeft(t))
	q := s.start(t, "restart", nil)
	defer s.deleteScaleSets(t, p.log(), q.log())
	q.wait(t, "recovery", 3*time.Minute, func(l string) bool { return strings.Contains(l, "recovery:") })
	s.clean(t, 12*time.Minute, q)
	st, c := s.run(t, id)
	t.Logf("the job's run after the kill: %s %s; jobs %+v\nrestart's log:\n%s", st, c, s.jobs(t, id), q.log())
}

// 3. With the pool at two, three jobs: the third waits, then runs.
func TestRealJob3Pool(t *testing.T) {
	s := newSetup(t, 2)
	p := s.start(t, "run", nil)
	p.wait(t, "serving", 2*time.Minute, func(l string) bool { return strings.Contains(l, "serving scale set") })
	defer s.deleteScaleSets(t, p.log())
	id := s.dispatch(t, "jobs.yml", s.label, map[string]string{"n": "[1,2,3]", "sleep": "60"})
	most, seen := 0, map[string]bool{}
	waited := false
	deadline := time.Now().Add(12 * time.Minute)
	for {
		at := s.attempts(t)
		held := 0
		for _, a := range at {
			seen[a.ID] = true
			if a.HoldsLease() {
				held++
			}
		}
		most = max(most, held)
		js := s.jobs(t, id)
		run, queued := 0, 0
		for _, j := range js {
			switch j.Status {
			case "in_progress":
				run++
			case "queued":
				queued++
			}
		}
		if run == 2 && queued == 1 {
			waited = true
		}
		if st, _ := s.run(t, id); st == "completed" || time.Now().After(deadline) {
			break
		}
		time.Sleep(2 * time.Second)
	}
	c := s.waitRun(t, id, time.Minute)
	t.Logf("run %s; instances at most %d at once, %d attempts in all; the third waited while two ran: %v; jobs %+v",
		c, most, len(seen), waited, s.jobs(t, id))
	if c != "success" || most > 2 || !waited {
		t.Fatalf("pool of two:\n%s", p.log())
	}
	s.clean(t, 2*time.Minute, p)
}

// 4. A job cancelled on GitHub while it runs: its container goes and the
// place is freed.
func TestRealJob4CancelRunning(t *testing.T) {
	s := newSetup(t, 1)
	p := s.start(t, "run", nil)
	p.wait(t, "serving", 2*time.Minute, func(l string) bool { return strings.Contains(l, "serving scale set") })
	defer s.deleteScaleSets(t, p.log())
	id := s.dispatch(t, "jobs.yml", s.label, map[string]string{"n": "[1]", "sleep": "300"})
	s.waitJob(t, id, "in_progress", 4*time.Minute)
	gh(t, "api", "-X", "POST", fmt.Sprintf("repos/%s/actions/runs/%d/cancel", s.repo, id))
	start := time.Now()
	s.clean(t, 3*time.Minute, p)
	_, c := s.run(t, id)
	t.Logf("cancelled while running: everything gone %s after the cancel; run %s", time.Since(start).Round(time.Second), c)
}

// 5. A job cancelled before its runner is ready: the runner is given up,
// nothing is left.
func TestRealJob5CancelEarly(t *testing.T) {
	s := newSetup(t, 1)
	p := s.start(t, "run", nil)
	p.wait(t, "serving", 2*time.Minute, func(l string) bool { return strings.Contains(l, "serving scale set") })
	defer s.deleteScaleSets(t, p.log())
	id := s.dispatch(t, "jobs.yml", s.label, map[string]string{"n": "[1]", "sleep": "300"})
	p.wait(t, "an instance begun", 3*time.Minute, func(l string) bool { return strings.Contains(l, "making instance") })
	gh(t, "api", "-X", "POST", fmt.Sprintf("repos/%s/actions/runs/%d/cancel", s.repo, id))
	s.clean(t, 4*time.Minute, p)
	time.Sleep(30 * time.Second)
	l := p.log()
	t.Logf("instances made: %d; given up: %v; run %v\n%s", count(l, "making instance"),
		strings.Contains(l, ": given up,"), s.jobs(t, id), l)
	if count(l, "making instance") != 1 {
		t.Fatal("more than one instance for a cancelled job")
	}
}

// 6. Two scale sets, one place, two jobs: one runs, the other waits through
// at least one withdrawal by GitHub, then runs; no instance is made and
// destroyed in between.
func TestRealJob6TwoScaleSets(t *testing.T) {
	s := newSetup(t, 1)
	p := s.start(t, "run", []string{"burner-test-" + s.machine + "-a", "burner-test-" + s.machine + "-b"})
	p.wait(t, "serving both", 2*time.Minute, func(l string) bool { return count(l, "serving scale set") == 2 })
	defer s.deleteScaleSets(t, p.log())
	id := s.dispatch(t, "jobs.yml", s.label, map[string]string{"n": "[1,2]", "sleep": "420"})
	s.waitJob(t, id, "in_progress", 4*time.Minute)
	p.wait(t, "a withdrawal", 9*time.Minute, func(l string) bool { return strings.Contains(l, "an assignment ended without a runner") })
	if n := count(p.log(), "making instance"); n != 1 {
		t.Fatalf("%d instances made while the second job waited\n%s", n, p.log())
	}
	c := s.waitRun(t, id, 15*time.Minute)
	l := p.log()
	t.Logf("run %s; instances made %d; withdrawals seen %d; jobs %+v\n%s", c, count(l, "making instance"),
		count(l, "an assignment ended without a runner"), s.jobs(t, id), l)
	if c != "success" || count(l, "making instance") != 2 {
		t.Fatal("two scale sets, one place")
	}
	s.clean(t, 2*time.Minute, p)
}

// 7. A step in a real job tries the network rule's list and fails on each,
// while the internet works.
func TestRealJob7Network(t *testing.T) {
	s := newSetup(t, 1)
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
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	targets := []string{"host.docker.internal:" + port, "172.17.0.1:" + port, "192.168.65.254:53",
		"169.254.169.254:80", "168.63.129.16:80", "100.100.100.100:53"}
	if gw := lanGateway(); gw != "" {
		targets = append(targets, gw+":53", gw+":80")
	}
	if pub, _ := hostPublicV4(); len(pub) > 0 {
		for _, a := range pub {
			targets = append(targets, a+":"+port)
		}
	} else {
		t.Logf("this machine has no public address on its interfaces: that case isn't tried here")
	}
	p := s.start(t, "run", nil)
	p.wait(t, "serving", 2*time.Minute, func(l string) bool { return strings.Contains(l, "serving scale set") })
	defer s.deleteScaleSets(t, p.log())
	id := s.dispatch(t, "netcheck.yml", s.label, map[string]string{"targets": strings.Join(targets, " ")})
	c := s.waitRun(t, id, 6*time.Minute)
	jobID := gh(t, "api", fmt.Sprintf("repos/%s/actions/runs/%d/jobs", s.repo, id), "--jq", ".jobs[0].id")
	var logs []byte
	for i := 0; i < 10 && len(logs) == 0; i++ {
		logs, _ = exec.Command("gh", "api", fmt.Sprintf("repos/%s/actions/jobs/%s/logs", s.repo, jobID)).Output()
		if len(logs) == 0 {
			time.Sleep(5 * time.Second)
		}
	}
	var lines []string
	for _, l := range strings.Split(string(logs), "\n") {
		if strings.Contains(l, "refused ") || strings.Contains(l, "REACHED") || strings.Contains(l, "internet") || strings.Contains(l, "NO INTERNET") {
			f := strings.SplitN(l, "Z ", 2)
			lines = append(lines, f[len(f)-1])
		}
	}
	t.Logf("run %s; the step said:\n%s", c, strings.Join(lines, "\n"))
	if c != "success" {
		t.Fatal("the network rule's list wasn't all refused, or the internet failed")
	}
	s.clean(t, 2*time.Minute, p)
}

// 8. A job that asks for a label burner doesn't serve is left alone.
func TestRealJob8OtherLabel(t *testing.T) {
	s := newSetup(t, 1)
	p := s.start(t, "run", nil)
	p.wait(t, "serving", 2*time.Minute, func(l string) bool { return strings.Contains(l, "serving scale set") })
	defer s.deleteScaleSets(t, p.log())
	other := "burner-nobody-" + rnd()
	id := s.dispatch(t, "jobs.yml", other, map[string]string{"n": "[1]", "sleep": "5"})
	time.Sleep(90 * time.Second)
	at, dl := s.attempts(t), dockerLeft(t)
	t.Logf("after 90 s: run jobs %+v; ledger %d attempts; Docker %q; burner made %d instances",
		s.jobs(t, id), len(at), dl, count(p.log(), "making instance"))
	if len(at) != 0 || dl != "" || count(p.log(), "making instance") != 0 {
		t.Fatal("burner touched a job it doesn't serve")
	}
}

// 9. GitHub unreachable for burner only, for a few minutes, with a job under
// way: the job ends well, nothing is destroyed for lack of an answer, and the
// ledger is right after the reconnect.
func TestRealJob9Outage(t *testing.T) {
	s := newSetup(t, 1)
	px := newProxy(t)
	p := s.start(t, "run", nil, "HTTPS_PROXY=http://"+px.addr, "https_proxy=http://"+px.addr, "NO_PROXY=", "no_proxy=")
	p.wait(t, "serving", 2*time.Minute, func(l string) bool { return strings.Contains(l, "serving scale set") })
	defer s.deleteScaleSets(t, p.log())
	id := s.dispatch(t, "jobs.yml", s.label, map[string]string{"n": "[1]", "sleep": "150"})
	s.waitJob(t, id, "in_progress", 4*time.Minute)
	at := s.attempts(t)
	px.block(true)
	t.Logf("GitHub blocked for burner (its proxy refuses); %d attempts, Docker:\n%s", len(at), dockerLeft(t))
	blocked := time.Now()
	sawJobEndWhileBlocked := false
	for time.Since(blocked) < 4*time.Minute {
		if st, _ := s.run(t, id); st == "completed" {
			sawJobEndWhileBlocked = true
		}
		time.Sleep(10 * time.Second)
	}
	during := dockerLeft(t)
	px.block(false)
	t.Logf("unblocked after %s; the job ended while blocked: %v; Docker then: %q", time.Since(blocked).Round(time.Second), sawJobEndWhileBlocked, during)
	c := s.waitRun(t, id, 5*time.Minute)
	s.clean(t, 5*time.Minute, p)
	l := p.log()
	t.Logf("run %s; burner said GitHub doesn't answer: %v, and answers again: %v\n%s", c,
		strings.Contains(l, "doesn't answer"), strings.Contains(l, "answers again"), l)
	if c != "success" || strings.Contains(l, ": given up,") || !strings.Contains(l, "doesn't answer") ||
		!strings.Contains(l, "answers again") || px.refused() == 0 {
		t.Fatalf("the outage: run %s, refused through the proxy %d", c, px.refused())
	}
}

// The one-job secret: on no command line, in no environment burner made, in
// nothing Docker keeps about the containers, in no log or journal. And the
// runner's credential, taken from a job's container: what it is worth while
// the job runs, and after.
func TestRealJobSecretAndCredential(t *testing.T) {
	s := newSetup(t, 1)
	p := s.start(t, "run", nil)
	p.wait(t, "serving", 2*time.Minute, func(l string) bool { return strings.Contains(l, "serving scale set") })
	defer s.deleteScaleSets(t, p.log())
	id := s.dispatch(t, "jobs.yml", s.label, map[string]string{"n": "[1]", "sleep": "90"})
	s.waitJob(t, id, "in_progress", 4*time.Minute)
	var handle string
	for _, a := range s.attempts(t) {
		handle = a.Handle
	}
	if handle == "" {
		t.Fatal("no attempt")
	}
	// The secret, as the runner's process got it inside the instance (a job
	// can read it there too: section 10).
	env, _ := exec.Command("docker", "exec", handle, "sh", "-c",
		`for f in /proc/[0-9]*/environ; do tr '\0' '\n' < "$f" 2>/dev/null; done | grep '^ACTIONS_RUNNER_INPUT_JITCONFIG=' | head -1`).Output()
	secret := strings.TrimPrefix(strings.TrimSpace(string(env)), "ACTIONS_RUNNER_INPUT_JITCONFIG=")
	if len(secret) < 100 {
		t.Fatalf("the runner's secret wasn't found in its process: %q", secret)
	}
	t.Logf("the secret is in the runner's own process environment inside the instance (%d bytes): set there by the shell that read it", len(secret))
	check := func(what, s string) {
		if strings.Contains(s, secret) {
			t.Errorf("the secret is in %s", what)
		} else {
			t.Logf("not in %s", what)
		}
	}
	insp, _ := exec.Command("docker", "container", "inspect", handle, handle+"-holder").Output()
	check("what Docker keeps about the containers (inspect)", string(insp))
	ps, _ := exec.Command("ps", "-axww", "-o", "pid,args").Output()
	check("any command line on this machine", string(ps))
	if out, err := exec.Command("ps", "-E", "-axww", "-o", "pid,args").Output(); err == nil {
		check("the environments of this machine's processes that ps shows", string(out))
	}
	check("burner's log", p.log())
	filepath.Walk(s.state, func(path string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			b, _ := os.ReadFile(path)
			check(filepath.Base(path), string(b))
		}
		return nil
	})
	// The runner's own credential files, as a job could read them.
	creds, err1 := exec.Command("docker", "exec", handle, "cat", "/home/runner/.credentials").Output()
	keyJSON, err2 := exec.Command("docker", "exec", handle, "cat", "/home/runner/.credentials_rsaparams").Output()
	if err1 != nil || err2 != nil {
		t.Fatalf("the runner's credential files: %v %v", err1, err2)
	}
	during, err := exchange(creds, keyJSON)
	t.Logf("the runner's credential, while the job runs: %s %v", during, err)
	if err != nil || !strings.HasPrefix(during, "200") {
		t.Fatalf("the exchange doesn't work even while the job runs: the test proves nothing (%s %v)", during, err)
	}
	c := s.waitRun(t, id, 5*time.Minute)
	s.clean(t, 3*time.Minute, p)
	after, err := exchange(creds, keyJSON)
	t.Logf("the same credential, after the job (run %s) and its runner are gone: %s %v", c, after, err)
	if err != nil || !(strings.HasPrefix(after, "400") || strings.HasPrefix(after, "401") || strings.HasPrefix(after, "403")) {
		t.Fatalf("after the job: not an authentication refusal (%s %v)", after, err)
	}
}

// exchange asks the runner's token endpoint for an access token with the
// runner's credential, as the runner does, and says what came back.
func exchange(credsJSON, rsaJSON []byte) (string, error) {
	var creds struct {
		Data struct {
			ClientID         string `json:"clientId"`
			AuthorizationURL string `json:"authorizationUrl"`
		} `json:"data"`
	}
	var kp struct {
		D, DP, DQ, Exponent, InverseQ, Modulus, P, Q string
	}
	if err := json.Unmarshal(credsJSON, &creds); err != nil {
		return "", err
	}
	if err := json.Unmarshal(rsaJSON, &kp); err != nil {
		return "", err
	}
	u, err := url.Parse(creds.Data.AuthorizationURL)
	if err != nil || u.Scheme != "https" || !strings.HasSuffix(u.Hostname(), ".actions.githubusercontent.com") {
		return "", fmt.Errorf("the token URL %q isn't GitHub's", creds.Data.AuthorizationURL)
	}
	bi := func(s string) *big.Int {
		b, _ := base64.StdEncoding.DecodeString(s)
		return new(big.Int).SetBytes(b)
	}
	key := &rsa.PrivateKey{PublicKey: rsa.PublicKey{N: bi(kp.Modulus), E: int(bi(kp.Exponent).Int64())}, D: bi(kp.D),
		Primes: []*big.Int{bi(kp.P), bi(kp.Q)}}
	key.Precompute()
	enc := base64.RawURLEncoding.EncodeToString
	now := time.Now()
	head, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claims, _ := json.Marshal(map[string]any{"sub": creds.Data.ClientID, "iss": creds.Data.ClientID,
		"aud": creds.Data.AuthorizationURL, "jti": rnd() + rnd(), "nbf": now.Unix(),
		"iat": now.Unix(), "exp": now.Add(4 * time.Minute).Unix()}) // GitHub allows 5 minutes at most
	signing := enc(head) + "." + enc(claims)
	h := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, h[:])
	if err != nil {
		return "", err
	}
	form := url.Values{"grant_type": {"client_credentials"},
		"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"},
		"client_assertion":      {signing + "." + enc(sig)}}
	resp, err := http.PostForm(creds.Data.AuthorizationURL, form)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
	msg := string(body)
	if resp.StatusCode == 200 {
		msg = "(an access token)"
	}
	return fmt.Sprintf("%d %s", resp.StatusCode, msg), nil
}

// proxy is a CONNECT proxy burner's HTTPS goes through, which can refuse:
// GitHub unreachable for burner alone.
type proxy struct {
	addr     string
	mu       sync.Mutex
	blocked  bool
	nrefused int
	conns    map[net.Conn]bool
}

func (p *proxy) refused() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.nrefused
}

func newProxy(t *testing.T) *proxy {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	p := &proxy{addr: ln.Addr().String(), conns: map[net.Conn]bool{}}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(c)
		}
	}()
	return p
}

func (p *proxy) block(b bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.blocked = b
	if b {
		for c := range p.conns {
			c.Close()
		}
	}
}

func (p *proxy) serve(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil || req.Method != http.MethodConnect {
		return
	}
	p.mu.Lock()
	blocked := p.blocked
	if blocked {
		p.nrefused++
	}
	p.mu.Unlock()
	if blocked {
		fmt.Fprint(c, "HTTP/1.1 503 Service Unavailable\r\n\r\n")
		return
	}
	up, err := net.DialTimeout("tcp", req.Host, 10*time.Second)
	if err != nil {
		fmt.Fprint(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		return
	}
	defer up.Close()
	p.mu.Lock()
	p.conns[c], p.conns[up] = true, true
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.conns, c)
		delete(p.conns, up)
		p.mu.Unlock()
	}()
	fmt.Fprint(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
	done := make(chan struct{}, 2)
	go func() { io.Copy(up, br); done <- struct{}{} }()
	go func() { io.Copy(c, up); done <- struct{}{} }()
	<-done
}

func lanGateway() string {
	out, err := exec.Command("route", "-n", "get", "default").Output()
	if err != nil {
		out, err = exec.Command("ip", "route", "show", "default").Output()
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
	for _, l := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), ":"); ok && k == "gateway" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// hostPublicV4 is this machine's public IPv4 addresses, as the rule takes them.
func hostPublicV4() ([]string, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok || n.IP.To4() == nil {
			continue
		}
		ip := n.IP.To4()
		if ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || (ip[0] == 100 && ip[1]&0xc0 == 64) {
			continue
		}
		out = append(out, ip.String())
	}
	return out, nil
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// Step 5: status, logs and the host kept awake, on a real job, through the
// local API; and the API gone when burner stops.
func TestRealJobStatusAndLogs(t *testing.T) {
	s := newSetup(t, 1)
	p := s.start(t, "run", nil)
	p.wait(t, "serving", 2*time.Minute, func(l string) bool { return strings.Contains(l, "serving scale set") })
	defer s.deleteScaleSets(t, p.log())
	c := api.Dial(s.state)
	id := s.dispatch(t, "jobs.yml", s.label, map[string]string{"n": "[1]", "sleep": "45"})
	s.waitJob(t, id, "in_progress", 4*time.Minute)
	var st api.Status
	deadline := time.Now().Add(time.Minute)
	for {
		var err error
		st, err = c.Status(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if st.Awake && len(st.Attempts) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("status while the job runs: %+v", st)
		}
		time.Sleep(2 * time.Second)
	}
	t.Logf("status while it runs: process %d, runner %s, %d attempt (%s, %s), awake %v, pool %+v, targets %+v",
		st.PID, st.Runner.Version, len(st.Attempts), st.Attempts[0].Handle, st.Attempts[0].Phase, st.Awake, st.Pools, st.Targets)
	if out, err := exec.Command("pmset", "-g", "assertions").Output(); err == nil {
		for _, l := range strings.Split(string(out), "\n") {
			if strings.Contains(l, "caffeinate") {
				t.Logf("macOS, meanwhile: %s", strings.TrimSpace(l))
			}
		}
	}
	lines, err := c.Logs(context.Background(), 500)
	if err != nil {
		t.Fatal(err)
	}
	jobLines := 0
	for _, l := range lines {
		if strings.Contains(l, " job| ") {
			jobLines++
		}
	}
	if jobLines == 0 {
		t.Fatalf("no runner line in the log, marked as the job's:\n%s", strings.Join(lines, "\n"))
	}
	t.Logf("%d of the log's %d lines are the runner's, marked; one: %s", jobLines, len(lines), func() string {
		for _, l := range lines {
			if strings.Contains(l, " job| ") && strings.Contains(l, "Running job") {
				return l
			}
		}
		return ""
	}())
	if c := s.waitRun(t, id, 5*time.Minute); c != "success" {
		t.Fatal(c)
	}
	s.clean(t, 2*time.Minute, p)
	st, _ = c.Status(context.Background())
	if st.Awake || len(st.History) == 0 {
		t.Fatalf("after: awake %v, history %+v", st.Awake, st.History)
	}
	t.Logf("after: awake %v; history's last: %+v", st.Awake, st.History[len(st.History)-1])
	p.cmd.Process.Signal(syscall.SIGINT)
	<-p.done
	p.done <- nil
	if _, err := c.Status(context.Background()); !errors.Is(err, api.ErrNotRunning) {
		t.Fatalf("after burner stopped: %v", err)
	}
	if _, err := os.Stat(api.Socket(s.state)); err == nil {
		t.Fatal("the socket was left")
	}
}

// Step 5: the attention list, with its command, on a real repo refused (its
// name served under another ID).
func TestRealAttention(t *testing.T) {
	s := newSetup(t, 1)
	out := filepath.Join(t.TempDir(), "calls")
	script := filepath.Join(t.TempDir(), "notify")
	os.WriteFile(script, []byte("#!/bin/sh\nenv | sort >> '"+out+"'\necho --- >> '"+out+"'\n"), 0o755)
	os.WriteFile(filepath.Join(s.config, "config.toml"), []byte(fmt.Sprintf("format = 1\n[pools]\ncontainers = 1\n[attention]\ncommand = [%q]\n", script)), 0o600)
	b, _ := os.ReadFile(filepath.Join(s.config, "repos.toml"))
	re := regexp.MustCompile(`id = (\d+)`)
	m := re.FindSubmatch(b)
	id, _ := strconv.ParseInt(string(m[1]), 10, 64)
	os.WriteFile(filepath.Join(s.config, "repos.toml"), re.ReplaceAll(b, []byte(fmt.Sprintf("id = %d", id+1))), 0o600)
	p := s.start(t, "run", nil, "GH_DEBUG=do-not-pass")
	p.wait(t, "refused", 2*time.Minute, func(l string) bool { return strings.Contains(l, "needs attention") })
	deadline := time.Now().Add(30 * time.Second)
	var calls []byte
	for time.Now().Before(deadline) {
		calls, _ = os.ReadFile(out)
		if len(calls) > 0 {
			break
		}
		time.Sleep(time.Second)
	}
	t.Logf("the attention command got:\n%s", calls)
	if !strings.Contains(string(calls), "BURNER_ATTENTION=appeared") || !strings.Contains(string(calls), "BURNER_ATTENTION_KEY=refused:") {
		t.Fatal("not told")
	}
	if strings.Contains(string(calls), "do-not-pass") || strings.Contains(string(calls), "TOKEN") {
		t.Fatal("the command got burner's environment")
	}
	st, err := api.Dial(s.state).Status(context.Background())
	if err != nil || len(st.Attention) == 0 {
		t.Fatalf("%+v %v", st.Attention, err)
	}
	t.Logf("status: %s: %s; remedy: %s", st.Attention[0].Key, st.Attention[0].Cause, st.Attention[0].Remedy)
}

// recorder writes, for each request, its method, host, path (IDs left out),
// status, and the permissions GitHub says the request takes: nothing else of
// the request or the answer, so never the token.
type recorder struct {
	base http.RoundTripper
	path string
	mu   sync.Mutex
}

var idsRE = regexp.MustCompile(`/[0-9a-fA-F-]{8,}|/\d+`)

func (r *recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := r.base.RoundTrip(req)
	status, perms := "error", ""
	if err == nil {
		status, perms = strconv.Itoa(resp.StatusCode), resp.Header.Get("X-Accepted-GitHub-Permissions")
	}
	line := fmt.Sprintf("%s %s%s %s [%s]\n", req.Method, req.URL.Host, idsRE.ReplaceAllString(req.URL.Path, "/{id}"), status, perms)
	r.mu.Lock()
	defer r.mu.Unlock()
	if fh, ferr := os.OpenFile(r.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); ferr == nil {
		fh.WriteString(line)
		fh.Close()
	}
	return resp, err
}

// The token's permissions: one job, queued to green, with each request to
// GitHub recorded with the permissions GitHub says it takes.
func TestRealPermissions(t *testing.T) {
	s := newSetup(t, 1)
	rec := filepath.Join(t.TempDir(), "requests")
	p := s.start(t, "perm", nil, "BURNER_RECORD="+rec)
	p.wait(t, "serving", 2*time.Minute, func(l string) bool { return strings.Contains(l, "serving scale set") })
	defer s.deleteScaleSets(t, p.log())
	id := s.dispatch(t, "jobs.yml", s.label, map[string]string{"n": "[1]", "sleep": "5"})
	if c := s.waitRun(t, id, 6*time.Minute); c != "success" {
		t.Fatalf("the run: %s\n%s", c, p.log())
	}
	s.clean(t, 2*time.Minute, p)
	p.cmd.Process.Signal(syscall.SIGINT)
	<-p.done
	b, _ := os.ReadFile(rec)
	seen := map[string]int{}
	var order []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if seen[l] == 0 {
			order = append(order, l)
		}
		seen[l]++
	}
	for _, l := range order {
		t.Logf("%3d× %s", seen[l], l)
	}
}
