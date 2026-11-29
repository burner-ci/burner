//go:build github

// The adapter against GitHub, on a private test repository the person running
// it administers. Every scale set and runner a test makes, it removes.
//
//	BURNER_TEST_REPO=owner/name go test -tags github -run 'TestRealForge' ./internal/forge/github
package github

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/burner-ci/burner/internal/forge"
)

func testRepo(t *testing.T) forge.Repo {
	t.Helper()
	name := os.Getenv("BURNER_TEST_REPO")
	if name == "" {
		t.Skip("set BURNER_TEST_REPO to a private repository you administer")
	}
	r, err := forge.ParseRepo(name)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func testName() string {
	b := make([]byte, 4)
	rand.Read(b)
	return "burner-test-" + hex.EncodeToString(b)
}

// testQueue makes a scale set and removes it when the test ends.
func testQueue(t *testing.T, f *Forge, r forge.Repo) forge.Queue {
	t.Helper()
	name := testName()
	q, err := f.Queue(context.Background(), r, name, []string{name, "self-hosted", "Linux", "ARM64"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.DeleteQueue(context.Background(), r, q.ID); err != nil {
			t.Errorf("deleting scale set %d: %v", q.ID, err)
		}
	})
	return q
}

func waitFor(t *testing.T, ev <-chan forge.Event, kind forge.EventKind, within time.Duration) forge.Event {
	t.Helper()
	deadline := time.After(within)
	for {
		select {
		case e := <-ev:
			if e.Kind == kind {
				return e
			}
		case <-deadline:
			t.Fatalf("no event %d within %s", kind, within)
		}
	}
}

// A scale set has its own labels and no others; asking again is the same one.
func TestRealForgeQueue(t *testing.T) {
	r := testRepo(t)
	f := NewForge()
	q := testQueue(t, f, r)
	if !sameLabels(q.Labels, []string{q.Name, "self-hosted", "Linux", "ARM64"}) {
		t.Fatalf("labels %v", q.Labels)
	}
	again, err := f.Queue(context.Background(), r, q.Name, q.Labels)
	if err != nil || again.ID != q.ID {
		t.Fatalf("%+v %v", again, err)
	}
	t.Logf("scale set %d %s, labels %v", q.ID, q.Name, q.Labels)
}

// A second session on a scale set is refused, whatever its owner name; a
// session closed cleanly frees the scale set at once.
func TestRealForgeSecondSession(t *testing.T) {
	r := testRepo(t)
	f := NewForge()
	f.Backoff = 2 * time.Second
	q := testQueue(t, f, r)
	ctxA, stopA := context.WithCancel(context.Background())
	evA := make(chan forge.Event, 100)
	doneA := make(chan error, 1)
	go func() { doneA <- f.Watch(ctxA, r, q, "burner-test-a", func() int { return 1 }, evA) }()
	if e := waitFor(t, evA, forge.EventStats, 30*time.Second); !e.Fresh {
		t.Fatal("first counts not fresh")
	}
	ctxB, stopB := context.WithCancel(context.Background())
	defer stopB()
	evB := make(chan forge.Event, 100)
	doneB := make(chan error, 1)
	go func() { doneB <- f.Watch(ctxB, r, q, "burner-test-b", func() int { return 1 }, evB) }()
	held := waitFor(t, evB, forge.EventSessionHeld, 30*time.Second)
	t.Logf("second session: %v", held.Err)
	stopA()
	<-doneA
	start := time.Now()
	if e := waitFor(t, evB, forge.EventStats, 30*time.Second); !e.Fresh {
		t.Fatal("not fresh")
	}
	t.Logf("after a clean stop, the next session opened in %s", time.Since(start).Round(time.Second))
	stopB()
	<-doneB
}

// A killed listener's session holds the scale set for over a minute.
func TestRealForgeKilledSessionHolds(t *testing.T) {
	r := testRepo(t)
	f := NewForge()
	f.Backoff = 5 * time.Second
	q := testQueue(t, f, r)
	cmd := exec.Command(os.Args[0], "-test.run=^TestRealForgeHelperWatch$", "-test.v")
	cmd.Env = append(os.Environ(), "BURNER_HELPER_QUEUE="+strconv.Itoa(q.ID), "BURNER_HELPER_QUEUE_NAME="+q.Name)
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(out)
	for sc.Scan() {
		if strings.Contains(sc.Text(), "HELPER FRESH") {
			break
		}
	}
	cmd.Process.Signal(syscall.SIGKILL)
	cmd.Wait()
	killed := time.Now()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	ev := make(chan forge.Event, 100)
	done := make(chan error, 1)
	go func() { done <- f.Watch(ctx, r, q, "burner-test-after", func() int { return 1 }, ev) }()
	waitFor(t, ev, forge.EventSessionHeld, 30*time.Second)
	waitFor(t, ev, forge.EventStats, 4*time.Minute)
	held := time.Since(killed)
	t.Logf("a killed listener's session held the scale set for %s", held.Round(time.Second))
	if held < time.Minute {
		t.Errorf("held only %s", held)
	}
	stop()
	<-done
}

func TestRealForgeHelperWatch(t *testing.T) {
	id, _ := strconv.Atoi(os.Getenv("BURNER_HELPER_QUEUE"))
	if id == 0 {
		t.Skip("run by TestRealForgeKilledSessionHolds")
	}
	r := testRepo(t)
	f := NewForge()
	ev := make(chan forge.Event, 100)
	go f.Watch(context.Background(), r, forge.Queue{ID: id, Name: os.Getenv("BURNER_HELPER_QUEUE_NAME")}, "burner-test-killed",
		func() int { return 1 }, ev)
	for e := range ev {
		if e.Kind == forge.EventStats && e.Fresh {
			os.Stdout.WriteString("HELPER FRESH\n")
		}
	}
}

// A one-job runner: registered, listed, found by name, removed; removing it
// again is success. Deleting a scale set removes the runners left on it.
func TestRealForgeRunners(t *testing.T) {
	r := testRepo(t)
	f := NewForge()
	q := testQueue(t, f, r)
	ctx := context.Background()
	one, err := f.NewRunner(ctx, r, q.ID, q.Name+"-r1")
	if err != nil {
		t.Fatal(err)
	}
	if one.Secret == "" || one.ID <= 0 {
		t.Fatalf("%+v", one)
	}
	id, found, err := f.FindRunner(ctx, r, one.Name)
	if err != nil || !found || id != one.ID {
		t.Fatal(id, found, err)
	}
	if err := f.RemoveRunner(ctx, r, one.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.RemoveRunner(ctx, r, one.ID); err != nil {
		t.Fatalf("gone already: %v", err)
	}
	if _, found, err := f.FindRunner(ctx, r, one.Name); err != nil || found {
		t.Fatal("still registered", err)
	}
	two, err := f.NewRunner(ctx, r, q.ID, q.Name+"-r2")
	if err != nil {
		t.Fatal(err)
	}
	// A name the repo has already is refused.
	if dup, err := f.NewRunner(ctx, r, q.ID, two.Name); err == nil {
		t.Errorf("a second runner named %s: %+v", two.Name, dup)
		f.RemoveRunner(ctx, r, dup.ID)
	} else {
		t.Logf("a name taken twice: %v", err)
	}
	if err := f.DeleteQueue(ctx, r, q.ID); err != nil {
		t.Fatal(err)
	}
	if _, found, err := f.FindRunner(ctx, r, two.Name); err != nil || found {
		t.Error("deleting the scale set left its runner", err)
		f.RemoveRunner(ctx, r, two.ID)
	}
	if err := f.DeleteQueue(ctx, r, q.ID); err != nil {
		t.Errorf("deleting a scale set that is gone: %v", err)
	}
}

// A scale set deleted while watched ends Watch with forge.ErrNoQueue: GitHub
// goes on answering its long poll, empty, and Watch learns it by asking. A
// Watch begun on a deleted scale set ends the same way.
func TestRealForgeQueueDeletedWhileWatched(t *testing.T) {
	r := testRepo(t)
	f := NewForge()
	f.Backoff, f.QueueCheck = 2*time.Second, 10*time.Second
	q := testQueue(t, f, r)
	watchUntilGone := func(what string) {
		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		ev := make(chan forge.Event, 100)
		done := make(chan error, 1)
		go func() { done <- f.Watch(ctx, r, q, "burner-test", func() int { return 1 }, ev) }()
		if what == "watched" {
			waitFor(t, ev, forge.EventStats, 30*time.Second)
			if err := f.DeleteQueue(context.Background(), r, q.ID); err != nil {
				t.Fatal(err)
			}
		}
		start := time.Now()
		deadline := time.After(3 * time.Minute)
		for {
			select {
			case e := <-ev:
				t.Logf("%s: %s: event %d %v", what, time.Since(start).Round(time.Second), e.Kind, e.Err)
			case err := <-done:
				if !errors.Is(err, forge.ErrNoQueue) {
					t.Fatalf("%s: Watch ended with %v", what, err)
				}
				t.Logf("%s: Watch ended after %s: %v", what, time.Since(start).Round(time.Second), err)
				return
			case <-deadline:
				t.Fatalf("%s: Watch goes on, 3 minutes after its scale set was deleted", what)
			}
		}
	}
	watchUntilGone("watched")
	watchUntilGone("begun after")
}

// The jobs tests need a workflow in the test repository, named by
// BURNER_TEST_WORKFLOW, that runs on workflow_dispatch with two inputs: label,
// the one label every job asks for, and n, a JSON list with one entry per job
// (a matrix); and run-name: the label, by which the test finds its run:
//
//	name: jobs
//	run-name: ${{ inputs.label }}
//	on: {workflow_dispatch: {inputs: {label: {required: true}, n: {required: true}}}}
//	jobs:
//	  job:
//	    strategy: {matrix: {n: "${{ fromJSON(inputs.n) }}"}}
//	    runs-on: ["${{ inputs.label }}"]
//	    steps: [{run: "echo $RUNNER_NAME"}]
func testWorkflow(t *testing.T) string {
	t.Helper()
	w := os.Getenv("BURNER_TEST_WORKFLOW")
	if w == "" {
		t.Skip("set BURNER_TEST_WORKFLOW to the jobs workflow's file name")
	}
	return w
}

// call is a REST call with a JSON body, for what only the tests ask.
func call(t *testing.T, f *Forge, method, path string, body any, v any) {
	t.Helper()
	tok, err := f.API.Token(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, f.API.Base+path, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := f.API.client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, out)
	}
	if v != nil {
		if err := json.Unmarshal(out, v); err != nil {
			t.Fatal(err)
		}
	}
}

// dispatch starts the jobs workflow with n jobs on label, and returns its run's
// ID; the run is cancelled when the test ends.
func dispatch(t *testing.T, f *Forge, r forge.Repo, workflow, label string, n int, extra ...string) int64 {
	t.Helper()
	var info struct {
		DefaultBranch string `json:"default_branch"`
	}
	call(t, f, "GET", "/repos/"+r.String(), nil, &info)
	list := make([]int, n)
	for i := range list {
		list[i] = i + 1
	}
	ns, _ := json.Marshal(list)
	inputs := map[string]string{"label": label, "n": string(ns)}
	for i := 0; i+1 < len(extra); i += 2 {
		inputs[extra[i]] = extra[i+1]
	}
	call(t, f, "POST", "/repos/"+r.String()+"/actions/workflows/"+workflow+"/dispatches",
		map[string]any{"ref": info.DefaultBranch, "inputs": inputs}, nil)
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		var runs struct {
			Runs []struct {
				ID    int64  `json:"id"`
				Title string `json:"display_title"`
			} `json:"workflow_runs"`
		}
		call(t, f, "GET", "/repos/"+r.String()+"/actions/workflows/"+workflow+"/runs?event=workflow_dispatch&per_page=20", nil, &runs)
		for _, x := range runs.Runs {
			if x.Title == label {
				id := x.ID
				t.Cleanup(func() { cancelRun(t, f, r, id) })
				return id
			}
		}
		time.Sleep(3 * time.Second)
	}
	t.Fatalf("no run for %s", label)
	return 0
}

// cancelRun cancels a run and waits until it has ended.
func cancelRun(t *testing.T, f *Forge, r forge.Repo, id int64) {
	t.Helper()
	var run struct {
		Status string `json:"status"`
	}
	for i := 0; i < 40; i++ {
		call(t, f, "GET", fmt.Sprintf("/repos/%s/actions/runs/%d", r, id), nil, &run)
		if run.Status == "completed" {
			return
		}
		if i%10 == 0 {
			path := "cancel"
			if i > 0 {
				path = "force-cancel"
			}
			tok, _ := f.API.Token(context.Background())
			req, _ := http.NewRequest("POST", fmt.Sprintf("%s/repos/%s/actions/runs/%d/%s", f.API.Base, r, id, path), nil)
			req.Header.Set("Authorization", "Bearer "+tok)
			if resp, err := f.API.client().Do(req); err == nil {
				resp.Body.Close()
			}
		}
		time.Sleep(3 * time.Second)
	}
	t.Errorf("run %d not ended: %s", id, run.Status)
}

type jobInfo struct {
	ID         int64  `json:"id"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	RunnerName string `json:"runner_name"`
}

func runJobs(t *testing.T, f *Forge, r forge.Repo, run int64) []jobInfo {
	var jobs struct {
		Jobs []jobInfo `json:"jobs"`
	}
	call(t, f, "GET", fmt.Sprintf("/repos/%s/actions/runs/%d/jobs", r, run), nil, &jobs)
	return jobs.Jobs
}

// watchStats runs Watch with a capacity, and returns the latest counts seen
// and every job assigned, as the watch goes on.
type watched struct {
	mu       sync.Mutex
	last     forge.Stats
	maxAssig int
	assigned []string
	fresh    bool
	log      []string // every event but counts, with when it came
	start    time.Time
}

func (w *watched) get() (forge.Stats, int, []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.last, w.maxAssig, slices.Clone(w.assigned)
}

func watchQueue(t *testing.T, f *Forge, r forge.Repo, q forge.Queue, capacity func() int) *watched {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	ev := make(chan forge.Event, 100)
	done := make(chan error, 1)
	go func() { done <- f.Watch(ctx, r, q, "burner-test", capacity, ev) }()
	w := &watched{start: time.Now()}
	go func() {
		for e := range ev {
			w.mu.Lock()
			if e.Kind != forge.EventStats {
				w.log = append(w.log, fmt.Sprintf("%s kind=%d job=%s runner=%s result=%s err=%v",
					time.Since(w.start).Round(time.Second), e.Kind, e.JobID, e.RunnerName, e.Result, e.Err))
			}
			switch e.Kind {
			case forge.EventStats:
				w.last, w.maxAssig = e.Stats, max(w.maxAssig, e.Stats.Assigned)
				w.fresh = w.fresh || e.Fresh
			case forge.EventJobAssigned:
				w.assigned = append(w.assigned, e.JobID)
			}
			w.mu.Unlock()
		}
	}()
	t.Cleanup(func() { stop(); <-done })
	deadline := time.Now().Add(time.Minute)
	for time.Now().Before(deadline) {
		w.mu.Lock()
		ok := w.fresh
		w.mu.Unlock()
		if ok {
			return w
		}
		time.Sleep(time.Second)
	}
	t.Fatal("no session")
	return nil
}

// The capacity a listener tells GitHub is the most jobs the scale set may have
// assigned, running ones included, not its free room: with two jobs queued,
// two are assigned at capacity 2, and one at capacity 1.
func TestRealForgeCapacityIsTotal(t *testing.T) {
	r := testRepo(t)
	wf := testWorkflow(t)
	f := NewForge()
	f.Backoff = 2 * time.Second
	for _, capacity := range []int{2, 1} {
		t.Run(strconv.Itoa(capacity), func(t *testing.T) {
			q := testQueue(t, f, r)
			w := watchQueue(t, f, r, q, func() int { return capacity })
			dispatch(t, f, r, wf, q.Name, 2)
			// Counts come with messages; give GitHub two long polls to assign
			// what it will.
			deadline := time.Now().Add(150 * time.Second)
			for time.Now().Before(deadline) {
				if _, _, a := w.get(); len(a) >= capacity {
					break
				}
				time.Sleep(2 * time.Second)
			}
			if capacity == 1 {
				time.Sleep(60 * time.Second) // and a while more, for a second one that mustn't come
			}
			last, most, assigned := w.get()
			t.Logf("capacity %d: %d jobs assigned, counts %+v, most assigned at once %d", capacity, len(assigned), last, most)
			if len(assigned) != capacity || most != capacity {
				t.Errorf("capacity %d: %d assigned (most %d), want %d", capacity, len(assigned), most, capacity)
			}
		})
	}
}

// An assigned job no runner ever takes, watched for BURNER_TEST_NO_RUNNER
// minutes (20 by default): a second scale set with the same label and room
// listens all along, so a job that went back to GitHub's queue would be
// assigned to it.
func TestRealForgeAssignedNoRunner(t *testing.T) {
	r := testRepo(t)
	wf := testWorkflow(t)
	minutes := 20
	if s := os.Getenv("BURNER_TEST_NO_RUNNER"); s != "" {
		minutes, _ = strconv.Atoi(s)
	} else if testing.Short() {
		t.Skip("takes 20 minutes")
	}
	f := NewForge()
	f.Backoff = 2 * time.Second
	label := testName()
	ctx := context.Background()
	mk := func(name string) forge.Queue {
		q, err := f.Queue(ctx, r, name, []string{label})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := f.DeleteQueue(context.Background(), r, q.ID); err != nil {
				t.Errorf("deleting scale set %d: %v", q.ID, err)
			}
		})
		return q
	}
	a, b := mk(label+"-a"), mk(label+"-b")
	wa := watchQueue(t, f, r, a, func() int { return 1 })
	run := dispatch(t, f, r, wf, label, 1)
	start := time.Now()
	for len(func() []string { _, _, x := wa.get(); return x }()) == 0 {
		if time.Since(start) > 3*time.Minute {
			t.Fatal("never assigned")
		}
		time.Sleep(2 * time.Second)
	}
	t.Logf("assigned to A after %s", time.Since(start).Round(time.Second))
	wb := watchQueue(t, f, r, b, func() int { return 1 })
	end := start.Add(time.Duration(minutes) * time.Minute)
	defer func() {
		for _, x := range []struct {
			n string
			w *watched
		}{{"A", wa}, {"B", wb}} {
			x.w.mu.Lock()
			t.Logf("%s's events: %v", x.n, x.w.log)
			x.w.mu.Unlock()
		}
	}()
	var lastA, lastB forge.Stats
	for time.Now().Before(end) {
		time.Sleep(15 * time.Second)
		sa, _, _ := wa.get()
		sb, _, _ := wb.get()
		jobs := runJobs(t, f, r, run)
		if sa.Assigned != lastA.Assigned || sb.Assigned != lastB.Assigned {
			t.Logf("%s: A assigned %d, B assigned %d; job %+v", time.Since(start).Round(time.Second), sa.Assigned, sb.Assigned, jobs)
			lastA, lastB = sa, sb
		}
		if len(jobs) > 0 && jobs[0].Status == "completed" {
			t.Logf("%s: the job ended: %s", time.Since(start).Round(time.Second), jobs[0].Conclusion)
			return
		}
	}
	jobs := runJobs(t, f, r, run)
	t.Logf("after %d minutes, job %+v", minutes, jobs)
}

// runnerImage is GitHub's runner image 2.338.2, by the digest ghcr.io gives.
const runnerImage = "ghcr.io/actions/actions-runner:2.338.2@sha256:6d0b2d80d80f143f77dcb676e50920100bbb547e39e883454d57f45ab8c31300"

// startRunner runs a one-job runner in a throwaway container (BURNER_TEST_DOCKER
// set), removed by its exact name when the test ends. The secret goes in the
// docker command's environment, not its arguments.
func startRunner(t *testing.T, one forge.OneJobRunner) {
	t.Helper()
	if os.Getenv("BURNER_TEST_DOCKER") == "" {
		t.Skip("set BURNER_TEST_DOCKER=1 to run a runner in a throwaway container")
	}
	name := one.Name + "-container"
	t.Cleanup(func() { exec.Command("docker", "rm", "--force", name).Run() })
	cmd := exec.Command("docker", "run", "--detach", "--name", name, "--label", "io.burner.test=1",
		"--env", "ACTIONS_RUNNER_INPUT_JITCONFIG", runnerImage, "/home/runner/run.sh")
	cmd.Env = append(os.Environ(), "ACTIONS_RUNNER_INPUT_JITCONFIG="+one.Secret)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

// A running job counts in the capacity: at capacity 1, with one job running on
// a runner, a second queued job isn't assigned.
func TestRealForgeRunningJobCounts(t *testing.T) {
	r := testRepo(t)
	wf := testWorkflow(t)
	if os.Getenv("BURNER_TEST_DOCKER") == "" {
		t.Skip("set BURNER_TEST_DOCKER=1 to run a runner in a throwaway container")
	}
	f := NewForge()
	f.Backoff = 2 * time.Second
	q := testQueue(t, f, r)
	w := watchQueue(t, f, r, q, func() int { return 1 })
	run := dispatch(t, f, r, wf, q.Name, 2, "sleep", "180")
	start := time.Now()
	for {
		if _, _, a := w.get(); len(a) >= 1 {
			break
		}
		if time.Since(start) > 2*time.Minute {
			t.Fatal("never assigned")
		}
		time.Sleep(2 * time.Second)
	}
	one, err := f.NewRunner(context.Background(), r, q.ID, q.Name+"-r1")
	if err != nil {
		t.Fatal(err)
	}
	startRunner(t, one)
	var running time.Time
	for running.IsZero() {
		for _, j := range runJobs(t, f, r, run) {
			if j.Status == "in_progress" {
				running = time.Now()
			}
		}
		if time.Since(start) > 4*time.Minute {
			t.Fatal("the job never ran")
		}
		time.Sleep(3 * time.Second)
	}
	t.Logf("a job runs after %s", time.Since(start).Round(time.Second))
	// Two long polls and more, the first job running all along.
	for time.Since(running) < 110*time.Second {
		time.Sleep(5 * time.Second)
	}
	last, most, assigned := w.get()
	t.Logf("after %s running: %d assigned, most at once %d, counts %+v; jobs %+v",
		time.Since(running).Round(time.Second), len(assigned), most, last, runJobs(t, f, r, run))
	if len(assigned) != 1 {
		t.Errorf("a second job assigned at capacity 1 with one running: %v", assigned)
	}
	// Ended while its runner is still there to end the job: a runner removed
	// first leaves the run in progress for minutes.
	cancelRun(t, f, r, run)
}
