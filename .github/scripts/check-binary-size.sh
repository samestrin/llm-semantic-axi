#!/usr/bin/env bash
# Fail when the default llm-semantic binary grew by more than 1%.
#
#   .github/scripts/check-binary-size.sh <base-commit>
#
# Builds ./cmd/llm-semantic for linux/amd64 from <base-commit> and from the
# current checkout and compares the two. The limit is relative on purpose: the
# binary is large by design (see .github/workflows/test.yml), and what must not
# happen is the default build paying for something it does not use.
set -euo pipefail

die() {
    echo "::error::check-binary-size.sh: $*"
    exit 1
}

[ -n "${1:-}" ] || die "usage: check-binary-size.sh <base-commit>"
base_commit="$(git rev-parse --verify --quiet "$1^{commit}")" \
    || die "base commit $1 is not in this checkout (too shallow a fetch?)"
cd "$(git rev-parse --show-toplevel)"

work="$(mktemp -d)"
trap 'git worktree remove --force "$work/base" 2>/dev/null || true; rm -rf "$work"' EXIT
git worktree add --quiet --detach "$work/base" "$base_commit"

# The release flags, minus everything that differs between two directories or
# two commits without the code differing: paths, the VCS stamp, the version.
build() { # <source dir> <output>
    (cd "$1" && GOOS=linux GOARCH=amd64 CGO_ENABLED=0 \
        go build -trimpath -buildvcs=false -ldflags "-s -w" -o "$2" ./cmd/llm-semantic) \
        && [ -s "$2" ]
}
build "$work/base" "$work/base-bin" || die "the base commit $base_commit did not build, so there is nothing to compare with"
build "$PWD" "$work/head-bin" || die "this checkout did not build"

base=$(($(wc -c <"$work/base-bin")))
head=$(($(wc -c <"$work/head-bin")))
echo "base ($base_commit): $base bytes"
echo "head: $head bytes"
echo "growth: $(awk -v b="$base" -v h="$head" 'BEGIN { printf "%+.2f%%", (h - b) * 100 / b }') (limit +1%)"

if [ $((head * 100)) -gt $((base * 101)) ]; then
    die "the default llm-semantic binary grew from $base to $head bytes, more than 1%. Put an optional feature behind a build tag."
fi
