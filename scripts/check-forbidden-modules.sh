#!/usr/bin/env bash
# Fails when a forbidden module enters this repository: listed in any go.mod (the root
# module and any nested module), anywhere in one of those modules' graphs (test-only
# dependencies included), or linked into the built zentoris binary.
#
# This module stays free of any schema diff engine and of the pgx v4 driver: it reaches
# PostgreSQL only through pgx v5, and every schema hash it computes is its own.
#
# Run from the repository root: scripts/check-forbidden-modules.sh
set -euo pipefail

forbidden=(
  github.com/stripe/pg-schema-diff
  github.com/jackc/pgx/v4
)

failed=0

# check NAME TEXT: report every line of TEXT that names a forbidden module path (the path
# itself or a package below it), as a whole whitespace-separated field. A grep that
# fails (exit status above 1) stops the script.
check() {
  local name=$1 text=$2 module hits rc
  for module in "${forbidden[@]}"; do
    rc=0
    hits=$(printf '%s\n' "$text" | grep -E "(^|[[:space:]])${module//./\\.}(/[^[:space:]]*)?([[:space:]]|$)") || rc=$?
    if [ "$rc" -gt 1 ]; then
      echo "FAIL: searching $name failed (grep exit $rc)"
      exit 1
    fi
    if [ -n "$hits" ]; then
      echo "FAIL: $name lists $module:"
      printf '%s\n' "$hits" | sed 's/^/    /'
      failed=1
    fi
  done
}

# Every input is captured before it is searched, so a missing go.mod, a failed build or
# an unreadable binary stops the script instead of passing as "nothing found".
[ -f go.mod ] || { echo "FAIL: run from the repository root (no go.mod here)"; exit 1; }
mods=$(find . -name go.mod -not -path './.git/*' -not -path '*/vendor/*' | LC_ALL=C sort)
[ -n "$mods" ] || { echo "FAIL: found no go.mod"; exit 1; }

while IFS= read -r mod; do
  dir=$(dirname "$mod")
  gomod=$(cat "$mod")
  [ -n "$gomod" ] || { echo "FAIL: $mod is empty"; exit 1; }
  graph=$(cd "$dir" && go list -m all)
  [ -n "$graph" ] || { echo "FAIL: go list -m all printed nothing in $dir"; exit 1; }
  check "$mod" "$gomod"
  check "the module graph of $dir (go list -m all)" "$graph"
done <<<"$mods"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
go build -o "$tmp/zentoris" ./cmd/zentoris
binary=$(go version -m "$tmp/zentoris")
printf '%s\n' "$binary" | grep -q -E $'^[[:space:]]+path[[:space:]]+github.com/zentoris-labs/ztr-cli/cmd/zentoris$' ||
  { echo "FAIL: go version -m did not describe the zentoris binary"; exit 1; }
check "the zentoris binary (go version -m)" "$binary"

if [ "$failed" -ne 0 ]; then
  exit 1
fi
echo "ok: $(printf '%s\n' "$mods" | wc -l | tr -d ' ') go.mod file(s), their module graphs and the zentoris binary list none of: ${forbidden[*]}"
