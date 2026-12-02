# Getting started

From nothing to a first green job. The output below is from real runs; the repository is called `octo/demo` and
the machines `mymac-1a2b` and `mybox-5c3d` here.

A few words first:

- A **runner** is the program that takes a job from GitHub and runs its steps. GitHub's own runners are machines
  GitHub owns. burner starts a runner on your machine for each job, in a new **instance**: a container, or a VM.
- burner asks GitHub for jobs through a **scale set**: a queue GitHub keeps for burner, one per repository,
  environment and machine. burner makes it and removes it; you don't touch it.
- An **environment** is where a job runs: `linux` (a container), `linux-vm` or `macos` (a VM). Each has a
  **pool**: the most instances of it at once. A job beyond that waits for a place.
- The **ledger** is burner's record of what it has started and still owes (an instance to delete, a runner to
  remove), kept so that nothing is lost if burner stops at a bad moment ([How it works](how-it-works.md#the-ledger)).

## What you need

- A Mac with Apple silicon, or a Linux machine.
- Docker, running: Docker Desktop on a Mac, Docker Engine on Linux (your user in the `docker` group; rootless
  Docker isn't supported yet).
- A private repository on GitHub that you administer.
- A way for burner to talk to GitHub: either [gh](https://cli.github.com) signed in (`gh auth login`), or a
  fine-grained token ([Security](security.md#the-token)).

## 1. Install burner

burner isn't released yet. Once it is:

```sh
brew install --cask burner-ci/tap/burner                                            # macOS
curl -fsSL https://github.com/burner-ci/burner/releases/latest/download/install.sh | sh   # Linux
```

- On a Mac, the cask puts `burner` in Homebrew's `bin` folder; `brew upgrade` updates it. On Linux, install with the
  script: Homebrew on Linux installs casks too, but burner's cask hasn't been tried there.
- The script downloads the release's archive for your system, checks it against the release's `checksums.txt`
  before installing anything, and puts `burner` in `~/.local/bin`, as you, without root. `BURNER_VERSION=v0.1.0`
  takes a given release, `BURNER_BIN_DIR` another folder. It works on a Mac too.
- [Security](security.md#what-you-install) says how to check a download, and why macOS would refuse burner
  without the cask's help.

Until then, [build it](../CONTRIBUTING.md#building) or use a build you were given, and put it on your `PATH`:

```sh
mkdir -p ~/.local/bin
cp burner ~/.local/bin/burner && chmod 755 ~/.local/bin/burner
echo $PATH | tr ':' '\n' | grep -x ~/.local/bin   # prints the folder if it is on your PATH
```

If it prints nothing, add `export PATH="$HOME/.local/bin:$PATH"` to your shell's profile (`~/.zshrc` on a Mac,
`~/.bashrc` or `~/.profile` on Linux) and open a new terminal.

```console
$ burner version
burner 0.0.1-snapshot (commit 66f0d4f, built 2026-12-01 23:44 UTC)
```

That is a test build's; a release prints its version (`0.1.0`), the commit it was built from and when.

## 2. Check what burner sees

On a Mac with gh signed in:

```console
$ burner doctor
ok  gh               found at /opt/homebrew/bin/gh
ok  security         found at /usr/bin/security (the keychain, for the token set with 'burner token set')
ok  sign-in          gh's token (none set with burner token set), which GitHub takes (3869 of 5000 calls left this hour)
ok  docker           found at /usr/local/bin/docker, server 29.6.2
ok  vmpal            found at /usr/local/bin/vmpal, and VMPal answers
ok  awake            while a job runs, burner holds off idle sleep, and system sleep on power (caffeinate -i -s)
ok  state            /Users/you/.local/state/burner: no ledger yet (burner run makes it)
ok  config           0 repos served; pools: containers 2
ok  burner run       not running here
...
```

The last line, `service`, says whether burner is installed as a service; the Linux example below shows it.

On Linux without gh, the sign-in line says what is missing:

```console
$ burner doctor
ok  gh               not installed: burner uses the token set with 'burner token set'
NO  sign-in          burner has no GitHub token: sign gh in ('gh auth login'), or give burner a fine-grained token with 'burner token set' (it reads the token from standard input)
ok  docker           found at /usr/bin/docker, server 29.1.3
ok  awake            while a job runs, burner holds off idle only (systemd-inhibit): polkit lets a service without a session block idle, which suspends an idle machine, and not sleep, which a user can still ask for
ok  state            /home/you/.local/state/burner: no ledger yet (burner run makes it)
ok  config           0 repos served; pools: containers 2
ok  burner run       not running here
ok  service          not installed: burner up installs it; burner run runs burner in the foreground
```

Give it a token from a file (the file is yours to delete afterwards):

```console
$ burner token set < token.txt
Kept. burner uses it from now on, before gh's; 'burner doctor' checks that GitHub takes it. A running burner uses it from its next call to GitHub.
```

It reads the token from standard input: a file, a pipe, or, with neither, a prompt that doesn't show what you type.
A token with an end date within a week works, and once burner runs (step 4) `status` and `doctor` show a `token`
item for it: the reminder to make another before it ends.

## 3. Serve a repository

Name it, or run `burner add` with no name in a checkout of it (burner takes its `origin`):

```console
$ burner add octo/demo
Serving octo/demo here on linux.
  runs-on for linux: burner-linux, or [self-hosted, Linux, ARM64, burner-linux]
Its jobs run once burner is up here: burner up installs the service, or restarts it on the new list; a burner run in the foreground serves it once started again.
```

burner checks the repository first: it must exist, you must administer it, and it must be private
([Security](security.md#private-repositories-only-by-default)).

## 4. Start burner

`burner up` installs burner as your user's service, so it runs without a terminal: a LaunchAgent on a Mac, a
systemd user service on Linux. On a Mac:

```console
$ burner up
burner is up: process 895, as a LaunchAgent (io.github.burner-ci.burner): it runs while you're logged in, since the VM tools need your session; a Mac that should serve unattended is set to log in by itself.
Its file: /Users/you/Library/LaunchAgents/io.github.burner-ci.burner.plist (it holds no token).
```

On Linux:

```console
$ burner up
burner is up: process 2628, as a systemd user service (burner.service), with lingering on: it runs from boot and after you log out.
Its file: /home/you/.config/systemd/user/burner.service (it holds no token).
```

To try burner without installing anything, `burner run` does the same in the foreground until Ctrl-C.

## 5. Point a workflow at burner

In `.github/workflows/`, change the job's `runs-on`:

```yaml
jobs:
  test:
    runs-on: burner-linux
    steps:
      - uses: actions/checkout@v4
      - run: echo "hello from $RUNNER_NAME"
```

Push it. A workflow runs when its trigger says (`on: push`, …); one with `on: workflow_dispatch` runs when you
start it (`gh workflow run`), and only once it is on the repository's default branch. GitHub gives the job to
burner's scale set within seconds; burner makes a container, starts a runner in
it, and the job runs. [Writing workflows](workflows.md) says what the container has.

## 6. Watch it

```console
$ burner status
burner runs here: process 2628 under systemd, since 2026-11-30 22:36:57, machine mybox-5c3d.
Its build: burner 0.0.1-snapshot (commit 66f0d4f, built 2026-12-01 23:44 UTC), /home/you/.local/bin/burner (SHA-256 f95e96c26728…).
GitHub token: the one set with burner token set, from the file; it expires on 6 December 2026, in 5 days.
Runner 2.338.2 (ghcr.io/actions/actions-runner:2.338.2@sha256:6d0b2d80d80f143f77dcb676e50920100bbb547e39e883454d57f45ab8c31300). Releases checked 1m0s ago, next in 23h59m0s.
Each job's container gets 4 CPUs and 4g of memory.
Places taken: containers 1 of 2. The host is kept awake: a job runs.
  octo/demo, scale set burner-linux-mybox-5c3d: watched; GitHub counts 1 assigned, 0 running
Under way:
  burner-linux-yrqpk47mw3  octo/demo  burner-linux-mybox-5c3d-z8sicq4fwz  running, since 2026-11-30 22:37:57
Needs you:
  token (since 2026-11-30 22:37:17): burner's GitHub token (the one set with burner token set) expires on 6 December 2026, in 5 days: from then GitHub refuses it, and burner's jobs wait
    remedy: make a new fine-grained token with the same access (Administration, read and write, on the repositories served) and give it to burner: burner token set, which reads it from standard input; burner doctor then checks it
```

The CPUs depend on your machine ([Configuration](configuration.md#container)).

The "Needs you" item is there because that token ends in five days; a token without an end date gives
none. Once the job is over:

```console
$ burner status
...
Last finished:
  2026-11-30 22:38:35  octo/demo  succeeded, 38s
```

The container is gone, and so is the runner's registration on GitHub.

## Next

- Jobs that need Docker, or macOS: [Environments](environments.md).
- Stopping and removing burner: [Running it](running.md#uninstalling).
- Something doesn't work: [When something is wrong](troubleshooting.md).
