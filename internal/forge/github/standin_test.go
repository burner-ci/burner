package github

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/burner-ci/burner/internal/forge"
)

// standIn is GitHub's actions service as the scale-set client talks to it,
// small enough to test the adapter's every request in CI: scale sets, one
// message session each, a message queue that hands out jobs while the
// listener's capacity (the X-ScaleSetMaxCapacity header) is above what the
// scale set has assigned, acks, acquisitions and JIT configs.
type standIn struct {
	t   *testing.T
	web *httptest.Server // github: registration token and the actions service's address
	act *httptest.Server // the actions service

	mu             sync.Mutex
	sets           map[int]*ssState
	nextID         int
	capacities     []int // every X-ScaleSetMaxCapacity, in order
	acked          []int
	sessions       int // sessions opened
	closed         int // sessions closed
	ignoreNoUpdate bool
	hangAck        chan struct{} // set: every ack waits for it
	ackWaits       int
	assignedPoll   int    // the index in capacities of the poll that told a job assigned, plus one
	jitName        string // set: the name GitHub answers for a JIT runner
	webHits        int
}

type ssState struct {
	ID      int                 `json:"id"`
	Name    string              `json:"name"`
	Labels  []map[string]string `json:"labels"`
	Setting map[string]bool     `json:"RunnerSetting"`
	session string
	jobs    []*siJob
	pending []string // job messages waiting to be told
	nextMsg int
}

type siJob struct {
	id     int64
	labels []string
	state  string // queued, available, assigned
}

func newStandIn(t *testing.T) *standIn {
	s := &standIn{t: t, sets: map[int]*ssState{}}
	s.act = httptest.NewTLSServer(http.HandlerFunc(s.actions))
	t.Cleanup(s.act.Close)
	s.web = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.webHits++
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v3/repos/octo/demo/actions/runners/registration-token":
			if r.Header.Get("Authorization") != "Bearer "+pat {
				w.WriteHeader(401)
				return
			}
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `{"token":"reg-token","expires_at":%q}`, time.Now().Add(time.Hour).Format(time.RFC3339))
		case "/api/v3/actions/runner-registration":
			fmt.Fprintf(w, `{"url":%q,"token":%q}`, s.act.URL+"/", fakeJWT())
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(s.web.Close)
	return s
}

func (s *standIn) forge() *Forge {
	return &Forge{
		API:       &Client{Base: s.web.URL + "/api/v3", HTTP: s.web.Client(), Token: func(context.Context) (string, error) { return pat, nil }},
		Web:       s.web.URL,
		Transport: s.web.Client().Transport,
		Backoff:   time.Millisecond,
	}
}

// addJob queues a job on a scale set: told as available at the next poll
// that has room.
func (s *standIn) addJob(setID int, labels ...string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	j := &siJob{id: int64(s.nextID), labels: labels, state: "queued"}
	s.sets[setID].jobs = append(s.sets[setID].jobs, j)
	return j.id
}

func (s *standIn) assigned(ss *ssState) int {
	n := 0
	for _, j := range ss.jobs {
		if j.state != "queued" {
			n++
		}
	}
	return n
}

func (s *standIn) stats(ss *ssState) map[string]int {
	avail := 0
	for _, j := range ss.jobs {
		if j.state == "available" {
			avail++
		}
	}
	return map[string]int{"totalAvailableJobs": avail, "totalAssignedJobs": s.assigned(ss)}
}

func (s *standIn) actions(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	body, _ := io.ReadAll(r.Body)
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	const base = "_apis/runtime/runnerscalesets"
	path := strings.Join(parts, "/")
	switch {
	case path == base && r.Method == http.MethodGet:
		name := r.URL.Query().Get("name")
		var out []*ssState
		for _, ss := range s.sets {
			if ss.Name == name {
				out = append(out, ss)
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"count": len(out), "value": out})
	case path == base && r.Method == http.MethodPost:
		ss := &ssState{}
		json.Unmarshal(body, ss)
		s.nextID++
		ss.ID = s.nextID
		if s.ignoreNoUpdate {
			ss.Setting = nil
		}
		s.sets[ss.ID] = ss
		json.NewEncoder(w).Encode(ss)
	case len(parts) == 4 && strings.HasPrefix(path, base+"/"):
		id, _ := strconv.Atoi(parts[3])
		ss, ok := s.sets[id]
		switch {
		case !ok:
			w.WriteHeader(404)
			fmt.Fprint(w, `{"message":"no such scale set"}`)
		case r.Method == http.MethodPatch:
			upd := &ssState{}
			json.Unmarshal(body, upd)
			ss.Labels, ss.Setting = upd.Labels, upd.Setting
			if s.ignoreNoUpdate {
				ss.Setting = nil
			}
			json.NewEncoder(w).Encode(ss)
		case r.Method == http.MethodDelete:
			delete(s.sets, id)
			w.WriteHeader(204)
		}
	case len(parts) >= 5 && parts[4] == "sessions":
		id, _ := strconv.Atoi(parts[3])
		ss, ok := s.sets[id]
		if !ok {
			w.WriteHeader(404)
			return
		}
		switch r.Method {
		case http.MethodPost:
			if ss.session != "" {
				w.WriteHeader(409)
				fmt.Fprint(w, `{"typeName":"TaskAgentSessionConflictException","message":"already has an active session"}`)
				return
			}
			s.sessions++
			ss.session = fmt.Sprintf("00000000-0000-0000-0000-%012d", s.sessions)
			json.NewEncoder(w).Encode(map[string]any{"sessionId": ss.session, "ownerName": "x",
				"messageQueueUrl": s.act.URL + "/queue/" + parts[3], "messageQueueAccessToken": "mq-token",
				"statistics": s.stats(ss)})
		case http.MethodDelete:
			if len(parts) == 6 && parts[5] == ss.session {
				ss.session = ""
				s.closed++
			}
			w.WriteHeader(204)
		}
	case len(parts) == 5 && parts[4] == "acquirejobs":
		id, _ := strconv.Atoi(parts[3])
		ss := s.sets[id]
		var ids []int64
		json.Unmarshal(body, &ids)
		var got []int64
		for _, j := range ss.jobs {
			for _, x := range ids {
				if j.id == x && j.state == "available" {
					j.state = "assigned"
					got = append(got, x)
					ss.pending = append(ss.pending, fmt.Sprintf(`{"messageType":"JobAssigned","runnerRequestId":%d,"jobId":"job-%d","requestLabels":%s}`,
						j.id, j.id, mustJSON(j.labels)))
				}
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"count": len(got), "value": got})
	case len(parts) == 5 && parts[4] == "generatejitconfig":
		var in struct{ Name string }
		json.Unmarshal(body, &in)
		s.nextID++
		if s.jitName != "" {
			in.Name = s.jitName
		}
		cfg := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("jit-config-", 20)))
		json.NewEncoder(w).Encode(map[string]any{"runner": map[string]any{"id": s.nextID, "name": in.Name}, "encodedJITConfig": cfg})
	case len(parts) == 2 && parts[0] == "queue" && r.Method == http.MethodGet:
		id, _ := strconv.Atoi(parts[1])
		ss, ok := s.sets[id]
		if r.Header.Get("Authorization") != "Bearer mq-token" {
			w.WriteHeader(401)
			return
		}
		if !ok {
			// As GitHub: the long poll of a deleted scale set goes on, empty.
			s.mu.Unlock()
			time.Sleep(5 * time.Millisecond)
			s.mu.Lock()
			w.WriteHeader(http.StatusAccepted)
			return
		}
		capacity, _ := strconv.Atoi(r.Header.Get("X-ScaleSetMaxCapacity"))
		s.capacities = append(s.capacities, capacity)
		// GitHub's rule: a job is offered while the scale set has fewer
		// assigned than the capacity, running ones included.
		for _, j := range ss.jobs {
			if j.state == "queued" && s.assigned(ss) < capacity {
				j.state = "available"
				ss.pending = append(ss.pending, fmt.Sprintf(`{"messageType":"JobAvailable","runnerRequestId":%d,"jobId":"job-%d","requestLabels":%s}`,
					j.id, j.id, mustJSON(j.labels)))
			}
		}
		if len(ss.pending) == 0 {
			s.mu.Unlock()
			time.Sleep(5 * time.Millisecond) // a long poll, short
			s.mu.Lock()
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if strings.Contains(strings.Join(ss.pending, ","), `"JobAssigned"`) && s.assignedPoll == 0 {
			s.assignedPoll = len(s.capacities)
		}
		ss.nextMsg++
		msg := map[string]any{"messageId": ss.nextMsg, "messageType": "RunnerScaleSetJobMessages",
			"body": "[" + strings.Join(ss.pending, ",") + "]", "statistics": s.stats(ss)}
		ss.pending = nil
		json.NewEncoder(w).Encode(msg)
	case len(parts) == 3 && parts[0] == "queue" && r.Method == http.MethodDelete:
		n, _ := strconv.Atoi(parts[2])
		if h := s.hangAck; h != nil {
			s.ackWaits++
			s.mu.Unlock()
			select {
			case <-h:
			case <-r.Context().Done():
			}
			s.mu.Lock()
		}
		s.acked = append(s.acked, n)
		w.WriteHeader(204)
	default:
		s.t.Errorf("stand-in: unexpected %s %s", r.Method, r.URL.Path)
		w.WriteHeader(404)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func (s *standIn) snapshot() (caps []int, acked []int, sessions, closed int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int(nil), s.capacities...), append([]int(nil), s.acked...), s.sessions, s.closed
}

func startWatch(t *testing.T, f *Forge, q forge.Queue, capacity func() int, ev chan forge.Event) (context.CancelFunc, <-chan error) {
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.Watch(ctx, demo, q, "burner-test", capacity, ev); close(done) }()
	t.Cleanup(func() { stop(); <-done })
	return stop, done
}

func nextKind(t *testing.T, ev <-chan forge.Event, kind forge.EventKind) forge.Event {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case e := <-ev:
			if e.Kind == kind {
				return e
			}
		case <-timeout:
			t.Fatalf("no event of kind %d", kind)
		}
	}
}

// What Watch tells GitHub is capacity() as it is: the scale set's total, not
// what is left of it. The stand-in, as GitHub, then offers jobs while the
// scale set has fewer assigned than that.
func TestWatchTellsTheTotal(t *testing.T) {
	s := newStandIn(t)
	f := s.forge()
	q, err := f.Queue(context.Background(), demo, "burner-linux-m", []string{"burner-linux"})
	if err != nil {
		t.Fatal(err)
	}
	var capacity atomic.Int64
	capacity.Store(2)
	ev := make(chan forge.Event, 100)
	startWatch(t, f, q, func() int { return int(capacity.Load()) }, ev)
	if e := nextKind(t, ev, forge.EventStats); !e.Fresh {
		t.Fatal("the first counts aren't fresh")
	}
	for range 3 {
		s.addJob(q.ID, "burner-linux")
	}
	a, b := nextKind(t, ev, forge.EventJobAssigned), nextKind(t, ev, forge.EventJobAssigned)
	if a.JobID == b.JobID || len(a.Labels) != 1 || a.Labels[0] != "burner-linux" {
		t.Fatalf("%+v %+v", a, b)
	}
	select {
	case e := <-drainKind(ev, forge.EventJobAssigned, 100*time.Millisecond):
		t.Fatalf("a third job assigned at capacity 2: %+v", e)
	default:
	}
	capacity.Store(3)
	nextKind(t, ev, forge.EventJobAssigned)
	caps, acked, _, _ := s.snapshot()
	if caps[0] != 2 || caps[len(caps)-1] != 3 {
		t.Fatalf("capacities told: %v", caps)
	}
	if len(acked) == 0 {
		t.Fatal("no message acknowledged")
	}
}

// The poll after a message tells the capacity as it is once the message's
// events were told: here the engine raises it on a job assigned.
func TestCapacityAskedAfterTheEvents(t *testing.T) {
	s := newStandIn(t)
	f := s.forge()
	q, _ := f.Queue(context.Background(), demo, "burner-linux-m", []string{"burner-linux"})
	var capacity atomic.Int64
	capacity.Store(1)
	ev := make(chan forge.Event) // unbuffered: each event is taken in turn
	startWatch(t, f, q, func() int { return int(capacity.Load()) }, ev)
	nextKind(t, ev, forge.EventStats)
	s.addJob(q.ID, "burner-linux")
	nextKind(t, ev, forge.EventJobAssigned) // available, acquired: told on the next message
	capacity.Store(7)
	nextKind(t, ev, forge.EventStats) // the same message's counts
	go func() {
		for range ev {
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		caps, at := append([]int(nil), s.capacities...), s.assignedPoll
		s.mu.Unlock()
		if at > 0 && len(caps) > at {
			if caps[at] != 7 {
				t.Fatalf("the poll after the message told %d (all: %v)", caps[at], caps)
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("no poll after the message")
}

func drainKind(ev <-chan forge.Event, kind forge.EventKind, d time.Duration) <-chan forge.Event {
	out := make(chan forge.Event, 1)
	timeout := time.After(d)
	for {
		select {
		case e := <-ev:
			if e.Kind == kind {
				out <- e
				return out
			}
		case <-timeout:
			return make(chan forge.Event)
		}
	}
}

// One session per scale set: a second is told as held; a Watch stopped closes
// its session, and the next opens at once.
func TestWatchSessions(t *testing.T) {
	s := newStandIn(t)
	f := s.forge()
	q, _ := f.Queue(context.Background(), demo, "burner-linux-m", []string{"burner-linux"})
	evA := make(chan forge.Event, 100)
	stopA, doneA := startWatch(t, f, q, func() int { return 1 }, evA)
	nextKind(t, evA, forge.EventStats)
	evB := make(chan forge.Event, 100)
	startWatch(t, f, q, func() int { return 1 }, evB)
	nextKind(t, evB, forge.EventSessionHeld)
	stopA()
	<-doneA
	if _, _, opened, closed := s.snapshot(); opened != 1 || closed != 1 {
		t.Fatalf("opened %d, closed %d", opened, closed)
	}
	if e := nextKind(t, evB, forge.EventStats); !e.Fresh {
		t.Fatal("not fresh")
	}
}

// A scale set deleted while watched ends Watch with forge.ErrNoQueue, though
// its long poll goes on answering.
func TestWatchQueueGone(t *testing.T) {
	s := newStandIn(t)
	f := s.forge()
	f.QueueCheck = 20 * time.Millisecond
	q, _ := f.Queue(context.Background(), demo, "burner-linux-m", []string{"burner-linux"})
	ev := make(chan forge.Event, 100)
	_, done := startWatch(t, f, q, func() int { return 1 }, ev)
	nextKind(t, ev, forge.EventStats)
	if err := f.DeleteQueue(context.Background(), demo, q.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, forge.ErrNoQueue) {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Watch goes on after its scale set is gone")
	}
	if err := f.DeleteQueue(context.Background(), demo, q.ID); err != nil {
		t.Fatalf("deleting it again: %v", err)
	}
}

// A stopped Watch returns within its grace even when an acknowledgement
// hangs, and sends nothing after.
func TestWatchStopsWhenAnAckHangs(t *testing.T) {
	s := newStandIn(t)
	f := s.forge()
	f.StopGrace = 100 * time.Millisecond
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	s.hangAck = release
	q, _ := f.Queue(context.Background(), demo, "burner-linux-m", []string{"burner-linux"})
	ev := make(chan forge.Event, 100)
	stop, done := startWatch(t, f, q, func() int { return 1 }, ev)
	nextKind(t, ev, forge.EventStats)
	s.addJob(q.ID, "burner-linux") // its message's ack hangs
	for {
		s.mu.Lock()
		n := s.ackWaits
		s.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	stop()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Watch waits for the hung acknowledgement")
	}
}

// Queue: made with exactly the labels and updates off; an existing one with
// other labels is set right; a GitHub that keeps updates on is refused.
func TestQueueLabelsAndUpdates(t *testing.T) {
	s := newStandIn(t)
	f := s.forge()
	q, err := f.Queue(context.Background(), demo, "burner-linux-m", []string{"burner-linux", "self-hosted"})
	if err != nil || !sameLabels(q.Labels, []string{"burner-linux", "self-hosted"}) {
		t.Fatalf("%+v %v", q, err)
	}
	if !s.sets[q.ID].Setting["disableUpdate"] {
		t.Fatal("updates on")
	}
	again, err := f.Queue(context.Background(), demo, "burner-linux-m", []string{"burner-linux"})
	if err != nil || again.ID != q.ID || !sameLabels(again.Labels, []string{"burner-linux"}) {
		t.Fatalf("%+v %v", again, err)
	}
	s.ignoreNoUpdate = true
	if _, err := f.Queue(context.Background(), demo, "other", []string{"x"}); err == nil {
		t.Fatal("a scale set with updates on accepted")
	}
}

func TestNewRunner(t *testing.T) {
	s := newStandIn(t)
	f := s.forge()
	q, _ := f.Queue(context.Background(), demo, "burner-linux-m", []string{"burner-linux"})
	one, err := f.NewRunner(context.Background(), demo, q.ID, "burner-linux-m-1")
	if err != nil || one.ID <= 0 || one.Name != "burner-linux-m-1" || len(one.Secret) < 100 {
		t.Fatalf("%+v %v", one, err)
	}
	s.jitName = "someone-else"
	if _, err := f.NewRunner(context.Background(), demo, q.ID, "burner-linux-m-2"); err == nil {
		t.Fatal("a runner of another name accepted")
	}
}

// A refused redirect isn't tried again.
func TestRefusedRedirectNotRetried(t *testing.T) {
	f, seen := twoHosts(t, true)
	start := time.Now()
	if _, err := f.Queue(context.Background(), demo, "burner-linux-m", []string{"burner-linux"}); !errors.Is(err, ErrOtherHost) {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 900*time.Millisecond {
		t.Fatalf("took %s: retried", d)
	}
	_ = seen
}
