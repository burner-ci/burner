package service

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
)

var sigZero = syscall.Signal(0)

// Default is this machine's service manager, nil where there is none burner
// knows.
func Default(stateDir string) Manager {
	home, _ := os.UserHomeDir()
	uid := os.Getuid()
	switch runtime.GOOS {
	case "darwin":
		return &Launchd{Home: home, UID: uid, Run: Exec([]string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "HOME=" + home})}
	case "linux":
		name := strconv.Itoa(uid)
		if u, err := user.Current(); err == nil {
			name = u.Username
		}
		// The user's manager reads ~/.config/systemd/user, whatever this
		// shell's XDG_CONFIG_HOME.
		cfg := filepath.Join(home, ".config")
		// systemctl --user finds the user's manager by these, which a
		// session without a login (ssh -T, an agent's exec) may lack.
		runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
		if runtimeDir == "" {
			runtimeDir = fmt.Sprintf("/run/user/%d", uid)
		}
		env := []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "HOME=" + home, "XDG_RUNTIME_DIR=" + runtimeDir,
			"DBUS_SESSION_BUS_ADDRESS=unix:path=" + filepath.Join(runtimeDir, "bus")}
		return &Systemd{Home: home, ConfigDir: cfg, StateDir: stateDir, User: name, UID: uid, Run: Exec(env)}
	}
	return nil
}
