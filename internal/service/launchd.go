package service

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Label is burner's LaunchAgent's label.
const Label = "io.github.burner-ci.burner"

// Launchd is burner's LaunchAgent.
type Launchd struct {
	Home string
	UID  int
	Run  Runner
}

func (l *Launchd) Name() string  { return "launchd" }
func (l *Launchd) Label() string { return Label }
func (l *Launchd) File() string {
	return filepath.Join(l.Home, "Library", "LaunchAgents", Label+".plist")
}
func (l *Launchd) target() string { return fmt.Sprintf("gui/%d/%s", l.UID, Label) }
func (l *Launchd) domain() string { return fmt.Sprintf("gui/%d", l.UID) }

func (l *Launchd) Notes() string {
	return "a LaunchAgent (" + Label + "): it runs while you're logged in, since the VM tools need your session; " +
		"a Mac that should serve unattended is set to log in by itself"
}

// Render is the plist. launchd restarts burner when it ends with an error or
// is killed (KeepAlive, SuccessfulExit false), not when it stops as asked
// (exit 0: burner down --wait, burner up's restart). ExitTimeOut is the
// system's stop limit, LaunchdLimit.
func (l *Launchd) Render(s Spec) []byte {
	var b strings.Builder
	esc := func(v string) string {
		var x strings.Builder
		xml.EscapeText(&x, []byte(v))
		return x.String()
	}
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + Label + `</string>
	<key>ProgramArguments</key>
	<array>
		<string>` + esc(s.Binary) + `</string>
		<string>run</string>
	</array>
	<key>EnvironmentVariables</key>
	<dict>
`)
	keys := make([]string, 0, len(s.Env))
	for k := range s.Env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		b.WriteString("\t\t<key>" + esc(k) + "</key>\n\t\t<string>" + esc(s.Env[k]) + "</string>\n")
	}
	b.WriteString(`	</dict>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<dict>
		<key>SuccessfulExit</key>
		<false/>
	</dict>
	<key>ThrottleInterval</key>
	<integer>30</integer>
	<key>ExitTimeOut</key>
	<integer>` + strconv.Itoa(int(LaunchdLimit/time.Second)) + `</integer>
	<key>ProcessType</key>
	<string>Standard</string>
	<key>StandardOutPath</key>
	<string>/dev/null</string>
	<key>StandardErrorPath</key>
	<string>` + esc(filepath.Join(s.StateDir, "service.err")) + `</string>
</dict>
</plist>
`)
	return []byte(b.String())
}

var (
	stateRE = regexp.MustCompile(`(?m)^\tstate = (.+)$`)
	pidRE   = regexp.MustCompile(`(?m)^\tpid = (\d+)$`)
	exitRE  = regexp.MustCompile(`(?m)^\tlast (exit code|exit reason|terminating signal) = (.+)$`)
)

func (l *Launchd) State(ctx context.Context) (State, error) {
	var st State
	if _, err := os.Stat(l.File()); err == nil {
		st.Installed = true
	}
	out, err := l.Run(ctx, "/bin/launchctl", "print", l.target())
	if err != nil {
		if exitCode(err) == 113 { // not in the domain
			st.Detail = "not loaded"
			return st, nil
		}
		return st, err
	}
	st.Loaded = true
	state := "unknown"
	if m := stateRE.FindStringSubmatch(out); m != nil {
		state = m[1]
	}
	if m := pidRE.FindStringSubmatch(out); m != nil {
		st.PID, _ = strconv.Atoi(m[1])
	}
	st.Running = state == "running" && st.PID > 0
	st.Restarting = state == "spawn scheduled"
	var exits []string
	for _, m := range exitRE.FindAllStringSubmatch(out, -1) {
		exits = append(exits, "last "+m[1]+" "+m[2])
	}
	st.Detail = strings.Join(append([]string{"launchd: " + state}, exits...), ", ")
	return st, nil
}

func (l *Launchd) Install(ctx context.Context, content []byte) error {
	// What is loaded goes first: launchd reads the plist at bootstrap only.
	if _, err := l.Run(ctx, "/bin/launchctl", "bootout", l.target()); err != nil && exitCode(err) != 113 && exitCode(err) != 3 {
		return err
	}
	// bootout returns before the job is gone: bootstrap fails until it is.
	for deadline := time.Now().Add(LaunchdLimit + 10*time.Second); ; {
		st, err := l.State(ctx)
		if err != nil {
			return err
		}
		if !st.Loaded {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("launchd still has %s after its bootout (%s)", Label, st.Detail)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	if err := os.MkdirAll(filepath.Dir(l.File()), 0o755); err != nil {
		return err
	}
	if err := writeFile(l.File(), content); err != nil {
		return err
	}
	_, err := l.Run(ctx, "/bin/launchctl", "bootstrap", l.domain(), l.File())
	return err
}

// Remove boots the agent out (launchd sends SIGTERM and waits ExitTimeOut
// before a kill), waits until its process is gone, and removes the plist.
func (l *Launchd) Remove(ctx context.Context) error {
	st, err := l.State(ctx)
	if err != nil {
		return err
	}
	if st.Loaded {
		if _, err := l.Run(ctx, "/bin/launchctl", "bootout", l.target()); err != nil && exitCode(err) != 113 {
			// 113: gone meanwhile; 3 ("No such process"): ended meanwhile.
			if exitCode(err) != 3 {
				return err
			}
		}
	}
	if err := waitGone(ctx, st.PID); err != nil {
		return err
	}
	if err := os.Remove(l.File()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// waitGone waits for a process to end, up to the stop limit and a little.
func waitGone(ctx context.Context, pid int) error {
	deadline := time.Now().Add(StopLimit + 20*time.Second)
	for Alive(pid) {
		if time.Now().After(deadline) {
			return fmt.Errorf("process %d still runs after %s", pid, StopLimit)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return nil
}
