// Package service installs burner run as the user's service (section 4): a
// LaunchAgent on macOS, so it runs while the user is logged in, and a systemd
// user service on Linux, with lingering, so it runs from boot and after
// logout. Neither file holds the token: burner reads it at run time.
package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// StopLimit is how long systemd waits for burner to stop before it kills it,
// and LaunchdLimit launchd's: each longer than burner's own stop wait under it
// (serve.StopBudget), so burner isn't killed in the middle of its cleanup.
// launchd allows an agent 60 seconds at most: an ExitTimeOut above it is read
// as 60, and 0 is a kill at once, with no SIGTERM first (seen on macOS 26,
// 2026-11-30).
const (
	StopLimit    = 180 * time.Second
	LaunchdLimit = 60 * time.Second
)

// Spec is what the service runs.
type Spec struct {
	Binary   string            // burner, by its absolute path
	Env      map[string]string // set in the service's environment
	StateDir string            // where launchd writes burner's standard error
}

// State is the service as the system has it.
type State struct {
	Installed bool // its file is there
	Loaded    bool // the system has it (launchd: in the gui domain; systemd: enabled or active)
	Running   bool // its process runs
	PID       int  // that process
	// Restarting: the system starts it again shortly (it was killed, or
	// ended with an error).
	Restarting bool
	Detail     string // the system's words: state, last exit
}

// Manager is the system's service manager for burner.
type Manager interface {
	Name() string  // "launchd", "systemd"
	Label() string // the LaunchAgent's label, the unit's name
	File() string  // the LaunchAgent's plist, the unit file
	Render(Spec) []byte
	State(ctx context.Context) (State, error)
	// Install writes the file and has the system (re)start burner from it,
	// in place of any loaded before. Call it with burner's process gone: a
	// running one would get the system's stop.
	Install(ctx context.Context, content []byte) error
	// Remove stops it (the system's stop: SIGTERM, and StopLimit before a
	// kill) and removes it, file included.
	Remove(ctx context.Context) error
	// Notes is what up says of how the service runs.
	Notes() string
}

// Runner runs a command of the service manager's and returns its output.
type Runner func(ctx context.Context, name string, args ...string) (string, error)

// Exec runs the command, with a short environment of the user's own.
func Exec(env []string) Runner {
	return func(ctx context.Context, name string, args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, StopLimit+30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Env = env
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		err := cmd.Run()
		if err != nil {
			msg := strings.TrimSpace(errOut.String() + " " + out.String())
			return out.String(), &CmdError{Cmd: name + " " + strings.Join(args, " "), Err: err, Output: msg}
		}
		return out.String(), nil
	}
}

// CmdError is a command of the service manager's that failed.
type CmdError struct {
	Cmd    string
	Err    error
	Output string
}

func (e *CmdError) Error() string { return fmt.Sprintf("%s: %v: %s", e.Cmd, e.Err, e.Output) }
func (e *CmdError) Unwrap() error { return e.Err }

// exitCode is a failed command's exit code, or -1.
func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// writeFile writes the service's file atomically, readable by the user and
// the system (it holds no secret).
func writeFile(path string, content []byte) error {
	tmp := path + ".new"
	if err := os.WriteFile(tmp, content, 0o644); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o644); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// Alive is whether a process runs.
func Alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return p.Signal(sigZero) == nil
}

// StateEnv names the state folder a service's burner serves, in its file:
// the service's label and file are one per user, so a burner run with
// another state folder (another config, a test) must not take that service
// for its own.
const StateEnv = "BURNER_STATE"

var (
	plistStateRE = regexp.MustCompile(`<key>` + StateEnv + `</key>\s*<string>([^<]*)</string>`)
	plistErrRE   = regexp.MustCompile(`<key>StandardErrorPath</key>\s*<string>([^<]*)/service\.err</string>`)
	unitStateRE  = regexp.MustCompile(`(?m)^Environment=("` + StateEnv + `=(?:[^"\\]|\\.)*")$`)
	unitXDGRE    = regexp.MustCompile(`(?m)^Environment=("XDG_STATE_HOME=(?:[^"\\]|\\.)*")$`)
)

// ServedState is the state folder a service file says its burner serves, or
// "" when it says none (a file written before burner said so).
func ServedState(content []byte) string {
	if m := plistStateRE.FindSubmatch(content); m != nil {
		return html.UnescapeString(string(m[1]))
	}
	if m := unitStateRE.FindSubmatch(content); m != nil {
		if v, err := strconv.Unquote(string(m[1])); err == nil {
			return strings.ReplaceAll(strings.TrimPrefix(v, StateEnv+"="), "%%", "%")
		}
	}
	// A LaunchAgent written before it said so: its standard error goes to a
	// file in the state folder.
	if m := plistErrRE.FindSubmatch(content); m != nil {
		return html.UnescapeString(string(m[1]))
	}
	// A unit written before it said so: the XDG_STATE_HOME it was given.
	if m := unitXDGRE.FindSubmatch(content); m != nil {
		if v, err := strconv.Unquote(string(m[1])); err == nil {
			return strings.ReplaceAll(strings.TrimPrefix(v, "XDG_STATE_HOME="), "%%", "%") + "/burner"
		}
	}
	return ""
}
