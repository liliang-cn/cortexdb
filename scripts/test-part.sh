#!/usr/bin/env bash
# Runs one part of the Go test suite under the race detector, so CI can run the
# parts side by side.
#
#   scripts/test-part.sh graph
#   scripts/test-part.sh cortexdb-2 coverage.txt    # a quarter of pkg/cortexdb
#
# Parts: cortexdb-1 to cortexdb-4, graph, core, rest. "rest" is every package
# the others do not name, so a new package is tested without being listed here.
#
# The tests of one package run one after another, on one processor, so a large
# package is built once and its tests are dealt out to several processes
# (TEST_PROCS, 4 unless set).
set -euo pipefail
cd "$(dirname "$0")/.."
part=${1:?usage: test-part.sh PART [COVERAGE_FILE]}
cover=${2:-}
procs=${TEST_PROCS:-4}
jobs=4 # cortexdb-1 to cortexdb-4
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# deal PACKAGE JOBS JOB: runs job JOB (from 0) of JOBS of the package's tests.
deal() {
  local pkg=$1 of=$(($2 * procs)) job=$3 name=${1##*/} listed p names failed=0
  local pids=() slots=()
  go test -c -race -cover -covermode=atomic -o "$work/$name.test" "$pkg"
  listed=$(cd "$pkg" && GOCOVERDIR=$work "$work/$name.test" -test.list '.*')
  for ((p = 0; p < procs; p++)); do
    # Every nth name in order: neighbours in a file tend to cost alike.
    names=$(grep -E '^(Test|Example|Fuzz)' <<<"$listed" | sort |
      awk -v n="$of" -v i=$((job * procs + p)) 'NR % n == i' | paste -sd '|' -)
    [ -n "$names" ] || continue
    (cd "$pkg" && exec "$work/$name.test" -test.run "^(${names})\$" -test.timeout 30m \
      -test.coverprofile "$work/$name.$p.cover") >"$work/$name.$p.log" 2>&1 &
    pids+=($!)
    slots+=($p)
  done
  [ ${#pids[@]} -gt 0 ] || { echo "no tests for $pkg in $part" >&2; return 1; }
  for ((idx = 0; idx < ${#pids[@]}; idx++)); do
    p=${slots[idx]}
    if wait "${pids[idx]}"; then
      echo "ok   $pkg $((p + 1))/$procs"
    else
      failed=1
      echo "FAIL $pkg $((p + 1))/$procs"
      cat "$work/$name.$p.log"
    fi
  done
  return $failed
}

case "$part" in
  cortexdb-[1-4]) deal ./pkg/cortexdb "$jobs" $((${part#cortexdb-} - 1)) ;;
  graph)
    deal ./pkg/graph 1 0
    go test -race -covermode=atomic -coverprofile="$work/cypher.cover" ./pkg/graph/cypher/...
    ;;
  core)
    deal ./pkg/core 1 0
    deal ./pkg/index 1 0
    ;;
  rest)
    packages=$(go list ./... | grep -vE '/pkg/(cortexdb|core|index|graph(/.*)?)$')
    # shellcheck disable=SC2086
    go test -race -timeout 30m -covermode=atomic -coverprofile="$work/rest.cover" $packages
    ;;
  *) echo "unknown part: $part" >&2; exit 2 ;;
esac

# One profile: every process reports every block, so the counts are added up.
if [ -n "$cover" ]; then
  awk '/^mode:/ { next }
    { key = $1 " " $2; if (!(key in n)) order[++k] = key; n[key] += $3 }
    END { print "mode: atomic"; for (i = 1; i <= k; i++) print order[i], n[order[i]] }' \
    "$work"/*.cover >"$cover"
fi
