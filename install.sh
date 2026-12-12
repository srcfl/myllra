#!/bin/sh
# Installs myllra, the command line of Myllra's small core, from a release of srcfl/myllra. It picks
# the file for this machine, checks its SHA-256 sum and puts it at ~/.local/bin/myllra, with
# ~/.local/bin/myller as a link to it, so scripts and services from before the rename (Myllra was
# called Myller until v0.4.0) run the new one. Download with gh, GitHub's command line.
#
#   gh api repos/srcfl/myllra/contents/install.sh -H "Accept: application/vnd.github.raw" | sh
#
# MYLLRA_VERSION picks a release such as 0.23.0. The newest is the default. MYLLRA_INSTALL_DIR picks
# another folder. The file must also carry the release's GitHub build attestation, which every
# release since v0.9.0 has: the checksums come from the same release as the file, so they catch a
# broken download but not a swapped release. MYLLRA_SKIP_ATTESTATION=1 installs on the checksums
# alone, for an older release or a gh without "gh attestation verify". Each MYLLRA_ variable is also read under its old name, MYLLER_, which is what
# `myller update` from before the rename sets. README.md, "Install", gives the same steps by hand, and tests/installscript
# tests this file.
set -eu

repo=srcfl/myllra
# Releases are tagged v<version>, such as v0.1.0.
prefix=v
team_url=https://sourceful.myllra.io

fail() {
    echo "install: $*" >&2
    exit 1
}

# A path with its folder resolved, so two spellings of one place compare equal.
resolved() {
    echo "$(cd "$(dirname "$1")" && pwd -P)/$(basename "$1")"
}

# Everything runs from this function, called on the last line: a script that arrives cut short
# through the pipe then does nothing, instead of half the work.
main() {
    dir=${MYLLRA_INSTALL_DIR:-${MYLLER_INSTALL_DIR:-$HOME/.local/bin}}
    want_version=${MYLLRA_VERSION:-${MYLLER_VERSION:-}}
    skip_attestation=${MYLLRA_SKIP_ATTESTATION:-${MYLLER_SKIP_ATTESTATION:-0}}

    command -v gh >/dev/null 2>&1 ||
        fail "this needs gh, GitHub's command line (https://cli.github.com), signed in with \"gh auth login\" as someone who may read $repo"

    # The file names end in a target triple, such as aarch64-apple-darwin, as
    # .github/workflows/release.yml names them.
    case $(uname -s) in
        Darwin) os=apple-darwin ;;
        Linux) os=unknown-linux-musl ;;
        *) fail "there is no myllra for $(uname -s); build it from a checkout with \"go install ./cmd/myllra\"" ;;
    esac
    case $(uname -m) in
        arm64 | aarch64) arch=aarch64 ;;
        x86_64 | amd64) arch=x86_64 ;;
        *) fail "there is no myllra for $(uname -m); build it from a checkout with \"go install ./cmd/myllra\"" ;;
    esac

    if [ -n "$want_version" ]; then
        tag=$prefix${want_version#v}
    else
        # gh lists the newest release first.
        tags=$(gh release list --repo "$repo" --limit 100 --exclude-drafts --exclude-pre-releases \
            --json tagName --jq '.[].tagName') ||
            fail "could not list the releases of $repo; \"gh auth status\" says whether gh is signed in"
        tag=$(printf '%s\n' "$tags" | grep "^$prefix" | head -n 1)
        [ -n "$tag" ] || fail "$repo has no release of this myllra yet (no tag $prefix*)"
    fi
    version=${tag#"$prefix"}
    case "$version" in
        '' | *[!0-9A-Za-z.+-]*) fail "invalid release version (expected a version such as v0.23.0)" ;;
    esac
    file=myllra-$version-$arch-$os

    tmp=$(mktemp -d)
    stage=
    trap 'rm -rf "$tmp" ${stage:+"$stage"}' EXIT

    gh release download "$tag" --repo "$repo" --dir "$tmp" --pattern SHA256SUMS ||
        fail "could not fetch SHA256SUMS from the release $tag of $repo"
    # Releases from before the rename (v0.3.1 and older) name their files myller-.
    if ! awk -v file="$file" '$2 == file { found = 1 } END { exit !found }' "$tmp/SHA256SUMS" &&
        awk -v file="myller-$version-$arch-$os" '$2 == file { found = 1 } END { exit !found }' "$tmp/SHA256SUMS"; then
        file=myller-$version-$arch-$os
    fi
    want=$(awk -v file="$file" '$2 == file { print $1 }' "$tmp/SHA256SUMS")
    [ -n "$want" ] || fail "SHA256SUMS of the release $tag does not list $file; nothing was installed"
    gh release download "$tag" --repo "$repo" --dir "$tmp" --pattern "$file" ||
        fail "could not fetch $file from the release $tag of $repo"
    gh release download "$tag" --repo "$repo" --dir "$tmp" --pattern SHA512SUMS >/dev/null 2>&1 || true
    if command -v sha256sum >/dev/null 2>&1; then
        got=$(sha256sum "$tmp/$file")
    else
        got=$(shasum -a 256 "$tmp/$file")
    fi
    got=${got%% *}
    [ "$got" = "$want" ] ||
        fail "$file does not have the SHA-256 sum that SHA256SUMS gives it; nothing was installed"

    if [ -f "$tmp/SHA512SUMS" ]; then
        want512=$(awk -v file="$file" '$2 == file { print $1 }' "$tmp/SHA512SUMS")
        [ -n "$want512" ] || fail "SHA512SUMS of the release $tag does not list $file; nothing was installed"
        if command -v sha512sum >/dev/null 2>&1; then
            got512=$(sha512sum "$tmp/$file")
        else
            got512=$(shasum -a 512 "$tmp/$file")
        fi
        got512=${got512%% *}
        [ "$got512" = "$want512" ] ||
            fail "$file does not have the SHA-512 sum that SHA512SUMS gives it; nothing was installed"
    fi

    if [ "$skip_attestation" = "1" ]; then
        echo "warning: MYLLRA_SKIP_ATTESTATION=1, so $file is installed on its checksums alone, without the build provenance check" >&2
    else
        gh attestation verify --help >/dev/null 2>&1 ||
            fail "this gh cannot check build attestations (\"gh attestation verify\" came in gh 2.49); upgrade gh, or set MYLLRA_SKIP_ATTESTATION=1 to install on the checksums alone; nothing was installed"
        attest_err=$(gh attestation verify "$tmp/$file" --repo "$repo" 2>&1) ||
            fail "build provenance attestation failed for $file ($attest_err; releases before v0.9.0 have none: set MYLLRA_SKIP_ATTESTATION=1 to install one on its checksums alone); nothing was installed"
    fi

    if [ "$(uname -s)" = "Darwin" ] && command -v codesign >/dev/null 2>&1; then
        if file "$tmp/$file" 2>/dev/null | grep -q "Mach-O"; then
            codesign --verify --strict "$tmp/$file" >/dev/null 2>&1 ||
                fail "$file failed macOS code signature verification; nothing was installed"
        fi
    fi

    # Test the new binary on the destination filesystem before replacing a working install.
    mkdir -p "$dir"
    [ ! -d "$dir/myllra" ] && [ ! -d "$dir/myller" ] ||
        fail "myllra or myller is a directory in $dir. Nothing was installed."
    stage=$(mktemp -d "$dir/.myllra.XXXXXXXX")
    cp "$tmp/$file" "$stage/myllra"
    chmod 0755 "$stage/myllra"
    said=$("$stage/myllra" --version </dev/null) ||
        fail "$file does not run on this machine. Nothing was installed."
    ln -s myllra "$stage/myller"
    mv -f "$stage/myllra" "$dir/myllra"
    mv -f "$stage/myller" "$dir/myller"

    echo "Installed $said at $dir/myllra, from the release $tag."

    # The shell runs the first myllra on PATH, and that may be another one.
    first=$(command -v myllra 2>/dev/null || true)
    if [ -z "$first" ]; then
        echo
        echo "$dir is not on your PATH, so your shell does not find myllra yet. Add this line to"
        echo "~/.zshrc or ~/.bashrc and open a new shell:"
        echo "  export PATH=\"$dir:\$PATH\""
    elif [ "$(resolved "$first")" != "$(resolved "$dir/myllra")" ]; then
        echo
        echo "Your shell finds another myllra first: $first"
        echo "Delete that one, or put $dir"
        echo "before its folder on your PATH."
    fi

    config=${MYLLRA_CONFIG:-${MYLLER_CONFIG:-${XDG_CONFIG_HOME:-$HOME/.config}/myllra/config.toml}}
    legacy_config=${XDG_CONFIG_HOME:-$HOME/.config}/myller/config.toml
    if [ ! -e "$config" ] && [ ! -e "$legacy_config" ]; then
        echo
        echo "To sign in, copy your key from 1Password and pipe it to myllra login. On a Mac:"
        echo "  pbpaste | myllra login --url $team_url"
    fi
}

main
