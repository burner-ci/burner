# Writing workflows for burner

A job asks for burner with its `runs-on`. Each label is one **environment**, the kind of instance the job runs in:

| `runs-on` | The job runs in | Needs |
|---|---|---|
| `burner-linux` | a new Docker container | Docker |
| `burner-linux-vm` | a new Linux VM, with Docker inside | a Mac with VMPal, and a Linux template |
| `burner-macos` | a new macOS VM, with Xcode | a Mac with Apple silicon, VMPal, and a macOS template |

The repository must be served on that environment here: `burner add octo/demo --env linux,linux-vm,macos`.

Each label also comes with GitHub's usual ones, so a list works too: `[self-hosted, Linux, ARM64, burner-linux]`.
A job that asks for another architecture than the machine's (`X64` on an Apple silicon Mac) stays queued: burner
runs native jobs only.

## Examples

A container:

```yaml
jobs:
  test:
    runs-on: burner-linux
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-node@v4
        with:
          node-version: 22
          cache: npm
      - run: npm ci
      - run: npm test
```

A Linux VM, to build and run Docker images:

```yaml
jobs:
  image:
    runs-on: burner-linux-vm
    steps:
      - uses: actions/checkout@v4
      - run: docker build -t app .
      - run: docker run --rm app true
```

A macOS VM:

```yaml
jobs:
  build:
    runs-on: burner-macos
    steps:
      - uses: actions/checkout@v4
      - run: xcodebuild -version
      - run: xcrun simctl list runtimes
```

## What differs from GitHub's own runners

Each claim here was tried on a real job (2026-11-30, the runner image 2.338.2).

**A container is small.** It is GitHub's own runner image (`ghcr.io/actions/actions-runner`), Ubuntu 24.04, not the
large image of GitHub's hosted runners. It has git, curl, jq, unzip, tar, gzip, python3, sudo and apt-get. It
doesn't have Node, wget, zip, xz, make, gcc or gh. Use the setup actions (`actions/setup-node`,
`actions/setup-python`, …), or install packages: `sudo` works without a password, and
`sudo apt-get install -y …` works.

**A container has no Docker.** `docker` is installed, and there is no daemon to talk to: burner gives a job no
Docker socket, since with it a job could reach the machine. So in a container:

| | `burner-linux` | `burner-linux-vm` |
|---|---|---|
| `docker build`, `docker run` | no | yes |
| Service containers (`services:`) | no: the job fails at once | yes |
| Container jobs (`container:`) | no: the job fails at once | yes |

Use `burner-linux-vm` for these. Actions that run in their own Docker image (`runs: using: docker`) need Docker too, so
they can't run in a container either; that wasn't tried in a VM.

**Each job starts empty.** Nothing is kept between jobs: not the checkout, not a package cache, not Docker's images.
`actions/cache` and `setup-*` with `cache:` work as on GitHub's runners (they store through GitHub); a cache saved
by one job was restored by the next, in a new container.

**Time limits.** `timeout-minutes` works as on GitHub: a job over it is cancelled, and burner removes its container.
burner's own limit is 24 hours a job. A runner that waits three minutes for a job and gets none is stopped.

**CPUs and memory.** A container gets a share of Docker's CPUs (Docker's count divided among the containers that
may run at once) and 4 GB of memory; [Configuration](configuration.md#container) changes both. Inside, `nproc` and
`free` show all of Docker's, not the share: a build tool that starts one worker per CPU starts too many, and still
runs. In a VM, the job has the VM's CPUs and memory, set in the template.

**What a Linux VM has** is what its template has (Ubuntu 26.04 with Docker, here). **What a macOS VM has** is what
its template has: Xcode, Homebrew on the PATH of a login shell, the simulator runtimes installed. A macOS VM here
had no Node and no Docker. [Environments](environments.md#making-a-template) says how to make a template.

**The network.** A container reaches the internet and nothing else. A VM reaches your machine's services and your
local network too. [Security](security.md#what-a-job-can-reach).

**Not tested:** a job that needs IPv6, and a job on an x86 machine.
