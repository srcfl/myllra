#!/usr/bin/env bash
# Runs the Rust integration tests against another myllra binary, such as the Go port. The tests
# start that binary as `myllra serve` and as the command line, so they check it from the outside.
#
#   MYLLRA_TEST_BIN=/abs/path/myllra tools/oracle/run.sh [--only a,b] [--filter <libtest filter>]
#                                                        [--timeout <seconds per file>]
#
# Build the tests first with tools/oracle/build.sh. Each test file runs with --test-threads 4,
# one file after the other, and a failure does not stop the run. TEST_DATABASE_URL defaults to
# postgres://myllra:myllra@127.0.0.1:55500/myllra_test.
#
# Standard output is a summary for machines: per file "FILE <name> passed=<n> failed=<n>", then
# "FAIL <file> <test name>" for each test that failed, and "TOTAL passed=<n> failed=<n>" last. A
# test binary that exits badly with no test marked failed adds "FAIL <file> (exit <status>)"; one
# that runs past --timeout (default 600 seconds) is stopped and adds "FAIL <file> (timeout)".
# Each file's output is in target/oracle/logs/<run-id>/<file>.log, and each server's output in
# target/oracle/server-logs/<database>.log; a failing test names its server's file. A file that
# was stopped leaves the test databases of its running tests behind. Exit status: 0 when
# everything passed, 1 when something failed, 2 for a mistake in how it was called.
set -euo pipefail

usage() {
    sed -n '5,6p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//' >&2
    exit 2
}

say() { echo "run.sh: $*" >&2; }

# The caller's folder, for a relative MYLLRA_TEST_BIN, before moving to the repository.
caller=$(pwd -P)
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)

only=""
filter=""
timeout=600
while [ $# -gt 0 ]; do
    case "$1" in
        --only) [ $# -ge 2 ] || usage; only=$2; shift 2 ;;
        --filter) [ $# -ge 2 ] || usage; filter=$2; shift 2 ;;
        --timeout) [ $# -ge 2 ] || usage; timeout=$2; shift 2 ;;
        -h | --help) usage ;;
        *) say "unknown argument $1"; usage ;;
    esac
done
case "$timeout" in
    '' | *[!0-9]*) say "--timeout is $timeout; give a whole number of seconds"; exit 2 ;;
esac

bin=${MYLLRA_TEST_BIN:-}
if [ -z "$bin" ]; then
    say "set MYLLRA_TEST_BIN to the myllra binary to test"
    usage
fi
case "$bin" in
    /*) ;;
    *) bin="$caller/$bin" ;;
esac
if [ ! -f "$bin" ] || [ ! -x "$bin" ]; then
    say "MYLLRA_TEST_BIN is $bin, which is not an executable file"
    exit 2
fi

cd "$root"
manifest="$root/target/oracle/manifest.tsv"
if [ ! -s "$manifest" ]; then
    say "no $manifest; run tools/oracle/build.sh first"
    exit 2
fi

# The files to run, in manifest order: all of them, or those --only names.
names=()
exes=()
while IFS=$'\t' read -r name exe; do
    [ -n "$name" ] || continue
    names+=("$name")
    exes+=("$exe")
done < "$manifest"
if [ -n "$only" ]; then
    picked_names=()
    picked_exes=()
    IFS=',' read -r -a wanted <<< "$only"
    for want in "${wanted[@]}"; do
        found=""
        for i in "${!names[@]}"; do
            if [ "${names[$i]}" = "$want" ]; then
                found=$i
                break
            fi
        done
        if [ -z "$found" ]; then
            say "--only names $want, which is not a test file in $manifest"
            exit 2
        fi
        picked_names+=("${names[$found]}")
        picked_exes+=("${exes[$found]}")
    done
    names=("${picked_names[@]}")
    exes=("${picked_exes[@]}")
fi
for exe in "${exes[@]}"; do
    if [ ! -x "$exe" ]; then
        say "$exe is gone; run tools/oracle/build.sh again"
        exit 2
    fi
done

mkdir -p "$root/target/oracle/logs"
# mktemp makes the folder or fails, so runs that start at the same second still get their own.
logs=$(mktemp -d "$root/target/oracle/logs/$(date -u +%Y%m%dT%H%M%SZ)-XXXXXX")
say "testing $bin; logs in $logs"

export MYLLRA_TEST_BIN="$bin"
export TEST_DATABASE_URL="${TEST_DATABASE_URL:-postgres://myllra:myllra@127.0.0.1:55500/myllra_test}"
# What cargo sets when it runs a test binary itself.
export CARGO_MANIFEST_DIR="$root"

args=(--test-threads 4)
if [ -n "$filter" ]; then
    args+=("$filter")
fi

# Each test binary runs as a job of its own, in its own process group, so a timeout stops the
# servers and commands it started as well. That group no longer gets the terminal's Ctrl-C, so
# the trap passes it on.
pid=""
watchdog=""
stop() {
    for group in "$pid" "$watchdog"; do
        [ -n "$group" ] && kill -TERM -- "-$group" 2> /dev/null || true
    done
    say "stopped; logs in $logs"
    exit 130
}
trap stop INT TERM
set -m
total_passed=0
total_failed=0
for i in "${!names[@]}"; do
    name=${names[$i]}
    log="$logs/$name.log"
    say "$name"
    "${exes[$i]}" "${args[@]}" > "$log" 2>&1 &
    pid=$!
    # Past the timeout: SIGTERM to the group, and SIGKILL to whatever is left 10 seconds later.
    marker="$logs/$name.timeout"
    (
        sleep "$timeout"
        : > "$marker"
        echo "run.sh: stopped after $timeout seconds" >> "$log"
        kill -TERM -- "-$pid" 2> /dev/null || exit 0
        sleep 10
        kill -KILL -- "-$pid" 2> /dev/null || true
    ) > /dev/null 2>&1 &
    watchdog=$!
    status=0
    wait "$pid" || status=$?
    timed_out=""
    if [ -e "$marker" ]; then
        timed_out=yes
        rm -f "$marker"
        # Let the watchdog finish, so nothing of this file's run outlives it.
        wait "$watchdog" 2> /dev/null || true
    else
        kill -TERM -- "-$watchdog" 2> /dev/null || kill -TERM "$watchdog" 2> /dev/null || true
        wait "$watchdog" 2> /dev/null || true
    fi
    watchdog=""

    passed=$(grep -cE '^test .+ \.\.\. ok$' "$log" || true)
    failures=$(sed -nE 's/^test (.+) \.\.\. FAILED$/\1/p' "$log")
    failed=0
    if [ -n "$failures" ]; then
        failed=$(printf '%s\n' "$failures" | wc -l | tr -d ' ')
    fi
    extra=""
    if [ -n "$timed_out" ]; then
        extra="(timeout)"
    elif [ "$status" -ne 0 ] && [ "$failed" -eq 0 ]; then
        extra="(exit $status)"
    fi
    if [ -n "$extra" ]; then
        failed=$((failed + 1))
    fi

    echo "FILE $name passed=$passed failed=$failed"
    if [ -n "$failures" ]; then
        printf '%s\n' "$failures" | while IFS= read -r test; do
            echo "FAIL $name $test"
        done
    fi
    if [ -n "$extra" ]; then
        echo "FAIL $name $extra"
    fi
    total_passed=$((total_passed + passed))
    total_failed=$((total_failed + failed))
done
set +m

echo "TOTAL passed=$total_passed failed=$total_failed"
[ "$total_failed" -eq 0 ]
