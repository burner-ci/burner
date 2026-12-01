# When something is wrong

Start with `burner status` and `burner doctor`. `status` lists what needs you under **Needs you**; `doctor` marks
what is wrong with `NO`. `burner logs` says what burner did, and when.

## The attention list

What needs you is one list, each item with its cause and its remedy, shown by `burner status` and `burner doctor`.
An item clears by itself once what caused it is put right. A command you set in `config.toml` is run when an item
appears and when it clears ([Configuration](configuration.md#attention)). Items by their key:

### token

> burner's GitHub token (the one set with burner token set) expires on 6 December 2026, in 5 days: from then GitHub
> refuses it, and burner's jobs wait

GitHub says when a token expires; burner tells you a week before. Make a new fine-grained token with the same access
(Administration, read and write, on the repositories served), and give it to burner: `burner token set`. A token
without an end date gives no such item. For gh's token, the remedy is to sign gh in again (`gh auth login`), or to
give burner a token of its own.

### sign-in

> burner's GitHub sign-in fails: …

GitHub refuses burner's token, or there is none. Sign gh in (`gh auth login`), or set a token (`burner token set`).
`burner doctor` checks the token.

### refused:octo/demo

> octo/demo is not served: …

burner won't serve the repository now. The words say why, with the remedy:

- it is public (add it with `--public`, [Security](security.md#public-repositories)), or public and its setting
  doesn't require approval for all outside contributors;
- burner's sign-in doesn't administer it;
- it is archived, or an enterprise's internal repository;
- the name now belongs to another repository (the one served was renamed or deleted): add it under its new name, or
  remove the entry (`burner remove --id N`).

Its jobs wait; burner checks again every five minutes.

### ready:linux, ready:linux-vm, ready:macos

> the macos environment can't take a job: VMPal has no VM named "macos-ci", the macos template

An environment can't take a job. Its jobs wait in GitHub's queue; the other environments go on. The remedy is in the
item. The causes:

| Cause | What to do |
|---|---|
| no linux-vm (or macos) template is named | name it in `config.toml`: `[templates]` |
| VMPal has no VM named "…" | make it, or name the right VM; `vmpal list` lists them |
| 2 VMs are named "…" | rename all but the template |
| the VM "…" runs … , and the … environment needs … | name a VM of the right system |
| the template "…" is running (or paused, suspended) | shut it down: `vmpal stop <template>` |
| agent control is off in the template "…" | `vmpal set <template> --agent-control on` |
| the template "…" has no VMPal Tools | start it, `vmpal reinstall-tools <template>`, shut it down |
| the VMPal Tools in the template "…" are behind VMPal's | start it, give them a minute to update, shut it down |
| VMPal doesn't answer | open VMPal; `burner doctor` checks the `vmpal` command |
| the runner to copy into a … clone can't be had | burner fetches it again within the hour, or when it starts |
| Docker doesn't answer | start Docker |
| the runner image … can't be had | the registry can't be reached; it is tried again |

Once it is put right, the item clears and the jobs run within 30 seconds. A runner that couldn't be fetched is
tried again within the hour, or when burner starts. A change to `config.toml` (a template's name) takes effect when
burner starts again: `burner up`.

### disk:linux, disk:linux-vm, disk:macos

> the macos environment can't take a job: the disk the macos clones go on (…) has 3.0 GB left, and a clone needs 25.0 GB

A disk is too full for an instance; the key names the environment (`disk:linux` is the containers'). Free room on it:
for containers, `docker system df` says what takes Docker's disk, and `docker image prune` and
`docker builder prune` give it back. Or lower what burner asks for, under `[disk]` in `config.toml`.

### cleanup

> 1 instances or runners couldn't be cleaned up after 3 tries (last: …); an instance that stays holds its pool's place

burner couldn't delete an instance or a runner's registration (Docker, VMPal or GitHub didn't answer, or refused).
It keeps trying. `burner status` lists them under what is owed; `burner doctor` checks Docker and GitHub.

### runner

> burner's runner 2.338.2 is more than 21 days behind the latest release, …

burner couldn't fetch a newer runner release for three weeks; GitHub stops sending jobs to a runner 30 days behind.
`burner doctor` checks GitHub; `burner logs` says what failed.

## burner doctor

Each line `doctor` can mark `NO`, by its name:

| Line | Says | What to do |
|---|---|---|
| `sign-in` | burner has no GitHub token | `gh auth login`, or `burner token set` |
| `sign-in` | …, which GitHub refuses | the token was revoked or has expired: set another |
| `sign-in` | the token file … can be read by others | `chmod 600 ~/.config/burner/token` (Linux) |
| `security` | `/usr/bin/security` can't be run (macOS) | the keychain tool is part of macOS: check the system |
| `docker` | not found | install Docker |
| `docker` | found at …, and the daemon doesn't answer | start Docker (Docker Desktop on a Mac) |
| `vmpal` | found at …, and VMPal doesn't answer | open VMPal |
| `state` | … can be read by others (mode …) | `chmod 700` the state folder |
| `state` | the ledger can't be read | see [How it works](how-it-works.md#the-ledger): burner won't guess at it |
| `config` | … can't be used: … | fix the file at the line named; nothing was changed |
| `repo octo/demo` | octo/demo is not served: … | as [refused](#refusedoctodemo) above |
| `repo octo/demo macos` | no macos template is named, or the yes to a VM job's network wasn't given | name the template; `burner add octo/demo --env macos` asks |
| `attention` | the items of the attention list | as above; a token ending within a week is one |
| `service` | burner ended, and the system starts it again shortly | `burner logs` says why it ended |
| `service` | … is installed, and burner isn't running | `burner logs` says why; `burner up` starts it |
| `binary` | it runs another binary than this one, or the config changed since it started | `burner up` restarts it when no job is under way |

`gh`, `awake` and `burner run` are never `NO`: they say what is there.

## A job that waits

GitHub shows the job "Waiting for a runner to pick up this job". Check, in order:

1. `burner status`: is burner running, and is the repository's scale set "watched"? The other states: "not
   watched yet" (burner has just started, or is making the scale set), "GitHub doesn't answer" (it tries again),
   "refused: …" (an item under **Needs you** says why), "paused until …" (GitHub refused too often: it waits).
2. Is there an item under **Needs you**? It says why jobs of that environment wait.
3. Does `runs-on` match? `burner-linux`, `burner-linux-vm`, `burner-macos`, served for that repository
   (`burner list`). A job asking for another architecture (`X64` on an Apple silicon Mac) waits forever.
4. Are the pool's places taken (`Places taken` in `status`)? The job runs when one frees.

## A job GitHub cancels after five minutes

GitHub withdraws a job no runner took within five minutes, and offers it again: burner follows, and the job still
runs. A job that ends cancelled was cancelled on GitHub, or ran past its `timeout-minutes`.

## Docker isn't running

Container jobs wait, with a `ready:linux` item; `doctor` says `docker … the daemon doesn't answer`. Start Docker. On
a Mac, Docker Desktop may start after burner at login: burner starts again until it answers.

## A template that isn't ready

VM jobs of that kind wait, with a `ready:…` item naming the cause ([above](#readylinux-readylinux-vm-readymacos)).
`burner env check` checks the template in a clone and says what is missing inside it.

## A full disk

No instance is made, with a `disk:…` item ([above](#disklinux-disklinux-vm-diskmacos)).

## A token about to expire

A `token` item, a week before ([above](#token)).
