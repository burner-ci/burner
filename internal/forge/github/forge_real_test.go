//go:build github

// The adapter against GitHub, on a private test repository the person running
// it administers. Every scale set and runner a test makes, it removes.
//
//	BURNER_TEST_REPO=owner/name go test -tags github -run 'TestRealForge' ./internal/forge/github
package github

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"strconv"
	"strings"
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
	if _, found, _ := f.FindRunner(ctx, r, one.Name); found {
		t.Fatal("still registered")
	}
	two, err := f.NewRunner(ctx, r, q.ID, q.Name+"-r2")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.DeleteQueue(ctx, r, q.ID); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := f.FindRunner(ctx, r, two.Name); found {
		t.Error("deleting the scale set left its runner")
		f.RemoveRunner(ctx, r, two.ID)
	}
}
