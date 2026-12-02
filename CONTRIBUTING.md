# Contributing

## Building

burner is one Go program. With Go as recent as `go.mod` asks (1.27):

```sh
git clone https://github.com/burner-ci/burner.git
cd burner
go build -o ~/.local/bin/burner ./cmd/burner
```

`burner up` refuses a binary that `go run` built: the service needs a binary that stays where it is.

## Tests

```sh
go vet ./...
go test ./...            # all of it, on fakes: no Docker, VMPal or GitHub needed
go test -short ./...     # the same, faster: what CI runs on macOS
```

The tests against real backends sit behind build tags. Each makes throwaway instances, runners and scale sets, and
removes them.

| Tag | What it tests | It needs |
|---|---|---|
| `docker` | the container environment and its network rule | Docker; `BURNER_TEST_HOST_ADDR` names a public address on an interface, to check it is refused |
| `vmpal` | the VM environment | a Mac with VMPal; `BURNER_TEST_VMPAL_LINUX` and `BURNER_TEST_VMPAL_MACOS` name shut-down templates, which are cloned and never changed |
| `github` | the GitHub adapter and the repository check | `BURNER_TEST_REPO`, a private repository you administer and use for nothing else; `BURNER_TEST_WORKFLOW`, a workflow there run by `workflow_dispatch` with the inputs `label` and `n`; `BURNER_TEST_DOCKER=1` to run real runners in containers; `BURNER_TEST_PUBLIC_REPO` and `BURNER_TEST_PUBLIC_APPROVAL` for the public-repository check |
| `github docker` | `burner run` end to end, with real jobs | both of the above |
| `keychain` | the token in the macOS keychain | a Mac; it writes and removes an item of its own |
| `awake` | keeping a Mac awake | a Mac |

```sh
go test -tags docker -count=1 ./internal/env/docker
BURNER_TEST_VMPAL_LINUX=ubuntu-ci go test -tags vmpal -count=1 ./internal/env/vmpal
```

CI runs the plain tests on Linux and macOS, and the `docker` tests on Linux.

## The documentation

The pages in `docs/` are checked by `go test ./docs`: every command, flag, `config.toml` key and attention item in
the code must be in the pages, and the other way round, and every link between the pages must lead somewhere. The
output shown in the pages comes from real runs; when burner's words change, run the command again and paste what it
prints. Examples use the repository `octo/demo` and made-up machine names.

## Releasing

A release is built by `.github/workflows/release.yml` when a `v*` tag is pushed; GoReleaser
(`.goreleaser.yaml`) makes the archives, `checksums.txt` and the Homebrew cask, and the workflow attests the
archives. The release's notes are the version's section of `CHANGELOG.md`.

1. **The network rule's image, when `internal/env/docker/holder.Dockerfile` changed or none is published yet.** Run
   the `holder` workflow (Actions, holder, Run workflow). Its summary prints the line
   `const HolderRef = "ghcr.io/burner-ci/burner-holder@sha256:…"`: put it in `internal/env/docker/docker.go` in a pull
   request. The release workflow refuses to release without it. The first time, make the package public (the
   organization's Packages, burner-holder, Package settings) and check that it can be pulled without signing in:
   `docker logout ghcr.io; docker pull ghcr.io/burner-ci/burner-holder@sha256:…`.
2. **The changelog**: the version's section in `CHANGELOG.md`.
3. **The tag**, on main: `git tag v0.1.0 && git push origin v0.1.0`.
4. **Check** the release: `gh attestation verify burner_linux_amd64.tar.gz -R burner-ci/burner` on a downloaded
   archive, `brew install --cask burner-ci/tap/burner`, and the install script.

To build what a release would, without publishing anything:

```sh
HOMEBREW_TAP_TOKEN=unused goreleaser release --snapshot --clean   # into dist/
BURNER_DOWNLOAD=file://$PWD/dist BURNER_BIN_DIR=/tmp/b sh install.sh
```

CI does this on every pull request, on Linux.

## Changes

One pull request for one change, with its tests. `gofmt` and `go vet` clean. Say in the description what you tried
on a real backend, and what you didn't.
