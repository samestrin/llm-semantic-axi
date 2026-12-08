#!/usr/bin/env bash
# Render the demo GIF: docs/demo/llm-semantic.tape through VHS.
#
# The point of this script is what it refuses to do. VHS falls back to a
# serif font, with no error, when JetBrains Mono is not installed, and a
# demo GIF was once shipped that way: nothing downstream can tell a
# successful render from a wrong-font one. So the font is checked, and the
# tools are checked, before anything is built or rendered.
set -euo pipefail

die() {
    echo "docs/demo/render.sh: error: $*" >&2
    exit 1
}

for tool in vhs ttyd ffmpeg fc-list grep go make; do
    command -v "$tool" >/dev/null 2>&1 \
        || die "$tool is not on PATH, and the demo render needs it"
done

# Capture the font list before matching: `fc-list | grep -q` breaks under
# `set -o pipefail` on a font-rich machine — grep -q exits at the first
# match, fc-list is SIGPIPE'd, and the pipeline reports the font missing.
# A failing fc-list is a tool failure, not a missing font, and is said so.
font_list="$(fc-list)" \
    || die "fc-list failed; cannot verify that JetBrains Mono is installed"
if ! grep -q "JetBrains Mono" <<<"$font_list"; then
    die "\"JetBrains Mono\" is not installed: fc-list does not list it. VHS would silently fall back to a serif font. Install the font and re-run."
fi

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo_root="$(cd "$script_dir/../.." && pwd)"
cd "$repo_root"

# The repo's normal build target: both binaries into ./build/.
make build

# The tape runs `llm-semantic` from PATH; put the binary just built first,
# ahead of any installed release, so the GIF shows this checkout.
export PATH="$repo_root/build:$PATH"

exec vhs docs/demo/llm-semantic.tape
