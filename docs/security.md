# Security

Whoever can push to a repository burner serves, or have a workflow run there, can run code on your machine. burner
keeps that code in its instance, and keeps one job from reaching another. It doesn't protect a repository from its
own collaborators.

## What burner guarantees

- A job runs in a new container or VM, deleted when the job ends. It sees nothing of an earlier job.
- A job can't change what a later job runs in, nor reach another job, nor touch your machine's files or its Docker.
- A job gets no credential that lets it take a later job.

## The token

burner talks to GitHub with one of two tokens:

1. A **fine-grained token** you give it with `burner token set`. Make it at
   [github.com/settings/personal-access-tokens/new](https://github.com/settings/personal-access-tokens/new): the
   resource owner is the account or organization that owns the repositories, and "Only select repositories" names
   them. It needs **Administration: read and write** on each
   repository served (GitHub adds Metadata: read itself). Nothing else was needed in testing: not Actions, not
   Contents. Kept in the login keychain on macOS (service `burner`, account `github.com`), and in
   `~/.config/burner/token` on Linux, which burner refuses to use if anyone but you can read it.
2. **gh's token**, when none is set: burner asks `gh auth token` each time it needs one, and keeps no copy. gh's
   token usually reaches all your repositories, so a fine-grained token limited to the repositories served is the
   narrower choice.

A token you set comes first; if burner can't use it (the keychain refuses, the file is readable by others), that is
an error, not a reason to fall back to gh's. `burner status` and `burner doctor` say which token is in use, never
its value, and when it expires if it does ([When something is wrong](troubleshooting.md#token)).

The token is never written in the service's file, never given to an instance or to a program burner starts (except
macOS's `security`, which stores it in the keychain, on its standard input), and never logged. It goes to GitHub's API host only: a redirect elsewhere is refused before the token is sent.

The token is the most valuable thing burner holds: it can register runners on, and change the settings of, every
repository it reaches.

## Private repositories only, by default

`burner add` refuses a public repository: anyone can open a pull request in it, and a pull request can run a
workflow. It refuses an archived repository, an enterprise's internal one, and one you don't administer (only an
administrator can register runners).

burner goes by the repository's number on GitHub, not its name. A repository renamed is still served; a name taken
over by another repository (the one served was deleted or renamed, and another took its name) is refused.

The checks run at `add` and again before each job: a repository that turns public stops being served, and
`burner status` says why.

### Public repositories

`burner add --public` serves a public repository, and only while its Actions setting requires approval for all
outside contributors (in the repository's Settings, Actions, General: "Require approval for all external
contributors"). burner checks the setting at `add` and before each job; with a looser setting, its jobs wait. What
stays yours to watch: a maintainer who approves a bad pull request runs it on your machine, and triggers that run
without approval, such as `pull_request_target`, run there too.

## What a job can reach

### A job in a container

The internet, and nothing else. Each job gets its own Docker network and a small container beside it that sets a
firewall before the job starts: it refuses every address that isn't public (private ranges, carrier NAT, loopback,
link-local, multicast, reserved ranges), the cloud metadata address, Azure's host address, and your machine's own
public addresses; IPv6 is off. The job's container joins that network without the right to change the firewall,
without raw sockets, without privileges, and with nothing of your machine mounted, Docker's socket included.
burner reads the firewall back and starts no job if it isn't exactly that.

Tried from inside real jobs, on Docker Desktop on a Mac and on Docker on Ubuntu: a service on the machine (by
`host.docker.internal` and by its address), the local network's router, the container's gateway, another job's
container and the metadata address were all refused; the internet answered, by name and by address. Root inside the
job couldn't remove the firewall.

Not tested: OrbStack, Colima, Podman, rootless Docker, an x86 machine, a job that needs IPv6. Not covered: a Docker
daemon on another machine (`DOCKER_HOST`); a cloud machine's public address that isn't on any of its interfaces;
an address the machine gets while a job runs. A job that needs one private address (a registry on your network)
can't have it yet.

### A job in a VM

The internet, your machine's services that listen on more than `localhost` (a development server on all addresses,
file or screen sharing), and your local network (the router, the other machines on it). Not your machine's services
that listen on `localhost` only, and not the other VMs. Nothing of your Mac is shared with the clone: burner takes
shared folders, forwarded ports, the clipboard and VMPal's local VMs network out of each clone before it starts.

burner can't keep a VM to the internet alone: VMPal offers no network setting that does, and a firewall inside the
VM would be the job's to remove (jobs have `sudo`). So `burner add` says what a VM job reaches and serves a
repository on a VM environment only after your yes, typed or given with `--allow-local-network`. The yes is kept in
`repos.toml` for that repository.

## The runner's own credential

While a job runs, the runner in its instance holds the credential it talks to GitHub with, and the job, running as
the same user, can read it. Tried on a real job: taken from the instance while the job ran, it worked; after the
job, GitHub refused it. It serves the job it came with and nothing after.

## What you install

Each release has an archive per system, and `checksums.txt` with their SHA-256.

- **The install script** downloads the archive and `checksums.txt` from the same release, and installs nothing
  unless the archive's SHA-256 is the one listed. That proves the download is whole, not who made it: someone who
  could change the release's files could change both.
- **Homebrew** checks the archive against the SHA-256 written in the cask, in the tap `burner-ci/homebrew-tap`.
- **Who made it**: each release carries a signed statement of the workflow, commit and tag that built each
  archive (GitHub's artifact attestation). Check one with
  `gh attestation verify burner_linux_amd64.tar.gz -R burner-ci/burner`. GitHub makes these for public
  repositories only, so this hasn't been tried on a real release yet: the first one will be.
- **macOS**: the binaries aren't signed with an Apple Developer ID or notarized by Apple. macOS refuses to run a
  file marked as downloaded (`com.apple.quarantine`) that Apple hasn't notarized; run from a script, the first run
  of such a file waited before burner started, until it was killed (seen on macOS 26.6). Homebrew marks what a cask
  installs, so burner's cask takes the mark off burner's binary once Homebrew has checked its SHA-256. The script
  downloads with `curl`, which marks nothing. Either way Apple's own check of the binary doesn't run.
- **The network rule's image** is built by the project from Alpine, pinned by digest, and a release of burner
  pulls it by its digest: Docker checks what it gets. A build of burner from source before the first release
  builds the same recipe on your machine instead (`burner-holder:…`, as `burner down` shows).
- **GitHub's runner**: the container image is pulled by digest; the archive copied into VMs is checked against the
  SHA-256 GitHub publishes with the release, outside the VM and again inside.
- burner never updates itself: a new version is installed only by you.

## What burner doesn't protect against

- **Your collaborators.** Whoever can push can run code here, as on any self-hosted runner.
- **Secrets a workflow hands a job.** They are the job's to leak, as on GitHub's own runners.
- **Caches and artifacts.** They pass between jobs through GitHub, outside burner: a job that holds secrets
  shouldn't restore what a less trusted job saved.
- **A job's use of the internet.** It can reach anything public: pull what it likes, send what it has.
- **A VM job and your network**, unless you keep sensitive services off it (see above).

Report a security problem as [SECURITY.md](../SECURITY.md) says.
