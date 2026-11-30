package vmpal

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/burner-ci/burner/internal/env"
)

// Result is one thing a template check looked at, in a clone.
type Result struct {
	Name   string
	OK     bool
	Detail string
}

// CheckClone looks, inside a started clone that has the runner copied in, at
// what a template must hold for jobs (section 9): the checks the prototype's
// template scripts made as they set a template up. It changes nothing.
func (v *VMPal) CheckClone(ctx context.Context, handle string) ([]Result, error) {
	script, shell := linuxChecks, []string{"/bin/bash", "-lc"}
	if v.o.Kind == MacOS {
		script, shell = macOSChecks, []string{"/bin/zsh", "-lc"}
	}
	var out bytes.Buffer
	// A login shell, as the runner gets: what it finds on the PATH is what a
	// job finds.
	code, err := v.Exec(ctx, handle, env.Command{Args: append(shell, checkLib+script)}, &out)
	if err != nil {
		return nil, fmt.Errorf("running the checks in the clone: %w", err)
	}
	var rs []Result
	for _, l := range strings.Split(out.String(), "\n") {
		state, rest, ok := strings.Cut(strings.TrimRight(l, "\r"), "\t")
		name, detail, ok2 := strings.Cut(rest, "\t")
		if !ok || !ok2 || (state != "ok" && state != "bad") {
			continue
		}
		rs = append(rs, Result{Name: name, OK: state == "ok", Detail: printable(detail)})
	}
	if len(rs) == 0 || code != 0 {
		return rs, fmt.Errorf("the checks in the clone didn't run to their end (exit %d): %s", code, printable(lastBytes(out.String(), 300)))
	}
	return rs, nil
}

// checkLib is what both scripts start with. Each check prints one line:
// ok or bad, a tab, its name, a tab, what was found.
const checkLib = `
ok() { printf 'ok\t%s\t%s\n' "$1" "$2"; }
bad() { printf 'bad\t%s\t%s\n' "$1" "$2"; }
# check NAME GOOD-WORDS BAD-WORDS COMMAND...: good when the command succeeds
check() { n=$1; g=$2; b=$3; shift 3; if "$@" >/dev/null 2>&1; then ok "$n" "$g"; else bad "$n" "$b"; fi; }
personal() {
  # Whatever is in a template is in every job: nothing personal (section 9).
  if [ -s "$HOME/.config/gh/hosts.yml" ]; then bad "no forge sign-in" "gh is signed in here (~/.config/gh/hosts.yml): gh auth logout, in the template"; else ok "no forge sign-in" "gh isn't signed in"; fi
  keys=$(ls "$HOME"/.ssh/id_* 2>/dev/null | grep -v '\.pub$' | wc -l | tr -d ' ')
  if [ "$keys" -gt 0 ]; then bad "no keys" "$keys private SSH keys in ~/.ssh: every job could read them"; else ok "no keys" "no private SSH key in ~/.ssh"; fi
  reg=
  for d in "$HOME/actions-runner" "$HOME/burner-runner"; do [ -e "$d/.runner" ] || [ -e "$d/.credentials" ] && reg="$reg $d"; done
  if [ -n "$reg" ]; then bad "no registered runner" "a runner is registered in$reg: every clone would be it"; else ok "no registered runner" "no runner registered in the template"; fi
  if [ -s "$HOME/.docker/config.json" ] && grep -q '"auth"' "$HOME/.docker/config.json" 2>/dev/null; then bad "no registry sign-in" "docker is signed in to a registry (~/.docker/config.json)"; else ok "no registry sign-in" "docker isn't signed in to a registry"; fi
}
runner() {
  # Fails when a library the runner needs is missing.
  if v=$(cd "$HOME/burner-runner" 2>/dev/null && ./config.sh --version 2>&1); then ok "the runner runs" "runner $v, as burner copied it in"; else bad "the runner runs" "the runner burner copied in doesn't run here: $(printf %s "$v" | tail -1)"; fi
}
`

const linuxChecks = `
check "sudo without a password" "as on GitHub's own runners" "sudo asks for a password: a sudoers file for the account (a . in its name makes sudo skip it)" sudo -n true
up=
for u in apt-daily.timer apt-daily-upgrade.timer unattended-upgrades.service; do
  if systemctl is-enabled "$u" 2>/dev/null | grep -qx enabled || systemctl is-active "$u" 2>/dev/null | grep -qx active; then up="$up $u"; fi
done
if [ -n "$up" ]; then bad "no update mid-job" "still on:$up (systemctl disable --now them)"; else ok "no update mid-job" "apt's timers and unattended upgrades are off"; fi
if v=$(docker version --format '{{.Server.Version}}' 2>&1); then ok "docker" "Docker $v answers the account"; else bad "docker" "docker doesn't answer the account (installed? the account in the docker group?): $(printf %s "$v" | tail -1)"; fi
check "docker buildx" "there" "docker buildx is missing" docker buildx version
check "docker compose" "there" "docker compose is missing" docker compose version
miss=
for p in git curl jq zip unzip xz gcc make; do command -v "$p" >/dev/null 2>&1 || miss="$miss $p"; done
if [ -n "$miss" ]; then bad "what builds need" "missing:$miss"; else ok "what builds need" "git, curl, jq, zip, unzip, xz, gcc and make are there"; fi
runner
personal
`

const macOSChecks = `
check "sudo without a password" "as on GitHub's own runners" "sudo asks for a password: a file in /etc/sudoers.d for the account" sudo -n true
al=$(sudo -n defaults read /Library/Preferences/com.apple.loginwindow autoLoginUser 2>/dev/null)
if [ "$al" = "$(whoami)" ]; then ok "signed in at start" "the account logs in by itself"; else bad "signed in at start" "auto-login isn't set for $(whoami): a clone would wait at the login window"; fi
ps=$(pmset -g 2>/dev/null | awk '$1=="sleep"||$1=="displaysleep"||$1=="disksleep"{if($2!=0)printf " %s=%s",$1,$2}')
if [ -n "$ps" ]; then bad "never asleep" "pmset has$ps (sudo pmset -a sleep 0 displaysleep 0 disksleep 0)"; else ok "never asleep" "sleep, display sleep and disk sleep are off"; fi
it=$(defaults -currentHost read com.apple.screensaver idleTime 2>/dev/null)
# Kept per machine, and a clone isn't its template's machine: burner sets it in each clone.
if [ "$it" = 0 ]; then ok "no screen saver" "off in the clone, where burner turned it off"; else bad "no screen saver" "the screen saver starts after ${it:-its default} in a clone: burner couldn't turn it off there"; fi
sl=$(sysadminctl -screenLock status 2>&1 | sed 's/.*] //' | tail -1)
ds=$(pmset -g 2>/dev/null | awk '$1=="displaysleep"{print $2}')
if printf %s "$sl" | grep -qi 'is off'; then ok "no screen lock" "off"
elif [ "$it" = 0 ] && [ "$ds" = 0 ]; then ok "no screen lock" "nothing locks it: the screen saver and display sleep are off ($sl)"
else bad "no screen lock" "the screen locks ($sl): sysadminctl -screenLock off -password …, in the template"; fi
su=
for k in AutomaticDownload AutomaticallyInstallMacOSUpdates; do [ "$(defaults read /Library/Preferences/com.apple.SoftwareUpdate $k 2>/dev/null)" = 0 ] || su="$su $k"; done
if [ -n "$su" ]; then bad "no update mid-job" "still on in com.apple.SoftwareUpdate:$su"; else ok "no update mid-job" "macOS downloads and installs no update by itself"; fi
check "Rosetta" "installed, for tools still built for Intel" "not installed: softwareupdate --install-rosetta --agree-to-license" /usr/bin/arch -x86_64 /usr/bin/true
if b=$(command -v brew 2>/dev/null); then ok "Homebrew" "on a login shell's PATH ($b), where jobs find it"; else bad "Homebrew" "brew isn't on a login shell's PATH (brew shellenv in ~/.zprofile)"; fi
xp=$(xcode-select -p 2>/dev/null)
case "$xp" in /Applications/Xcode*.app/*) ok "Xcode selected" "$xp" ;; *) bad "Xcode selected" "xcode-select points at ${xp:-nothing}: sudo xcode-select -s /Applications/Xcode.app" ;; esac
if xv=$(xcodebuild -version 2>&1); then ok "Xcode runs" "$(printf %s "$xv" | tr '\n' ' ')"; else bad "Xcode runs" "xcodebuild fails (its licence? sudo xcodebuild -license accept): $(printf %s "$xv" | tail -1)"; fi
check "Xcode's first launch" "done" "not done: sudo xcodebuild -runFirstLaunch" xcodebuild -checkFirstLaunchStatus
if xcrun simctl list runtimes 2>/dev/null | grep -q iOS; then ok "the iOS simulator" "$(xcrun simctl list runtimes 2>/dev/null | grep iOS | head -1 | sed 's/ (.*//')"; else bad "the iOS simulator" "no iOS simulator runtime: xcodebuild -downloadPlatform iOS"; fi
runner
personal
ids=$(security find-identity -v -p codesigning 2>/dev/null | awk '/valid identities found/{print $1}')
if [ "${ids:-0}" = 0 ]; then ok "no signing certificates" "none in the keychain"; else bad "no signing certificates" "$ids signing identities in the keychain: every job could sign with them"; fi
if defaults read MobileMeAccounts Accounts 2>/dev/null | grep -q AccountID; then bad "no Apple ID" "an Apple ID is signed in"; else ok "no Apple ID" "none signed in"; fi
`

// TemplateSettings looks, from this Mac, at the template's own settings:
// nothing of the Mac's shared with it (section 9). It reads, and changes
// nothing.
func (v *VMPal) TemplateSettings(ctx context.Context, template string) ([]Result, error) {
	vms, err := v.list(ctx)
	if err != nil {
		return nil, err
	}
	ts := named(vms, template)
	if len(ts) != 1 {
		return nil, fmt.Errorf("VMPal has %d VMs named %q", len(ts), template)
	}
	in, err := v.info(ctx, ts[0].ID)
	if err != nil {
		return nil, err
	}
	var rs []Result
	add := func(name string, ok bool, good, bad string) {
		d := good
		if !ok {
			d = bad
		}
		rs = append(rs, Result{Name: name, OK: ok, Detail: d})
	}
	s := in.Settings
	add("no shared folders", len(s.SharedFolders) == 0, "none", fmt.Sprintf("%d of this Mac's folders are shared with the template (burner takes them out of each clone)", len(s.SharedFolders)))
	add("no forwarded ports", len(s.ForwardedPorts)+len(s.VsockForwards) == 0, "none", "the template forwards ports (burner takes them out of each clone)")
	add("clipboard off", !s.Clipboard && !s.DragAndDrop, "off, and drag and drop too", "on in the template (burner turns it off in each clone)")
	add("local VMs network off", s.LocalNetwork == "off" || s.LocalNetwork == "", "off", "on in the template (burner turns it off in each clone)")
	return rs, nil
}
