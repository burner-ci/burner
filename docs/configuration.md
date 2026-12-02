# Configuration

burner keeps its settings in two files, in `~/.config/burner/` (or `$XDG_CONFIG_HOME/burner` when that is set):

- `config.toml`: your settings. You write it; burner never does. It may not exist: every setting has a default.
- `repos.toml`: the repositories served here. `burner add` and `burner remove` write it; don't edit it by hand.

A file burner can't read (a key it doesn't know, a key in the wrong case, a value out of range) changes nothing:
burner says which file and which line, and keeps what it had. A running burner reads its config when it starts;
`burner up` restarts it on a changed config when no job is under way.

## config.toml

An example, with every key (the values aren't the defaults; those are in the tables below):

```toml
format = 1

[pools]
containers = 2
linux-vm = 1
macos = 1

[templates]
linux-vm = "ubuntu-ci"
macos = "macos-ci"

[disk]
containers = 5
linux-vm = 15
macos = 25

[container]
cpus = 4
memory = "6g"

[attention]
command = ["/usr/local/bin/notify-me", "--channel", "ci"]
```

`format = 1` is required. Every other key may be left out.

### pools

| Key | Default | |
|---|---|---|
| `pools.containers` | 2 | the most containers at once, 0 to 1000 |
| `pools.linux-vm` | 1 | the most Linux VMs at once, 0 to 100 |
| `pools.macos` | 1 | the most macOS VMs at once, 0 to 2 (macOS allows two on a Mac) |

### templates

| Key | Default | |
|---|---|---|
| `templates.linux-vm` | none | the name in VMPal of the VM cloned for each Linux VM job |
| `templates.macos` | none | the name in VMPal of the VM cloned for each macOS job |

With no template named, jobs of that environment wait, and `burner env check` says so.

### disk

The room, in GB, an instance needs on its disk. With less, burner makes none, and its jobs wait
([When something is wrong](troubleshooting.md#disklinux-disklinux-vm-diskmacos)). 0 doesn't check.

| Key | Default | The disk |
|---|---|---|
| `disk.containers` | 5 | Docker's (inside Docker's own VM, on a Mac) |
| `disk.linux-vm` | 15 | the one VMPal keeps its VMs on |
| `disk.macos` | 25 | the one VMPal keeps its VMs on |

### container

What each job's container may use.

| Key | Default | |
|---|---|---|
| `container.cpus` | Docker's CPUs divided by `pools.containers`, at least 2 and at most Docker's | a number, from 0.5 |
| `container.memory` | `"4g"` | a size Docker takes: `"6g"`, `"6144m"` |

### attention

| Key | Default | |
|---|---|---|
| `attention.command` | none | a program and its arguments, run when an item of the attention list appears and again when it clears |

The program is given by its absolute path: it runs without your `PATH`. It gets only these variables:
`BURNER_ATTENTION` (`appeared` or `cleared`), `BURNER_ATTENTION_KEY`, `BURNER_ATTENTION_CAUSE`,
`BURNER_ATTENTION_REMEDY`, `PATH=/usr/bin:/bin:/usr/sbin:/sbin` and `HOME`. Never burner's token. The items are in
[When something is wrong](troubleshooting.md#the-attention-list).

## repos.toml

```toml
# The repositories burner serves on this machine. Written by burner add and
# burner remove: change it with them. Settings belong in config.toml.
format = 1

[[repo]]
name = "octo/demo"
id = 123456789
forge = "github"
envs = ["linux", "linux-vm", "macos"]
local-network = true
```

| Key | |
|---|---|
| `repo.name` | the repository's name, as GitHub last spelled it |
| `repo.id` | GitHub's number for the repository: what burner goes by, so a repository renamed is still the same one |
| `repo.forge` | `github` |
| `repo.envs` | the environments it is served on |
| `repo.public` | `true` when it was added with `--public` ([Security](security.md#public-repositories)) |
| `repo.local-network` | `true` once you said yes to what a VM job can reach ([Security](security.md#a-job-in-a-vm)) |

Edit it through `burner add` and `burner remove`: they check the repository with GitHub and keep the ID, which an
edit by hand would skip.

## Where every file is

| | macOS | Linux |
|---|---|---|
| config | `~/.config/burner/` | `~/.config/burner/` |
| token, set with `burner token set` | the login keychain: service `burner`, account `github.com` | `~/.config/burner/token`, readable by you alone |
| state | `~/.local/state/burner/` | `~/.local/state/burner/` |
| log | `~/.local/state/burner/burner.log`, and `burner.log.1` after 1 MB | the same, and the journal (`journalctl --user -u burner`) |
| what burner wrote on standard error under the service | `~/.local/state/burner/service.err` | the journal |
| the local API's socket | `~/.local/state/burner/burner.sock` | `~/.local/state/burner/burner.sock` |
| the service | `~/Library/LaunchAgents/io.github.burner-ci.burner.plist` | `~/.config/systemd/user/burner.service` |
| GitHub's runner, for VMs | `~/.local/state/burner/runners/` | (no VMs on Linux) |

`XDG_CONFIG_HOME` and `XDG_STATE_HOME` move the config and the state, when set to an absolute path.

In the state folder:

- `ledger.json`: what burner has started and still owes ([How it works](how-it-works.md#the-ledger)).
- `journal.jsonl`: the jobs that ended, for `burner status`.
- `machine`: this machine's name in GitHub, made once.
- `runner.json`: the runner release in use.
- `registered.json`: the scale sets burner made on GitHub and hasn't removed. When burner starts, it removes those of
  a repository or an environment no longer served.
- `run.lock`, `ledger.lock`: one burner at a time.

### A second burner, for a test

A burner with other `XDG_CONFIG_HOME` and `XDG_STATE_HOME` keeps its own repositories, ledger and scale sets:

```sh
export XDG_CONFIG_HOME=/tmp/test/config XDG_STATE_HOME=/tmp/test/state
burner add octo/demo
burner run            # in the foreground; Ctrl-C (or kill -INT) stops it
burner down           # afterwards: removes its scale sets from GitHub
```

- Run it in the foreground. The service is one per user: a burner with another state folder won't install, change
  or stop it. Its `status` and `doctor` say the service installed here is another folder's, and `burner down`
  leaves that service alone and removes only this burner's scale sets.
- On a Mac, the token set with `burner token set` is one per user (the keychain item), shared by both burners:
  don't run `burner token set` for the test burner while the service runs, or the service changes token too.
  With none set, both use gh's. On Linux each config folder has its own token.
- To run it without a terminal: `nohup burner run > /tmp/test/run.log 2>&1 & echo $! > /tmp/test/run.pid`, and
  later `kill -INT $(cat /tmp/test/run.pid)`.
- The images are the service's too: keep them when `burner down` lists them.
- `gh` reads its own sign-in from `XDG_CONFIG_HOME` too, so in that shell `gh` isn't signed in (run it in
  another shell). On a Mac, where gh keeps its token in the keychain, burner still finds it; on Linux, where gh
  may keep it in a file under `XDG_CONFIG_HOME`, it may not (not tested): set a token for the test burner there.
- The state folder is made by `burner run`, not by `burner add`. Its `machine` file holds a name of its own, so
  the second burner's scale sets don't share the service's names.
