#!/bin/sh
# Installs myllra, the command line of Myllra's small core, from a release of srcfl/myllra. It picks
# the file for this machine, checks its SHA-256 sum and puts it at ~/.local/bin/myllra, with
# ~/.local/bin/myller as a link to it, so scripts and services from before the rename (Myllra was
# called Myller until v0.4.0) run the new one. It changes nothing else. The repository is private, so the files come through gh, GitHub's command line,
# signed in as someone who may read it:
#
#   gh api repos/srcfl/myllra/contents/install.sh -H "Accept: application/vnd.github.raw" | sh
#
# MYLLRA_VERSION picks a release, such as 0.1.0; without it, the newest. MYLLRA_INSTALL_DIR picks
# another folder. Each MYLLRA_ variable is also read under its old name, MYLLER_, which is what
# `myller update` from before the rename sets. README.md, "Install", gives the same steps by hand, and tests/install_script.rs
# tests this file.
set -eu

repo=srcfl/myllra
# Releases are tagged v<version>, such as v0.1.0.
prefix=v
team_url=https://myller.launch.sourceful.dev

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
    require_attestation=${MYLLRA_REQUIRE_ATTESTATION:-${MYLLER_REQUIRE_ATTESTATION:-0}}

    if [ "$require_attestation" = "1" ] && [ "$skip_attestation" = "1" ]; then
        fail "choose either MYLLRA_REQUIRE_ATTESTATION=1 or MYLLRA_SKIP_ATTESTATION=1"
    fi

    command -v gh >/dev/null 2>&1 ||
        fail "this needs gh, GitHub's command line (https://cli.github.com), signed in with \"gh auth login\" as someone who may read $repo"

    # The file names end in the Rust target, as .github/workflows/release.yml builds them.
    case $(uname -s) in
        Darwin) os=apple-darwin ;;
        Linux) os=unknown-linux-musl ;;
        *) fail "there is no myllra for $(uname -s); build it from a checkout with \"cargo install --path . --locked\"" ;;
    esac
    case $(uname -m) in
        arm64 | aarch64) arch=aarch64 ;;
        x86_64 | amd64) arch=x86_64 ;;
        *) fail "there is no myllra for $(uname -m); build it from a checkout with \"cargo install --path . --locked\"" ;;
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

    if [ "$skip_attestation" != "1" ]; then
        if gh attestation verify --help >/dev/null 2>&1; then
            if ! attest_err=$(gh attestation verify "$tmp/$file" --repo "$repo" 2>&1); then
                if [ "$require_attestation" != "1" ] &&
                    printf '%s' "$attest_err" | grep -qiE 'no attestations|feature not available|http 403|http 404|not found'; then
                    echo "warning: no GitHub build attestation available for $repo; relying on SHA-256 + SHA-512 checksums" >&2
                else
                    fail "build provenance attestation failed for $file ($attest_err; set MYLLRA_SKIP_ATTESTATION=1 to override); nothing was installed"
                fi
            fi
        elif [ "$require_attestation" = "1" ]; then
            fail "gh does not support 'attestation verify'; update gh to verify build provenance"
        else
            echo "warning: gh does not support 'attestation verify'; skipping build provenance check" >&2
        fi
    fi

    if [ "$(uname -s)" = "Darwin" ] && command -v codesign >/dev/null 2>&1; then
        if file "$tmp/$file" 2>/dev/null | grep -q "Mach-O"; then
            codesign --verify --strict "$tmp/$file" >/dev/null 2>&1 ||
                fail "$file failed macOS code signature verification; nothing was installed"
        fi
    fi

    # Check the staged binary before it replaces the previous install. Stage on the same
    # filesystem so the rename is atomic, in a directory unique to this installer.
    mkdir -p "$dir"
    stage=$(mktemp -d "$dir/.myllra-install.XXXXXX")
    cp "$tmp/$file" "$stage/myllra"
    chmod 0755 "$stage/myllra"
    said=$("$stage/myllra" --version </dev/null) ||
        fail "$file does not run on this machine; nothing was installed"
    case "$said" in
        "myllra $version" | "myller $version") ;;
        *) fail "$file does not report version $version; nothing was installed" ;;
    esac

    # Keep the old command name as a link for hooks, services and scripts.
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
        echo "Delete that one (\"cargo uninstall myllra\" if cargo put it there), or put $dir"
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
