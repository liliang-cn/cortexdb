#!/usr/bin/env bash
# Runs one part of the Go test suite, so CI can run the parts side by side.
#
#   scripts/test-part.sh graph -race
#   scripts/test-part.sh cortexdb-2 -race     # a quarter of pkg/cortexdb
#
# Parts: cortexdb-1 to cortexdb-4, graph, core, rest. "rest" is every package
# the others do not name, so a new package is tested without being listed here.
set -euo pipefail
part=${1:?usage: test-part.sh PART [go test flags]}
shift
shards=4

case "$part" in
  cortexdb-[1-4])
    index=$((${part#cortexdb-} - 1))
    listed=$(go test -list '.*' ./pkg/cortexdb)
    # Every fourth name in order: neighbours in a file tend to cost alike.
    names=$(grep -E '^(Test|Example|Fuzz)' <<<"$listed" | sort |
      awk -v n="$shards" -v i="$index" 'NR % n == i' | paste -sd '|' -)
    [ -n "$names" ] || { echo "no tests in $part" >&2; exit 1; }
    exec go test "$@" -run "^(${names})\$" ./pkg/cortexdb
    ;;
  graph) exec go test "$@" ./pkg/graph/... ;;
  core) exec go test "$@" ./pkg/core ./pkg/index ;;
  rest)
    packages=$(go list ./... | grep -vE '/pkg/(cortexdb|core|index|graph(/.*)?)$')
    # shellcheck disable=SC2086
    exec go test "$@" $packages
    ;;
  *) echo "unknown part: $part" >&2; exit 2 ;;
esac
