package ledger

import (
	"fmt"
	"regexp"
	"time"
)

// InstanceState is what is known of an attempt's instance.
type InstanceState string

const (
	// InstancePending: the handle is written and the instance may have been
	// created under it, or not. Settled by asking the backend for the handle.
	InstancePending InstanceState = "pending"
	// InstanceCreated: the backend said it created the instance.
	InstanceCreated InstanceState = "created"
	// InstanceGone: destroyed, or found never to have existed.
	InstanceGone InstanceState = "gone"
)

// RunnerState is what is known of an attempt's runner registration.
type RunnerState string

const (
	// RunnerNone: no runner was asked for.
	RunnerNone RunnerState = "none"
	// RunnerPending: the name is written and the forge may have registered a
	// runner under it, or not. Settled by asking the forge for the name.
	RunnerPending RunnerState = "pending"
	// RunnerRegistered: the forge said it registered the runner, with its ID.
	RunnerRegistered RunnerState = "registered"
	// RunnerGone: removed, or found never to have existed.
	RunnerGone RunnerState = "gone"
)

// Phase is how far the lifecycle went.
type Phase string

const (
	PhaseStarting  Phase = "starting"  // instance and runner being made
	PhaseListening Phase = "listening" // the runner waits for a job
	PhaseRunning   Phase = "running"   // the runner took a job
)

// Attempt is one try at serving one job: one instance and one runner. It belongs
// to a queue (a GitHub scale set), not to a job: any idle runner of a queue may
// take any of its jobs.
type Attempt struct {
	ID string `json:"id"`

	Forge string `json:"forge"`
	Repo  string `json:"repo"`
	Queue string `json:"queue"` // the forge's group of interchangeable runners
	Label string `json:"label"`

	Pool     string `json:"pool"`
	Backend  string `json:"backend"`
	Template string `json:"template"`

	Handle     string        `json:"handle"`
	InstanceID string        `json:"instance_id,omitzero"` // the backend's own ID, once known
	Instance   InstanceState `json:"instance"`

	RunnerName string      `json:"runner_name,omitzero"`
	Requested  time.Time   `json:"requested,omitzero"` // when the forge was asked for the runner
	RunnerID   int64       `json:"runner_id,omitzero"`
	Runner     RunnerState `json:"runner"`

	Phase    Phase  `json:"phase"`
	JobEnded bool   `json:"job_ended,omitzero"` // the forge said the runner's job ended
	Settling bool   `json:"settling,omitzero"`  // no more lifecycle steps: only cleanup
	Outcome  string `json:"outcome,omitzero"`
	// Told: the outcome is the forge's word (succeeded, failed, …), which no
	// later outcome of burner's replaces.
	Told bool `json:"told,omitzero"`

	Owner Owner `json:"owner"`

	Began time.Time `json:"began"`
	// Boot names the boot the attempt began in, and BeganAwake and
	// RequestedAwake are Began and Requested on that boot's awake clock
	// (nanoseconds awake since it): the create and register timeouts count
	// on it, so the time the machine slept doesn't pass for time a create
	// had to finish.
	Boot           string    `json:"boot,omitzero"`
	BeganAwake     int64     `json:"began_awake,omitzero"`
	RequestedAwake int64     `json:"requested_awake,omitzero"`
	Listening      time.Time `json:"listening,omitzero"`
	Running        time.Time `json:"running,omitzero"`
	Updated        time.Time `json:"updated"`

	// Cleanup that failed: how often, the last error, when it is tried again.
	Tries     int       `json:"tries,omitzero"`
	LastError string    `json:"last_error,omitzero"`
	NextTry   time.Time `json:"next_try,omitzero"`
}

// OwesInstance says whether the instance may still exist and must be destroyed.
func (a Attempt) OwesInstance() bool { return a.Instance != InstanceGone }

// OwesRunner says whether a runner registration may still exist and must be removed.
func (a Attempt) OwesRunner() bool { return a.Runner == RunnerPending || a.Runner == RunnerRegistered }

// HoldsLease says whether the attempt holds its pool's lease: while its instance
// may still exist.
func (a Attempt) HoldsLease() bool { return a.OwesInstance() }

// Supplies says whether the attempt counts against its queue's demand, which
// the forge reports with running jobs included. It counts while it is starting,
// and for as long as its runner may exist and its job isn't known to have
// ended: a runner still registered can take a job or have one, whether or not
// cleanup has begun and whether or not its instance is gone.
func (a Attempt) Supplies() bool {
	switch {
	case a.JobEnded || a.Runner == RunnerGone:
		return false
	case a.Runner == RunnerNone:
		return !a.Settling && a.Instance != InstanceGone
	default:
		return true
	}
}

var (
	nameRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	idRE     = regexp.MustCompile(`^[0-9a-f]{32}$`)
	states   = map[InstanceState]bool{InstancePending: true, InstanceCreated: true, InstanceGone: true}
	rstates  = map[RunnerState]bool{RunnerNone: true, RunnerPending: true, RunnerRegistered: true, RunnerGone: true}
	phases   = map[Phase]bool{PhaseStarting: true, PhaseListening: true, PhaseRunning: true}
	required = func(a Attempt) map[string]string {
		return map[string]string{"forge": a.Forge, "repo": a.Repo, "queue": a.Queue, "pool": a.Pool, "backend": a.Backend}
	}
)

// check is what every attempt read from the file must satisfy.
func (a Attempt) check() error {
	if !idRE.MatchString(a.ID) {
		return fmt.Errorf("attempt ID %q", a.ID)
	}
	for k, v := range required(a) {
		if v == "" {
			return fmt.Errorf("attempt %s: no %s", a.ID, k)
		}
	}
	if !nameRE.MatchString(a.Handle) {
		return fmt.Errorf("attempt %s: handle %q", a.ID, a.Handle)
	}
	if !states[a.Instance] || !rstates[a.Runner] || !phases[a.Phase] {
		return fmt.Errorf("attempt %s: state %q/%q/%q", a.ID, a.Instance, a.Runner, a.Phase)
	}
	if a.Runner != RunnerNone && a.RunnerName == "" {
		return fmt.Errorf("attempt %s: runner %s without a name", a.ID, a.Runner)
	}
	if a.Runner != RunnerNone && a.Requested.IsZero() {
		return fmt.Errorf("attempt %s: runner %s without the time it was asked for", a.ID, a.Runner)
	}
	if a.Runner == RunnerRegistered && a.RunnerID == 0 {
		return fmt.Errorf("attempt %s: registered runner without an ID", a.ID)
	}
	if !a.Owner.valid() {
		return fmt.Errorf("attempt %s: owner %+v", a.ID, a.Owner)
	}
	return nil
}
