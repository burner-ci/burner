# Running it

## The service

`burner up` installs burner as your user's service, which the system starts and restarts:

| | macOS | Linux |
|---|---|---|
| What | a LaunchAgent, `io.github.burner-ci.burner` | a systemd user service, `burner.service` |
| Runs | while you are logged in | from boot, logged in or not (`burner up` turns lingering on) |
| Restarted | when burner is killed or ends with an error, after 30 s | the same |
| Not restarted | after `burner down`, or a stop burner was asked for | the same |

On a Mac, burner runs in your login session because VMPal needs it. A Mac that should serve while nobody is there
is set to log in by itself (System Settings, Users & Groups, Automatically log in).

The service's file holds no token and no `PATH`. burner finds docker, gh and vmpal itself, on the `PATH` or where
they are usually installed, and `burner doctor` says where.

## Sleep

While a job runs, burner keeps the machine awake: on a Mac it holds off idle sleep, and system sleep on power
(`caffeinate -i -s`); on Linux it holds off idle (a service may not hold off a sleep you ask for). It lets go when
the last job ends. On battery, a Mac's system sleep isn't held off.

If a Mac sleeps while a VM is being made, the time asleep doesn't count toward burner's limits.

## Logout, restart, power

- **Logout on a Mac** stops burner and its jobs (the LaunchAgent goes with your session). At the next login burner
  starts again, deletes what the jobs left, and serves. Docker Desktop may start after burner: burner tries again
  until Docker answers.
- **Logout on Linux** changes nothing: burner keeps running, and so do its jobs.
- **A restart** ends the jobs under way. On Linux burner is back as soon as the machine is; on a Mac, once you are
  logged in.
- **Power lost** is the same as a restart, without the clean stop: what the jobs left (a container, a VM clone, a
  runner registered on GitHub) is in burner's [ledger](how-it-works.md#the-ledger), and burner deletes it when it
  next starts.

## What happens to a job when burner stops

- **`burner down`**: burner asks each runner to stop, which cancels its job and tells GitHub (the job fails within
  seconds), then deletes the instances and the runners' registrations. Under launchd this fits in its 60 seconds;
  what isn't done by then is finished at the next start.
- **`burner down --wait`**: burner takes no new job, lets the jobs under way finish, then stops.
- **burner killed** (or crashed): the service starts it again; it deletes what the dead one left, and GitHub fails
  those jobs within seconds.
- **The machine shut down or lost power**: the runner usually tells GitHub as its container or VM stops. When it
  can't (a power cut), GitHub fails the job when it misses the runner, about 10 minutes later.

A job that GitHub ends is never run again by burner; push again, or re-run it on GitHub.

## Runner releases

burner uses GitHub's newest runner release, checked when burner starts and once a day: the image by its digest for
containers, the file checked against GitHub's SHA-256 for VMs. A new release is fetched before it is used; jobs under
way keep theirs. If burner can't fetch a new release for 21 days, it says so in `burner status` (GitHub stops
sending jobs to a runner 30 days behind). Nothing in your templates needs updating for a release.

## Upgrading

Install the new binary (`brew upgrade burner`, or the install script again), then `burner up`. With no job under
way, burner restarts on it; with one, it says so and changes nothing: run `burner up` again once the job has ended.
`burner status` shows the build that runs. The service names Homebrew's link (`/opt/homebrew/bin/burner`), which
`brew upgrade` points at the new version, so the old version's folder can go. burner never updates itself.

## Uninstalling

Remove the state folder only once `burner down` says "The ledger holds nothing". If it lists something still owed
(Docker, VMPal or GitHub didn't answer), start burner again (`burner up`, or `burner run` and Ctrl-C) once they
answer: it settles what is owed when it starts. The ledger is the only record of what to delete.

```sh
burner down            # stops the service, removes it and this machine's scale sets on GitHub
burner token remove    # on a Mac, if you set one (on Linux it is in ~/.config/burner, removed below)
rm -r ~/.config/burner ~/.local/state/burner
rm ~/.local/bin/burner # or: brew uninstall --cask burner
docker image rm …      # the two commands burner down printed
```

`burner down` prints each scale set it removed from GitHub, and what it keeps on the machine, with the command that
removes each: the runner image (about 1.8 GB), the network rule's image (about 23 MB) and, on a Mac with VM jobs,
the runner's files for VMs (about 260 MB, in the state folder). Keep the runner image if something else of yours
uses it.

`burner down` removes this machine's scale sets from GitHub, those of a burner that only ran in the foreground
(`burner run`, then Ctrl-C) too, and asks GitHub after each whether it is gone. A line that says "not confirmed"
names one GitHub still listed: run `burner down` again before removing the state folder, which holds the list of
them (`registered.json`).
