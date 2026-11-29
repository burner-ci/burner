// Package forge has what burner needs to know of a repository on a forge,
// whichever forge it is.
package forge

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// Repo names a repository as owner/name. Forges compare names in any case.
type Repo struct {
	Owner, Name string
}

func (r Repo) String() string { return r.Owner + "/" + r.Name }

// Equal compares two names as the forge does: in any case.
func (r Repo) Equal(o Repo) bool {
	return strings.EqualFold(r.Owner, o.Owner) && strings.EqualFold(r.Name, o.Name)
}

var (
	// Owners are letters, digits and hyphens; Enterprise Managed Users add an
	// underscore and a short code (name_shortcode).
	ownerRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9_-]{0,98}[A-Za-z0-9])?$`)
	nameRE  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
)

// ParseRepo reads owner/name.
func ParseRepo(s string) (Repo, error) {
	owner, name, ok := strings.Cut(s, "/")
	if !ok || !ownerRE.MatchString(owner) || !nameRE.MatchString(name) || name == "." || name == ".." {
		return Repo{}, fmt.Errorf("%q is not a repository name of the form owner/name", s)
	}
	return Repo{Owner: owner, Name: name}, nil
}

// ErrNotGitHub is a remote that doesn't point to github.com.
var ErrNotGitHub = errors.New("the remote is not on github.com")

// ParseGitHubRemote reads a git remote URL of a github.com repository: https,
// ssh, or the scp-like git@github.com:owner/name form.
func ParseGitHubRemote(remote string) (Repo, error) {
	remote = strings.TrimSpace(remote)
	var host, path string
	if u, err := url.Parse(remote); err == nil && u.Scheme != "" && u.Host != "" {
		host, path = u.Hostname(), u.Path
	} else if at, rest, ok := strings.Cut(remote, "@"); ok && !strings.Contains(at, "/") {
		h, p, ok := strings.Cut(rest, ":")
		if !ok {
			return Repo{}, fmt.Errorf("can't read the remote %q", remote)
		}
		host, path = h, p
	} else {
		return Repo{}, fmt.Errorf("can't read the remote %q", remote)
	}
	if !strings.EqualFold(host, "github.com") {
		return Repo{}, fmt.Errorf("%w (%s)", ErrNotGitHub, host)
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	return ParseRepo(path)
}

// Visibility of a repository.
const (
	Private  = "private"
	Public   = "public"
	Internal = "internal" // visible to the members of an enterprise
)

// RepoInfo is what a forge says of a repository.
type RepoInfo struct {
	// ID is the forge's numeric ID: what identifies the repository, through
	// renames and transfers. A name can later belong to another repository.
	ID         int64
	Repo       Repo   // as the forge spells it (after a rename, the new name)
	Visibility string // Private, Public or Internal
	Admin      bool   // burner's credential administers it: it can register runners
	Archived   bool
	// ActionsEnabled: the repo runs workflows at all.
	ActionsEnabled bool
	// For a public repo: whether a workflow run from any outside contributor
	// waits for a maintainer's approval, and the forge's own name for the
	// setting it has, for messages.
	ApprovalForAllOutside bool
	ApprovalSetting       string
}

// ErrNoQueue is a queue the forge no longer has: deleted, by burner or by hand.
var ErrNoQueue = errors.New("the forge has no such queue")

// ErrNoRepo is a repository that doesn't exist, or that the credential can't see.
var ErrNoRepo = errors.New("no such repository, or the credential can't see it")

// Queue is a forge's group of interchangeable runners that serves a label: a
// GitHub runner scale set. Any idle runner of a queue may take any of its jobs.
type Queue struct {
	ID     int
	Name   string
	Labels []string // every label it has; it has no other
}

// Stats is what the forge counts for a queue. Assigned counts jobs waiting and
// jobs running alike: the engine subtracts what its ledger already supplies.
type Stats struct {
	Available, Acquired, Assigned, Running int
	Registered, Busy, Idle                 int
}

// EventKind is what an Event says.
type EventKind int

const (
	// EventStats: the forge's counts. Fresh is set on the first of a session
	// (after any reconnect), when what was missed must be made up from them.
	EventStats EventKind = iota + 1
	EventJobAssigned
	EventJobStarted // can come late: up to one long poll after the job started
	EventJobEnded
	EventDisconnected // the forge stopped answering; Err says why
	EventSessionHeld  // another session holds the queue (a dead listener's, for a while)
)

// Event is one thing a queue's watcher learned.
type Event struct {
	Kind          EventKind
	Stats         Stats
	Fresh         bool
	RunnerName    string
	RunnerID      int64
	JobID         string
	Result        string // EventJobEnded: succeeded, failed, canceled, ...
	WorkflowRunID int64
	Labels        []string
	Err           error
}

// OneJobRunner is a runner the forge registered for one job. Secret is what
// starts it, and is a credential until the runner used it.
type OneJobRunner struct {
	ID     int64
	Name   string
	Secret string
}

// RunnerInfo is a registered runner, as the forge lists it.
type RunnerInfo struct {
	ID     int64
	Name   string
	Status string // online, offline
	Busy   bool
}

// Forge is a forge's part in the lifecycle (section 5). The github package
// implements it with scale sets; forgetest has a fake that behaves as GitHub
// was seen to.
type Forge interface {
	Check(ctx context.Context, r Repo) (RepoInfo, error)
	// Queue makes sure the repo has a queue of that name with exactly those
	// labels, and returns it.
	Queue(ctx context.Context, r Repo, name string, labels []string) (Queue, error)
	DeleteQueue(ctx context.Context, r Repo, id int) error
	// Watch tells a queue's events until ctx ends, or the queue is gone
	// (ErrNoQueue). capacity is asked before every poll and after every
	// message: it is the most jobs the forge may have assigned to this queue at
	// once, running ones included, not its free room. GitHub assigns while its
	// count of the queue's assigned jobs is below it (seen on 2026-11-29: two
	// jobs queued, two assigned at capacity 2, one at capacity 1). For a queue
	// in a pool, it is the queue's attempts that are starting or running (not
	// ones that only owe cleanup) plus the pool's free places.
	Watch(ctx context.Context, r Repo, q Queue, owner string, capacity func() int, events chan<- Event) error
	NewRunner(ctx context.Context, r Repo, queueID int, name string) (OneJobRunner, error)
	Runners(ctx context.Context, r Repo) ([]RunnerInfo, error)
	FindRunner(ctx context.Context, r Repo, name string) (int64, bool, error)
	// RemoveRunner: gone already is success; a runner with a job isn't removed.
	RemoveRunner(ctx context.Context, r Repo, id int64) error
}
