#!/bin/sh
# Build barec from source and install it. It needs Go, to build it, and bash, which runs the model's commands.
#
#   curl -LsSf https://raw.githubusercontent.com/alexradunet/barec-ai-harness/main/install.sh | sh
#   sh install.sh                      # from a checkout: builds that checkout
#
# PREFIX (default ~/.local) is where it goes: the binary is $PREFIX/bin/barec. BAREC_REPO and BAREC_REF pick
# the repository and the branch or tag to download when this is not run from a checkout. GO names the go command
# (default: go). Run it again to upgrade.
#
# Everything is in main, called on the last line, so a download cut short runs nothing.
set -eu

main() {

prefix="${PREFIX:-$HOME/.local}"
repo="${BAREC_REPO:-https://github.com/alexradunet/barec-ai-harness}"
ref="${BAREC_REF:-main}"
go_cmd="${GO:-go}"
caller_path="$PATH"     # the PATH of the shell that ran this, which is where `barec` is typed next

fail() {
    echo "error: $1" >&2
    exit 1
}

# What to install for the missing piece, on the systems where we know the package names.
hint() {
    if [ "$(uname -s)" = Darwin ]; then
        echo "  brew install go"
    elif command -v apt-get >/dev/null 2>&1; then
        echo "  sudo apt-get install golang-go bash git"
    elif command -v dnf >/dev/null 2>&1; then
        echo "  sudo dnf install golang bash git"
    elif command -v zypper >/dev/null 2>&1; then
        echo "  sudo zypper install go bash git"
    elif command -v pacman >/dev/null 2>&1; then
        echo "  sudo pacman -S go bash git"
    elif command -v apk >/dev/null 2>&1; then
        echo "  apk add go bash git   # as root"
    elif command -v pkg >/dev/null 2>&1; then
        echo "  sudo pkg install go bash git"
    fi
    echo "  or the newest Go from https://go.dev/dl/"
}

command -v "$go_cmd" >/dev/null 2>&1 || { hint >&2; fail "Go ($go_cmd) was not found"; }
command -v bash >/dev/null 2>&1 || { hint >&2; fail "bash was not found; barec runs the model's commands with it"; }

# The source: this checkout when the script is a file in one, otherwise a fresh download. Under `curl ... | sh`
# $0 is the shell, and the folder it is run in is not barec's source.
here=""
if [ -f "$0" ] && [ "$(basename "$0")" = install.sh ]; then
    here="$(cd "$(dirname "$0")" && pwd)"
fi
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
if [ -n "$here" ] && [ -f "$here/go.mod" ] && [ -d "$here/cmd/barec" ]; then
    src="$here"
else
    echo "Downloading barec ($repo, $ref)..."
    if command -v git >/dev/null 2>&1; then
        git clone --quiet --depth 1 --branch "$ref" "$repo" "$work/barec" || fail "could not download $repo"
    elif command -v curl >/dev/null 2>&1; then
        mkdir "$work/barec"
        # GitHub's archive of a branch or a tag
        curl -fLsS "$repo/archive/$ref.tar.gz" | tar -xz -C "$work/barec" --strip-components 1 \
            || fail "could not download $repo"
    else
        fail "neither git nor curl is available to download barec"
    fi
    src="$work/barec"
fi

# go.mod names the oldest Go that builds barec. A Go older than that downloads a newer one itself, unless it is too
# old to know how (before 1.21) or was told not to: say which is needed instead of showing a compiler's error.
echo "Building..."
if ! (cd "$src" && CGO_ENABLED=0 "$go_cmd" build -trimpath -o "$work/barec.bin" ./cmd/barec); then
    need="$(sed -n 's/^go //p' "$src/go.mod")"
    have="$("$go_cmd" version 2>/dev/null || echo unknown)"
    echo "The build failed. barec needs Go $need or newer; this is $have." >&2
    hint >&2
    fail "could not build barec"
fi

# Copied beside the old binary, then renamed over it: cp onto a barec that is running fails (ETXTBSY), and a rename
# is atomic, so a barec started meanwhile gets the old binary or the new one, never half of one.
bin_dir="$prefix/bin"
mkdir -p "$bin_dir"
cp "$work/barec.bin" "$bin_dir/.barec.new"
chmod 755 "$bin_dir/.barec.new"
mv -f "$bin_dir/.barec.new" "$bin_dir/barec"

echo
echo "barec $("$bin_dir/barec" --version | sed 's/^barec //') is installed in $bin_dir. Next:"
case ":$caller_path:" in
    *":$bin_dir:"*) ;;
    *) echo "  export PATH=\"$bin_dir:\$PATH\"   # $bin_dir is not on PATH; add this to your shell's startup file" ;;
esac
echo "  cd your/project"
echo "  barec --api-base https://api.example.com/v1 --api-key-env EXAMPLE_API_KEY --model MODEL   # your server's own"
}

main "$@"
