// Package env is what burner needs of a place a job runs in: a container or a
// VM, made fresh for one job and destroyed after it. It knows nothing of a
// forge.
package env

import (
	"context"
	"errors"
	"io"
)

// Profile is what the engine needs to know to run a runner in an instance.
type Profile struct {
	OS, Arch  string   // as GitHub's runner labels name them: Linux or macOS, ARM64 or X64
	Pool      string   // the pool the instance draws from (section 6)
	User      string   // the account the runner runs as
	RunnerDir string   // where the runner is
	Shell     []string // a login shell that runs one command: ["bash", "-lc"]
}

// Command is one command run in an instance. Env reaches the command without
// passing through any command line on the host.
type Command struct {
	Args  []string
	Env   map[string]string
	User  string // empty: the profile's user
	Dir   string
	Stdin io.Reader
}

// ErrNoExitCode is a command whose own exit code isn't known: the backend
// couldn't run it, or lost it. What went wrong is the instance's, not the
// job's.
var ErrNoExitCode = errors.New("the command's exit code isn't known")

// ErrNothingMade is a Create that failed and left nothing: the backend
// removed what it had made, and found it gone. The ledger can then free the
// instance's place at once (ledger.CreateFailed).
var ErrNothingMade = errors.New("nothing of the instance was left")

// ErrNoRoom is an instance the host has no room for now, for a reason that
// isn't the template's or burner's: a Mac runs two macOS VMs at most, and
// burner can't see the ones started outside it. Nothing is made, or what was
// is destroyed like any instance; it is tried again later, and isn't an error
// to tell the user of.
var ErrNoRoom = errors.New("no room for the instance now")

// NotReady is why a template can't take a job now, in words for the user,
// with what puts it right. Ready returns one for what the user has to see to.
// Key names the cause ("template", "tools", "runner", "disk"): a full disk
// is its own item of the attention list, and every other cause is the
// environment's one item, with the cause's own words.
type NotReady struct {
	Key    string
	Cause  string
	Remedy string
}

func (e *NotReady) Error() string { return e.Cause }

// Environment is one kind of instance (section 5). Every instance is named by a
// handle the engine chose and wrote in the ledger before the instance was made;
// Find and Destroy go by that handle, and by nothing else: never by a pattern,
// never by listing what exists.
type Environment interface {
	Profile(template string) (Profile, error)
	// Ready says in words why template can't take a job now, or nil.
	Ready(ctx context.Context, template string) error
	// Create makes an idle instance under handle and returns the backend's own
	// ID for it, which the ledger records. An error that wraps ErrNothingMade
	// says nothing of it is left; any other leaves it to the ledger's handle.
	Create(ctx context.Context, template, handle string) (instanceID string, err error)
	// Find says whether anything of an instance exists under handle.
	Find(ctx context.Context, handle string) (bool, error)
	Start(ctx context.Context, handle string) error
	// Exec runs a command in the instance, streaming its output to out, and
	// returns its exit code. Cancelling ctx ends the command.
	Exec(ctx context.Context, handle string, cmd Command, out io.Writer) (exitCode int, err error)
	// Destroy removes everything of the instance, volumes included. Gone
	// already is success. instanceID, when known, must match what is found.
	Destroy(ctx context.Context, handle, instanceID string) error
}
