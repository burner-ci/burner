<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/burner-logo-on-dark.svg">
  <img alt="burner" src="docs/images/burner-logo.svg" height="64">
</picture>

**burner isn't released yet.** There is no package to install, and the commands under [Install](#install) name
what the first release will provide. Until then you can [build it](CONTRIBUTING.md#building).

burner runs your GitHub Actions jobs on your own Mac or Linux machine, each in a new container or VM that is
deleted when the job ends. It is for one person or a small team who want their private repositories' CI on
hardware they already have, without a runner that keeps the last job's files.

## What a job can reach

A job in a container reaches the internet and nothing else: not your machine's services, not your local network,
not another job. A job in a VM reaches the internet, your machine's services that listen on more than
`localhost`, and your local network, so burner asks for your yes before it serves a repository on a VM.
[Security](docs/security.md) says what this protects and what it doesn't.

## What it needs

- A Mac with Apple silicon, or a Linux machine (tested on Ubuntu 26.04, arm64).
- Docker: Docker Desktop on a Mac, Docker Engine on Linux.
- GitHub: [gh](https://cli.github.com) signed in, or a fine-grained token with Administration (read and write)
  on the repositories you serve. You must be an administrator of those repositories.
- For jobs in VMs (macOS, or Linux with Docker inside): a Mac with VMPal and a template VM
  you make once ([Environments](docs/environments.md)).

## Install

Not available until the first release:

```sh
brew install --cask burner-ci/tap/burner                                            # macOS
curl -fsSL https://github.com/burner-ci/burner/releases/latest/download/install.sh | sh   # Linux
```

## A first green job

```sh
cd your-repo                 # a checkout of a private repository you administer
burner add                   # serve it here, on the linux environment
burner up                    # install burner as your user's service, and start it
```

In the workflow, change `runs-on` and push:

```yaml
jobs:
  test:
    runs-on: burner-linux
```

`burner status` shows the job while it runs, and the last jobs after. [Getting started](docs/getting-started.md)
goes through it with every command and what it prints.

## Where it stands

- Tested on real jobs: containers on a Mac and on Linux, Linux and macOS VMs on a Mac, the service under launchd and
  systemd, a kill, a logout and a restart with a job under way.
- Not tested: jobs on an x86 machine, Podman, repositories of an organization, more than one machine serving one
  repository. Not supported yet: rootless Docker ([Security](docs/security.md#a-job-in-a-container)).
- The macOS binaries aren't signed or notarized by Apple ([Security](docs/security.md#what-you-install)).
- Not built: VMs through Tart (for Macs without VMPal), GitLab, Windows.

## More

| Page | |
|---|---|
| [Getting started](docs/getting-started.md) | From nothing to a first green job, on a Mac and on Linux |
| [Writing workflows](docs/workflows.md) | The three labels, and what differs from GitHub's own runners |
| [Environments](docs/environments.md) | Containers, Linux VMs, macOS VMs, and how to make a VM template |
| [Configuration](docs/configuration.md) | `config.toml`, `repos.toml`, and where every file is |
| [Commands](docs/commands.md) | Each command, its flags, and what it changes |
| [Security](docs/security.md) | The token, what a job can reach, what burner doesn't protect against |
| [Running it](docs/running.md) | The service, sleep, restarts, upgrading, uninstalling |
| [When something is wrong](docs/troubleshooting.md) | Every message of `status` and `doctor`, and what to do |
| [How it works](docs/how-it-works.md) | A job's life, the ledger, recovery |
| [Questions](docs/questions.md) | How it compares, what it costs, what it won't do |

[Contributing](CONTRIBUTING.md) · [Changelog](CHANGELOG.md) · [Security policy](SECURITY.md) · MIT license
