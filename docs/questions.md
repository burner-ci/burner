# Questions

## How is it different from a self-hosted runner that is always on?

GitHub's own runner, installed on a machine, runs every job in the same place: what one job leaves (files, a
tool it installed, a credential it found) the next one sees. burner makes a new container or VM for each job and
deletes it after, and keeps a container job off your machine and your network.

## From GitHub's own runners?

GitHub's runners are machines GitHub owns; private repositories get a monthly allowance of minutes, then pay for
more. burner's run on your machine, with what your machine has: an Apple silicon Mac's macOS
VMs, your Linux machine's CPUs. GitHub's hosted runners have many more tools installed than burner's container
([Writing workflows](workflows.md#what-differs-from-githubs-own-runners)).

## From actions-runner-controller?

actions-runner-controller runs one-job runners in a Kubernetes cluster, using the same scale sets burner uses. burner
needs no cluster: one machine, Docker, and for VMs, VMPal. It also runs macOS jobs, which a Kubernetes cluster
doesn't.

## What does it cost?

burner is free (MIT license). It needs a machine that is on while jobs come. What GitHub charges, if anything, for
jobs on self-hosted runners is in GitHub's own billing terms.

## Can several machines serve one repository?

Each machine makes its own scale set, and GitHub gives each job to one of them. It works by design and wasn't tested
with two real machines.

## What it won't do

- Serve a public repository unless you say so, and only with approval required for outside contributors.
- Run jobs on Windows, or macOS jobs on anything but an Apple silicon Mac.
- Run a job for another architecture than the machine's.
- Keep anything between jobs: use `actions/cache`.
- Send anything anywhere but GitHub: no telemetry.

Not yet: VMs on Macs without VMPal (Tart, after the first release), GitLab, organization-wide runners.
