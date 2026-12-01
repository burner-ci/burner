# Commands

`burner help` lists them. A command that can't do what was asked exits with 1, and one used wrongly with 2.

## burner add

```
burner add [owner/name] [--env linux,linux-vm,macos] [--public] [--allow-local-network]
```

Serves a repository here. With no name, the repository of the checkout you're in (its `origin`). With no `--env`,
`linux`. Adding a repository served already adds the environments given.

- `--env`: the environments, separated by commas: `linux`, `linux-vm`, `macos`.
- `--public`: serve a public repository ([Security](security.md#public-repositories)).
- `--allow-local-network`: your yes, given beforehand, to what a VM job can reach. Without it, `add` asks when a
  terminal is there to answer, and adds nothing otherwise.

```console
$ burner add octo/demo --env linux-vm,macos --allow-local-network
Already served; now serving octo/demo here on linux, linux-vm, macos.
  runs-on for linux: burner-linux, or [self-hosted, Linux, ARM64, burner-linux]
  runs-on for linux-vm: burner-linux-vm, or [self-hosted, Linux, ARM64, burner-linux-vm]
  runs-on for macos: burner-macos, or [self-hosted, macOS, ARM64, burner-macos]
Its jobs run once burner is up here: burner up installs the service, or restarts it on the new list; a burner run in the foreground serves it once started again.
```

Changes: `repos.toml`. A burner already running reads it only when it starts: run `burner up` (or start `burner run`
again). On GitHub, nothing until burner runs.

## burner remove

```
burner remove [owner/name | --id N]
```

Stops serving a repository. With no name, the checkout's. `--id N` takes the entry by the number `burner list`
shows, without asking GitHub which repository has the name (for a repository deleted or renamed since). Its scale
sets are then looked up by that number too: a name given since to another repository is never mistaken for it.

```console
$ burner remove octo/demo
No longer serving octo/demo (repository 123456789) here.
Removed from GitHub: the scale set burner-linux-mybox-5c3d of octo/demo; GitHub no longer lists it.
```

Changes: `repos.toml`, and, when no burner runs here, the repository's scale sets on GitHub. burner then asks GitHub
whether each is gone, and says so; "not confirmed" means GitHub still listed it, or couldn't be asked: `burner down`
asks again. A running burner keeps serving the repository until it starts again, and would remake a scale set
deleted under it, so `remove` leaves it and says so:

```console
$ burner remove octo/demo
No longer serving octo/demo (repository 123456789) here.
The burner running here (process 3754) serves it until it starts again: burner up restarts it without it (a job under way finishes first) and removes its scale set from GitHub. If it was the last repository served, burner down does.
```

## burner list

```console
$ burner list
octo/demo  linux, linux-vm, macos  (id 123456789)
```

## burner up

Installs burner as your user's service and starts it: a LaunchAgent on macOS, a systemd user service on Linux (with
lingering, so it runs from boot and after you log out). Run again, it restarts the service on a new binary or a
changed config, when no job is under way; with one under way it changes nothing and says so.

```console
$ burner up
burner is up: process 2628, as a systemd user service (burner.service), with lingering on: it runs from boot and after you log out.
Its file: /home/you/.config/systemd/user/burner.service (it holds no token).
```

Changes: the service file and the service; on Linux, lingering for your user. On GitHub: a scale set for each
repository and environment, when burner starts.

## burner down

```
burner down [--wait]
```

Stops the service and removes it. The jobs under way end (GitHub marks them failed). With `--wait`, burner takes no
new job and stops once the jobs under way have ended.

```console
$ burner down
Stopping burner (process 2628): 0 attempts under way end, their instances and runners removed (up to 2m28s; what isn't done by then stays owed in the ledger).
burner is down: systemd burner.service removed.
Removed from GitHub: the scale set burner-linux-mybox-5c3d of octo/demo; GitHub no longer lists it.
Kept on this machine, so the next burner up doesn't fetch them again:
  the runner image, 1.84GB: docker image rm ghcr.io/actions/actions-runner:2.338.2@sha256:6d0b2d80d80f143f77dcb676e50920100bbb547e39e883454d57f45ab8c31300
  the network rule's holder image, 22.6MB: docker image rm burner-holder:a17cde4bc4ea
The ledger holds nothing: nothing of burner's is left to clean up.
```

Changes: removes the service file, the service, lingering if `burner up` turned it on, and this machine's scale sets
on GitHub, each asked of GitHub afterwards, as `remove` does. Keeps the config, the state folder and the images. Run by a burner with another state folder than the
service's, it leaves the service alone, removes only that burner's scale sets, and says to keep the images: the
service uses them.

## burner run

Serves in the foreground until Ctrl-C: what the service runs. A second Ctrl-C stops it at once, and what it owes is
settled at its next start. Use it to try burner, or with another config and state folder
([Configuration](configuration.md#a-second-burner-for-a-test)). Its scale sets stay on GitHub after it stops:
`burner down` removes them.

## burner status

What burner does here: how it runs, its build, the token, the runner release, the places taken in each pool, each
scale set, the jobs under way, what needs you, and the last jobs. Without a running burner it shows the ledger and
the last jobs. [Getting started](getting-started.md#6-watch-it) shows it during a job.

## burner logs

```
burner logs [-f] [-n N]
```

burner's log: the last 50 lines, or `N`. `-f` (or `--follow`) follows it. Lines marked `job|` are what a job's
runner printed: in part the job's, not burner's.

```console
$ burner logs -n 12
Lines marked "job|" are a job's runner's: they are in part the job's, not burner's.
2026-11-30 22:33:38 burner-linux-63pwosv3rg job| Exiting runner...
2026-11-30 22:33:38 octo/demo: burner-linux-mymac-1a2b-zyrfmjcxez's job ended: succeeded
2026-11-30 22:33:38 octo/demo: burner-linux-mymac-1a2b: GitHub counts 1 assigned, 1 running
2026-11-30 22:33:38 octo/demo: burner-linux-63pwosv3rg: runner exited 0
…
2026-11-30 22:33:58 burner-linux-7smijsdpef job| √ Removed .credentials
2026-11-30 22:33:58 burner-linux-7smijsdpef job| √ Removed .runner
2026-11-30 22:33:58 octo/demo: burner-linux-mymac-1a2b-nyf1dssp08's job ended: canceled
2026-11-30 22:33:58 octo/demo: burner-linux-mymac-1a2b: GitHub counts 0 assigned, 0 running
2026-11-30 22:33:58 burner-linux-7smijsdpef job| Runner listener exit with 0 return code, stop the service, no retry needed.
2026-11-30 22:33:58 burner-linux-7smijsdpef job| Exiting runner...
2026-11-30 22:33:58 octo/demo: burner-linux-7smijsdpef: runner exited 0
```

## burner env list, burner env check

`env list` shows the environments and their pools. `env check` checks that each can take a job, and makes a VM
clone to check a template inside ([Environments](environments.md#burner-env-check)).

## burner doctor

Checks burner's sign-in, gh, Docker, VMPal, the awake hold, the state folder, the config, each repository served,
and the service. A line that starts with `NO` is something to fix
([When something is wrong](troubleshooting.md#burner-doctor)); doctor then exits with 1.

## burner token set, burner token remove

`token set` keeps a fine-grained token for burner, read from standard input: with a terminal it asks without
showing what you type; `burner token set < file` reads a file. burner uses it before gh's. `token remove` forgets
it, and burner uses gh's again.

```console
$ burner token remove
burner's token is removed; burner uses gh's when gh is signed in.
```

Changes: the login keychain on macOS, `~/.config/burner/token` on Linux.

## burner version, burner help

```console
$ burner version
burner 0.0.1-snapshot (commit 66f0d4f, built 2026-12-01 23:44 UTC)
```
