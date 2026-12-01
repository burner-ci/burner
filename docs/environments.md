# Environments

An **environment** is the kind of instance a job runs in. burner has three:

| Environment | `runs-on` | Each job gets | Machines |
|---|---|---|---|
| `linux` | `burner-linux` | a new Docker container | a Mac or a Linux machine |
| `linux-vm` | `burner-linux-vm` | a new clone of a Linux VM, with Docker | a Mac with VMPal |
| `macos` | `burner-macos` | a new clone of a macOS VM | a Mac with Apple silicon and VMPal |

Each environment draws from a **pool**: the most instances of that kind that run at once here. Containers 2, Linux
VMs 1, macOS VMs 1 by default ([Configuration](configuration.md#pools)). A job beyond the pool waits in GitHub's
queue until a place frees.

```console
$ burner env list
linux     docker  pool containers of 2; a new container for each job; serves octo/demo
linux-vm  vmpal   pool linux-vm of 1; a clone of the VM "ubuntu-ci" for each job; serves octo/demo
macos     vmpal   pool macos of 1; a clone of the VM "macos-ci" for each job; serves octo/demo
```

## Containers

Nothing to set up beyond Docker. burner pulls GitHub's runner image (about 1.8 GB on the disk) and builds a small
image of its own for the network rule (about 23 MB). [Writing workflows](workflows.md#what-differs-from-githubs-own-runners)
says what a container has and can't do.

## VMs

A VM job runs in a **clone** of a **template**: a VM you prepare once and keep shut down. burner clones it for each
job (a clone is made in a fraction of a second and shares the template's disk until it writes), starts the clone,
copies GitHub's runner into it, runs the job, and deletes the clone. The template itself is only ever cloned:
burner never starts or changes it.

VM jobs need VMPal, a Mac app that runs macOS and Linux VMs on Apple silicon
([what burner needs of it](#what-burner-needs-of-vmpal)). They aren't built for Linux machines, nor for Macs
without VMPal (Tart is planned after the first release).

### What burner needs of VMPal

- The `vmpal` command, which VMPal installs from its settings. `burner doctor` says where it found it.
- The template named in `config.toml` ([Configuration](configuration.md#templates)), and no other VM of that name.
- In the template: agent control on (`vmpal set <template> --agent-control on`), and VMPal Tools as recent as
  VMPal's own. After VMPal updates, start the template once, give its Tools a minute to update, and shut it down.

### Making a template

burner doesn't make templates. These steps are the ones the templates used to test burner were made with; the
VMPal commands that create the VM weren't run again for this page.

**A Linux template** (Ubuntu): make a VM in VMPal, sign in once, then, as root in it:

```sh
ME=you   # the VM's account
echo "$ME ALL=(ALL) NOPASSWD: ALL" > /etc/sudoers.d/$ME && chmod 440 /etc/sudoers.d/$ME   # no "." in the file's name
systemctl disable --now apt-daily.timer apt-daily-upgrade.timer unattended-upgrades       # no update mid-job
apt-get update && apt-get install -y docker.io docker-buildx docker-compose-v2 git curl ca-certificates build-essential jq zip unzip xz-utils
usermod -aG docker $ME && systemctl enable --now docker
```

Shut it down. Nothing of yours goes in it: no gh sign-in, no SSH keys, no registry sign-in. Every job would get
them.

**A macOS template**: make a macOS VM in VMPal, copy Xcode into `/Applications`, give the account `sudo` without a
password (a file in `/etc/sudoers.d`), then in it:

```sh
sudo sysadminctl -autologin set -userName "$(whoami)" -password '…'   # a password used nowhere else: jobs can read it
sudo pmset -a sleep 0 displaysleep 0 disksleep 0 powernap 0
for k in AutomaticDownload AutomaticallyInstallMacOSUpdates ConfigDataInstall CriticalUpdateInstall; do
  sudo defaults write /Library/Preferences/com.apple.SoftwareUpdate "$k" -bool false
done
sudo softwareupdate --install-rosetta --agree-to-license
NONINTERACTIVE=1 /bin/bash -c "$(curl -fsSL https://raw.githubusercontent.com/Homebrew/install/HEAD/install.sh)"
echo 'eval "$(/opt/homebrew/bin/brew shellenv)"' >> ~/.zprofile
sudo xcode-select -s /Applications/Xcode.app && sudo xcodebuild -license accept && sudo xcodebuild -runFirstLaunch
xcodebuild -downloadPlatform iOS
```

Shut it down. No Apple ID, no signing certificates. burner turns the screen saver off in each clone itself: that
setting doesn't carry from a template to its clones.

You don't install GitHub's runner in a template: burner copies the newest release into each clone.

### Keeping a template up to date

The template's updates are turned off, so clones start the same each time. To update it:

1. Start the template (`vmpal start <template>`). While it runs, jobs of that environment wait, with a `ready:` item
   ([When something is wrong](troubleshooting.md#readylinux-readylinux-vm-readymacos)); the other environments go on.
2. Update it inside (`sudo apt-get update && sudo apt-get upgrade` on Linux, Software Update on macOS) and add what
   your jobs need.
3. Shut it down from inside, and run `burner env check`.

The waiting jobs start within 30 seconds of the template being shut down. This procedure wasn't run end to end for
this page; each step was, apart.

### Serving a repository on a VM

1. Make the template ([above](#making-a-template)) and name it in `config.toml`, under `[templates]`
   ([Configuration](configuration.md#templates)).
2. `burner add octo/demo --env linux-vm` (or `--env linux,macos`, …). burner says what a VM job can reach on your
   network, and asks for your yes ([Security](security.md#a-job-in-a-vm)).
3. `burner up`, so the running burner reads the new list and config.
4. `burner env check`, then `runs-on: burner-linux-vm` (or `burner-macos`) in the workflow.

### burner env check

`burner env check` looks at each environment, and for a VM it makes a clone of the template, starts it as a job's
would be, checks what a job needs inside, and deletes it. On a Mac with both templates (part of the output):

```console
$ burner env check
burner isn't running here. Checked from here:
ok  linux            ready: Docker answers (/usr/local/bin/docker), the runner image ghcr.io/actions/actions-runner:2.338.2@sha256:6d0b2d80d80f143f77dcb676e50920100bbb547e39e883454d57f45ab8c31300 is here, so is the network rule's holder, and Docker's disk has room; each job's container gets 9 CPUs and 4g of memory
ok  linux-vm         ready: the template "ubuntu-ci" is there, shut down, its VMPal Tools current, and its disk has room for a clone
ok  linux-vm: sudo without a password as on GitHub's own runners
ok  linux-vm: no update mid-job apt's timers and unattended upgrades are off
ok  linux-vm: docker Docker 29.1.3 answers the account
ok  linux-vm: the runner runs runner 2.338.2, as burner copied it in
ok  linux-vm: no forge sign-in gh isn't signed in
ok  linux-vm in a clone checked in a clone of "ubuntu-ci", made, started with the runner copied in and deleted in 8.5s
ok  macos            ready: the template "macos-ci" is there, shut down, its VMPal Tools current, and its disk has room for a clone
ok  macos: signed in at start the account logs in by itself
ok  macos: Xcode runs Xcode 27.1 Build version 27A9275
ok  macos: the iOS simulator iOS 27.0
ok  macos: no signing certificates none in the keychain
ok  macos in a clone checked in a clone of "macos-ci", made, started with the runner copied in and deleted in 31.1s
```

A line that says `NO` says what to change in the template. The whole list, for each kind:

- Linux: sudo without a password, no update mid-job, Docker answers the account, docker buildx and docker compose,
  git, curl, jq, zip, unzip, xz, gcc and make, the runner runs.
- macOS: sudo without a password, signed in at start, never asleep, no screen saver, no screen lock, no update
  mid-job, Rosetta, Homebrew on a login shell's PATH, Xcode selected, Xcode runs, Xcode's first launch done, the iOS
  simulator, the runner runs, no signing certificates, no Apple ID.
- Both: no shared folders, no forwarded ports, clipboard off, local VMs network off (in the template's settings);
  no forge sign-in, no SSH keys, no registered runner, no registry sign-in (inside).

### Disk

burner makes no instance when its disk has less room than it needs: 5 GB for a container (Docker's disk), 15 GB
for a Linux clone and 25 GB for a macOS clone (the disk VMPal keeps its VMs on). Change them under `[disk]`
([Configuration](configuration.md#disk)). A clone starts by sharing its template's disk, so it takes only what the
job writes. The templates here used 6.5 GB (Linux) and 54 GB (macOS, with Xcode).

### Two macOS VMs at a time

macOS allows two macOS VMs running at once on a Mac, paused ones included. burner counts the ones VMPal shows. With
two running already (yours, or another tool's), burner makes no clone and tries again later: it isn't an error, and
`status` doesn't list it as one. Keep the `macos` pool at 1 if you also use macOS VMs yourself; it can't be more than 2.

### Times

On an Apple silicon Mac, from GitHub giving burner the job to the runner waiting for it: about 4 seconds for a
container, 11 to 12 for a Linux clone, 19 to 23 for a macOS clone (about 1 in 6 macOS starts took 30 to 40).
