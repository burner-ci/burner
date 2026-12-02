#!/bin/sh
# Installs burner for the user running it, without root: the release's
# archive for this system is downloaded, checked against the release's
# checksums, and its binary put in ~/.local/bin.
#
#   curl -fsSL https://github.com/burner-ci/burner/releases/latest/download/install.sh | sh
#
# BURNER_VERSION   a release's tag (v0.1.0); the latest by default
# BURNER_BIN_DIR   where the binary goes; ~/.local/bin by default
# BURNER_DOWNLOAD  where the release's files are; GitHub's by default (a test
#                  gives its own folder's URL)
#
# With gh installed and signed in, the archive's provenance is checked too:
# that GitHub's release workflow of burner-ci/burner built it.
#
# Everything is in a function, called on the last line: a download cut short
# defines nothing and runs nothing.
set -eu

# provenance checks with gh that burner's release workflow built the
# archive. It is skipped, and said, only when it can't be asked: no gh, gh
# signed out, a test's download, or BURNER_PROVENANCE=skip. Once asked, a
# check that fails stops the install.
provenance() {
	if [ -n "${BURNER_DOWNLOAD:-}" ]; then
		say "provenance not checked: a download from $BURNER_DOWNLOAD"
		return 0
	fi
	if [ "${BURNER_PROVENANCE:-}" = skip ]; then
		say "provenance not checked: BURNER_PROVENANCE=skip"
		return 0
	fi
	if ! command -v gh >/dev/null 2>&1; then
		say "provenance not checked: gh isn't installed (gh attestation verify checks it)"
		return 0
	fi
	# Whether gh holds a credential for github.com, asked of gh alone: a
	# network that fails later fails the check, not skips it.
	if ! gh auth token --hostname github.com >/dev/null 2>&1; then
		say "provenance not checked: gh isn't signed in to github.com (gh auth login)"
		return 0
	fi
	if out=$(gh attestation verify "$1" --repo burner-ci/burner \
		--signer-workflow burner-ci/burner/.github/workflows/release.yml 2>&1); then
		say "provenance ok: built by burner-ci/burner's release workflow"
	else
		say "gh attestation verify says: $(printf '%s' "$out" | tail -n 1)"
		die "the archive's provenance didn't check out: nothing was installed (if GitHub couldn't be reached, run this again; BURNER_PROVENANCE=skip installs on the checksum alone)"
	fi
}

install_burner() {
	say() { printf 'burner install: %s\n' "$*" >&2; }
	die() { say "$*"; exit 1; }

	if [ "$(id -u)" = 0 ] && [ -z "${BURNER_BIN_DIR:-}" ]; then
		die "run it as the user burner will serve as, not as root: burner runs as a user service (BURNER_BIN_DIR set allows root, for a folder of your choosing)"
	fi

	case "$(uname -s)" in
	Linux) os=linux ;;
	Darwin) os=darwin ;;
	*) die "burner runs on macOS and Linux, not on $(uname -s)" ;;
	esac
	m=$(uname -m)
	# A shell under Rosetta on Apple silicon says x86_64: the Mac's own is asked.
	if [ "$os" = darwin ] && [ "$(sysctl -n hw.optional.arm64 2>/dev/null)" = 1 ]; then
		m=arm64
	fi
	case "$m" in
	x86_64 | amd64) arch=amd64 ;;
	arm64 | aarch64) arch=arm64 ;;
	*) die "burner is built for arm64 and amd64, not for $m" ;;
	esac

	if [ -n "${BURNER_DOWNLOAD:-}" ]; then
		base=$BURNER_DOWNLOAD
	elif [ -n "${BURNER_VERSION:-}" ]; then
		base=https://github.com/burner-ci/burner/releases/download/$BURNER_VERSION
	else
		base=https://github.com/burner-ci/burner/releases/latest/download
	fi
	bindir=${BURNER_BIN_DIR:-$HOME/.local/bin}
	archive=burner_${os}_${arch}.tar.gz

	if command -v curl >/dev/null 2>&1; then
		fetch() { curl -fsSL --proto '=https,file' --tlsv1.2 -o "$2" "$1"; }
	elif command -v wget >/dev/null 2>&1; then
		fetch() { wget -q -O "$2" "$1"; }
	else
		die "neither curl nor wget is installed"
	fi
	if command -v sha256sum >/dev/null 2>&1; then
		sum() { sha256sum "$1" | cut -d' ' -f1; }
	elif command -v shasum >/dev/null 2>&1; then
		sum() { shasum -a 256 "$1" | cut -d' ' -f1; }
	else
		die "neither sha256sum nor shasum is installed: the download can't be checked"
	fi

	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"' EXIT INT TERM

	say "downloading $archive from $base"
	fetch "$base/checksums.txt" "$tmp/checksums.txt" || die "the release's checksums can't be downloaded"
	fetch "$base/$archive" "$tmp/$archive" || die "$archive can't be downloaded"

	# The archive's line in checksums.txt, by its exact name; nothing is
	# unpacked or installed unless its SHA-256 is that.
	want=$(awk -v f="$archive" '$2 == f { print $1 }' "$tmp/checksums.txt")
	[ -n "$want" ] || die "checksums.txt has no line for $archive"
	got=$(sum "$tmp/$archive")
	[ "$got" = "$want" ] || die "$archive's SHA-256 is $got, and the release says $want: nothing was installed"
	say "checksum ok: $got"
	provenance "$tmp/$archive"

	mkdir "$tmp/x"
	tar -xzf "$tmp/$archive" -C "$tmp/x" burner || die "$archive holds no burner"
	[ -f "$tmp/x/burner" ] && [ ! -L "$tmp/x/burner" ] || die "$archive's burner isn't a file"

	mkdir -p "$bindir"
	# Put next to the old one, then renamed over it: a running burner keeps its
	# binary, and no half-written file is ever at the path.
	cp "$tmp/x/burner" "$bindir/.burner.new"
	chmod 755 "$bindir/.burner.new"
	mv -f "$bindir/.burner.new" "$bindir/burner"
	say "installed $("$bindir/burner" version) at $bindir/burner"

	case ":$PATH:" in
	*":$bindir:"*) ;;
	*) say "$bindir isn't on your PATH: add  export PATH=\"$bindir:\$PATH\"  to your shell's profile" ;;
	esac
	say "next: burner doctor, then https://github.com/burner-ci/burner/blob/main/docs/getting-started.md"
}

install_burner "$@"
