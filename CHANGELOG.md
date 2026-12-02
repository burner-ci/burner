# Changelog

## 0.1.0 (not released yet)

The first version.

- Each GitHub Actions job in a new instance, deleted after: a Docker container (`burner-linux`) on macOS and Linux;
  a Linux VM (`burner-linux-vm`) or a macOS VM (`burner-macos`) through VMPal on an Apple silicon Mac.
- GitHub's runner scale sets, one per repository, environment and machine; a runner made for one job.
- A container job reaches the internet and nothing else; a VM job's wider reach needs your yes.
- Private repositories only, unless added with `--public` and requiring approval for outside contributors.
- A ledger of what burner made and still owes, settled after a crash, a kill or a power cut.
- A service: a LaunchAgent on macOS, a systemd user service on Linux.
- `status`, `logs`, `doctor`, `env check`, and an attention list with a command to run when it changes.
- A fine-grained token in the keychain or a file, or gh's sign-in.
- `burner down` and `burner remove` take this machine's scale sets off GitHub and ask GitHub afterwards whether each
  is gone.
- Installed with Homebrew (a cask) or a script that checks the download; archives for macOS and Linux, arm64 and
  amd64, with checksums and build provenance.
