#!/usr/bin/env bash
# Builds the Rust integration tests (tests/*.rs) once, so tools/oracle/run.sh can run them against
# another myllra binary, and lists them in target/oracle/manifest.tsv: one line per test file,
# its name, a tab, and the absolute path of its test binary.
#
#   tools/oracle/build.sh
#
# Needs cargo and jq. Run it again after the tests or the Rust code change.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)
cd "$root"

command -v jq > /dev/null || {
    echo "build.sh: jq is not installed; it reads cargo's JSON output" >&2
    exit 1
}

out="$root/target/oracle"
mkdir -p "$out"
# Written beside the manifest and then moved over it, so a run that reads it meanwhile sees the
# old list or the new one, never half of one.
next=$(mktemp "$out/manifest.tsv.XXXXXX")
trap 'rm -f "$next"' EXIT

# Only the integration tests: the unit tests inside src/ check the Rust code, not the binary.
# The diagnostics are rendered to standard error; standard output is cargo's JSON.
cargo test --no-run --locked --test '*' --message-format=json-render-diagnostics |
    jq -r 'select(.reason == "compiler-artifact" and .profile.test
                  and (.target.kind | index("test")) and .executable != null)
           | [.target.name, .executable] | @tsv' |
    sort > "$next"

if [ ! -s "$next" ]; then
    echo "build.sh: cargo built no test binaries" >&2
    exit 1
fi
mv "$next" "$out/manifest.tsv"
trap - EXIT
echo "build.sh: $(wc -l < "$out/manifest.tsv" | tr -d ' ') test files in $out/manifest.tsv" >&2
