package ledger

import (
	"context"
	"fmt"

	"github.com/burner-ci/burner/internal/proc"
)

// Owner is who answers for an attempt: a process, named by its ID and start
// token so that a later process with the same ID is not taken for it, or a job
// of a forge whose own runner calls burner (a GitLab job, through its hooks).
type Owner struct {
	Kind  string `json:"kind"` // "process" or "job"
	PID   int    `json:"pid,omitzero"`
	Start string `json:"start,omitzero"`
	Forge string `json:"forge,omitzero"`
	Job   string `json:"job,omitzero"`
}

const (
	OwnerProcess = "process"
	OwnerJob     = "job"
)

// ProcessOwner names a process.
func ProcessOwner(pid int, start string) Owner {
	return Owner{Kind: OwnerProcess, PID: pid, Start: start}
}

// JobOwner names a forge's job.
func JobOwner(forge, job string) Owner { return Owner{Kind: OwnerJob, Forge: forge, Job: job} }

// Self is the owner that is this process.
func Self() (Owner, error) {
	pid, start, err := proc.Self()
	if err != nil {
		return Owner{}, err
	}
	return ProcessOwner(pid, start), nil
}

func (o Owner) String() string {
	switch o.Kind {
	case OwnerProcess:
		return fmt.Sprintf("process %d (started %s)", o.PID, o.Start)
	case OwnerJob:
		return fmt.Sprintf("%s job %s", o.Forge, o.Job)
	}
	return "unknown owner"
}

func (o Owner) valid() bool {
	switch o.Kind {
	case OwnerProcess:
		return o.PID > 0 && o.Start != "" && o.Forge == "" && o.Job == ""
	case OwnerJob:
		return o.Forge != "" && o.Job != "" && o.PID == 0 && o.Start == ""
	}
	return false
}

// Liveness says whether an owner is still alive. An error means it can't be
// told, and the owner's attempts are left alone.
type Liveness interface {
	Alive(ctx context.Context, o Owner) (bool, error)
}

// Processes is the Liveness of this machine: a process is alive while one runs
// under its ID with its start token. A job is asked of Jobs; without it, a
// job's life can't be told, and Recover reports its attempts as unknown.
type Processes struct {
	Jobs func(ctx context.Context, o Owner) (bool, error)
}

func (p Processes) Alive(ctx context.Context, o Owner) (bool, error) {
	switch o.Kind {
	case OwnerProcess:
		start, exists, err := proc.Start(o.PID)
		if err != nil {
			return false, err
		}
		return exists && start == o.Start, nil
	case OwnerJob:
		if p.Jobs == nil {
			return false, fmt.Errorf("ledger: nothing here can ask whether %s still runs", o)
		}
		return p.Jobs(ctx, o)
	}
	return false, fmt.Errorf("ledger: unknown kind of owner %q", o.Kind)
}
