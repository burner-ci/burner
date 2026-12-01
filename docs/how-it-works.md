# How it works

For users who want to know what burner does with their machine, and for contributors.

## A job's life

```mermaid
sequenceDiagram
    participant GH as GitHub
    participant B as burner
    participant L as ledger
    participant I as instance (container or VM)
    B->>GH: listen on the scale set (one per repository, environment and machine)
    GH-->>B: a job is assigned to it
    B->>B: checks the repository, and that the environment is ready
    B->>L: writes the attempt, with the instance's name, before making it
    B->>I: makes the instance
    B->>L: notes the instance's ID
    B->>GH: asks for a runner for one job (its secret)
    B->>I: starts the runner, with the secret on its standard input
    I->>GH: the runner takes the job and runs it
    GH-->>B: the job ended
    B->>I: deletes the instance
    B->>GH: removes the runner's registration
    B->>L: moves the attempt to the journal
```

1. **Demand.** burner holds one session per scale set with GitHub. GitHub tells it how many jobs are assigned to the
   scale set, running ones included. burner starts one instance for each job that has none, while the environment's
   pool has a place. It tells GitHub how many it could take, so GitHub doesn't assign more.
2. **Checks.** Before each instance: the repository is still the one added, still private (or still meets
   `--public`'s rule), and the environment is ready (Docker answers, the template is there and shut down, the disk
   has room). A check that fails takes no place.
3. **The attempt is written first.** burner writes what it is about to make, with a name it chose, in the ledger,
   then makes it. If burner dies at any moment after, the ledger has the name to find it by.
4. **The instance.** A container on its own network, behind the firewall of [Security](security.md#a-job-in-a-container);
   or a clone of the template, its settings cleared of anything of your Mac's, with GitHub's runner copied in and
   checked against its digest.
5. **The runner.** GitHub makes a runner for one job and gives burner its secret. burner starts the runner in the
   instance with the secret on standard input: it is on no command line, and in no file burner keeps.
6. **The end.** The runner exits after its job. burner deletes the instance and the runner's registration, and the
   attempt leaves the ledger for the journal, which `burner status` shows.

A runner that has no job three minutes after it started listening is given up: its job was cancelled, or went to
another runner. A runner that takes a job at that moment wins, and runs it.

## The ledger

`ledger.json` in the state folder holds every attempt that isn't finished: its repository, environment, the
instance's name and ID, the runner's name and ID, and what is still owed: the instance to delete, the registration
to remove. It is written before each step (written, synced, renamed), so a crash never leaves something burner
doesn't know of.

burner deletes only what the ledger names: a container with the name and label burner gave it, a VM by the ID
VMPal gave it. Never something found by a pattern.

A ledger burner can't read stops it, with a message. It is never guessed at or emptied.

## Recovery

When burner starts, it settles the attempts of a burner that is no longer running (killed, crashed, the machine
restarted): each instance deleted, each runner removed. Before that, the runner in a VM or container that still runs
is asked to stop, so that it tells GitHub its job ended. What can't be settled (Docker or GitHub not answering)
stays owed, holds its pool's place if its instance may still exist, is tried again, and shows in `burner status`.

## Stopping

On `burner down` or Ctrl-C, burner stops each runner (which cancels its job and tells GitHub), deletes the
instances and registrations. It gives the cleanup 90 seconds (30 under launchd, which allows a LaunchAgent 60);
`burner down` waits for the whole stop, and says how long that may take (2m28s under systemd). What isn't done by
then stays owed, and is settled at the next start.

## GitHub's side

burner uses GitHub's **runner scale sets**: a queue per repository, environment and machine, with a long-poll
session that tells burner of jobs as they are assigned. A job is matched to a scale set by its labels. A runner is
made for one job (a "just in time" runner): its registration can take that job and no other.
