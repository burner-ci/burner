package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Unit is burner's systemd user unit.
const Unit = "burner.service"

// Systemd is burner's systemd user service.
type Systemd struct {
	Home      string
	ConfigDir string // $XDG_CONFIG_HOME, or ~/.config
	StateDir  string // burner's: where it notes that up turned lingering on
	User      string
	UID       int
	Run       Runner
	// Bus is the user manager's bus, which lingering brings up; empty is
	// /run/user/UID/bus.
	Bus string
	// BusWait is how long Install waits for that bus; zero is 30 s.
	BusWait time.Duration
}

func (s *Systemd) Name() string  { return "systemd" }
func (s *Systemd) Label() string { return Unit }
func (s *Systemd) File() string  { return filepath.Join(s.ConfigDir, "systemd", "user", Unit) }
func (s *Systemd) lingerMark() string {
	return filepath.Join(s.StateDir, "linger-by-burner")
}

func (s *Systemd) Notes() string {
	return "a systemd user service (" + Unit + "), with lingering on: it runs from boot and after you log out"
}

// Render is the unit. systemd restarts burner when it ends with an error or is
// killed (Restart=on-failure), not when it stops as asked (exit 0). The stop
// signal goes to burner alone (KillMode=mixed): it ends its jobs itself, and
// what is left of its processes goes when it has. TimeoutStopSec is the
// system's stop limit, StopLimit.
func (s *Systemd) Render(sp Spec) []byte {
	q := func(v string) string { // systemd's quoting, for a path with spaces; % is a specifier
		v = strings.ReplaceAll(v, "%", "%%")
		if !strings.ContainsAny(v, " \t\"'\\") {
			return v
		}
		return strconv.Quote(v)
	}
	var b strings.Builder
	b.WriteString(`[Unit]
Description=burner: CI jobs in containers and VMs that are used once
Documentation=https://github.com/burner-ci/burner

[Service]
Type=simple
ExecStart=` + q(sp.Binary) + ` run
`)
	keys := make([]string, 0, len(sp.Env))
	for k := range sp.Env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		b.WriteString("Environment=" + strconv.Quote(strings.ReplaceAll(k+"="+sp.Env[k], "%", "%%")) + "\n")
	}
	b.WriteString(`Restart=on-failure
RestartSec=30
TimeoutStopSec=` + strconv.Itoa(int(StopLimit/time.Second)) + `
KillMode=mixed

[Install]
WantedBy=default.target
`)
	return []byte(b.String())
}

func (s *Systemd) systemctl(ctx context.Context, args ...string) (string, error) {
	return s.Run(ctx, "systemctl", append([]string{"--user"}, args...)...)
}

func (s *Systemd) State(ctx context.Context) (State, error) {
	var st State
	if _, err := os.Stat(s.File()); err == nil {
		st.Installed = true
	}
	out, err := s.systemctl(ctx, "show", Unit, "-p", "LoadState,UnitFileState,ActiveState,SubState,MainPID,Result,ExecMainStatus")
	if err != nil {
		return st, err
	}
	p := map[string]string{}
	for _, l := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok {
			p[k] = v
		}
	}
	st.PID, _ = strconv.Atoi(p["MainPID"])
	active := p["ActiveState"]
	st.Loaded = p["UnitFileState"] == "enabled" || (active != "inactive" && active != "" && p["LoadState"] == "loaded")
	st.Running = (active == "active" || active == "deactivating" || active == "reloading") && st.PID > 0
	st.Restarting = active == "activating" && p["SubState"] == "auto-restart"
	st.Detail = fmt.Sprintf("systemd: %s (%s), %s", active, p["SubState"], p["UnitFileState"])
	if p["Result"] != "" && p["Result"] != "success" {
		st.Detail += ", last result " + p["Result"]
	}
	if p["ExecMainStatus"] != "" && p["ExecMainStatus"] != "0" {
		st.Detail += ", last exit status " + p["ExecMainStatus"]
	}
	return st, nil
}

// Install turns lingering on first (noting it when up did it, so down turns it
// off again), then writes the unit, enables and starts it.
func (s *Systemd) Install(ctx context.Context, content []byte) (err error) {
	out, err := s.Run(ctx, "loginctl", "show-user", s.User, "-p", "Linger", "--value")
	if err != nil {
		// Not known: burner doesn't claim lingering someone else may have
		// turned on.
		return fmt.Errorf("asking whether lingering is on: %w", err)
	}
	if strings.TrimSpace(out) != "yes" {
		// The note first: lingering turned on and not noted would stay on
		// after burner down.
		if err := os.MkdirAll(s.StateDir, 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(s.lingerMark(), []byte("burner up turned lingering on\n"), 0o600); err != nil {
			return err
		}
		if _, err := s.Run(ctx, "loginctl", "enable-linger", s.User); err != nil {
			os.Remove(s.lingerMark())
			return fmt.Errorf("turning lingering on, so burner runs from boot and after logout: %w", err)
		}
		// An up that fails from here turns it off again.
		defer func() {
			if err != nil {
				if _, lerr := s.Run(ctx, "loginctl", "disable-linger", s.User); lerr == nil {
					os.Remove(s.lingerMark())
				}
			}
		}()
	}
	// The user's manager comes up with lingering; its bus is what systemctl
	// --user talks to.
	bus := s.Bus
	if bus == "" {
		bus = fmt.Sprintf("/run/user/%d/bus", s.UID)
	}
	wait := s.BusWait
	if wait == 0 {
		wait = 30 * time.Second
	}
	for deadline := time.Now().Add(wait); ; {
		if _, err := os.Stat(bus); err == nil {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the user's systemd isn't there (no %s) after lingering was turned on", bus)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err := os.MkdirAll(filepath.Dir(s.File()), 0o755); err != nil {
		return err
	}
	if err := writeFile(s.File(), content); err != nil {
		return err
	}
	if _, err := s.systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	if _, err := s.systemctl(ctx, "enable", Unit); err != nil {
		return err
	}
	_, err = s.systemctl(ctx, "restart", Unit)
	return err
}

// Remove stops the unit (systemd sends SIGTERM and waits TimeoutStopSec before
// a kill), disables and removes it, and turns lingering off if up turned it on.
func (s *Systemd) Remove(ctx context.Context) error {
	st, err := s.State(ctx)
	if err != nil {
		return err
	}
	if st.Loaded || st.Installed {
		if _, err := s.systemctl(ctx, "disable", "--now", Unit); err != nil && st.Installed {
			return err
		}
	}
	if err := waitGone(ctx, st.PID); err != nil {
		return err
	}
	if err := os.Remove(s.File()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	s.systemctl(ctx, "daemon-reload")
	s.systemctl(ctx, "reset-failed", Unit)
	if _, err := os.Stat(s.lingerMark()); err == nil {
		if _, err := s.Run(ctx, "loginctl", "disable-linger", s.User); err != nil {
			return fmt.Errorf("turning lingering off again: %w", err)
		}
		os.Remove(s.lingerMark())
	}
	return nil
}
