#!/bin/sh
# Builds the static Linux binary of a release, for the machine it runs on. From barec's source, with Go and bash:
#
#   sh .github/scripts/release_build.sh
#
# barec is built without cgo, so the binary needs no library of the system it runs on. Writes to dist/:
#   barec-linux-ARCH.tar.gz           the binary, and the licenses of everything compiled into it
set -eu

name="barec-linux-$(uname -m)"
work="$(mktemp -d)"
out="$work/$name"
mkdir -p dist "$out/licenses"

CGO_ENABLED=0 go build -trimpath -ldflags '-s -w' -o "$out/barec" ./cmd/barec
# The tests run the binary that is released, not one they build.
BAREC_BIN="$out/barec" go test -count=1 ./cmd/barec

# What is compiled in: Go's own runtime and library, and the modules the program imports (not those of its tests).
cp "$(go env GOROOT)/LICENSE" "$out/licenses/go.LICENSE"
go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/barec \
    | sort -u > "$work/modules"
cat "$work/modules"
for need in github.com/yuin/goldmark github.com/ergochat/readline golang.org/x/sys; do
    grep -q "^$need " "$work/modules" || { echo "error: $need is not among the modules" >&2; exit 1; }
done
while read -r module version dir; do
    to="$out/licenses/$(echo "$module" | tr / _)"
    mkdir "$to"
    echo "$module $version" > "$to/MODULE"
    find "$dir" -maxdepth 1 -type f \( -iname 'COPYING*' -o -iname 'LICEN[CS]E*' -o -iname 'COPYRIGHT*' \
        -o -iname 'NOTICE*' -o -iname 'PATENTS*' \) -exec cp {} "$to/" \;
    [ "$(find "$to" -type f | wc -l)" -gt 1 ] || { echo "error: no license found for $module" >&2; exit 1; }
done < "$work/modules"
chmod -R u+w "$out/licenses"      # the module cache is read-only, and so are copies of it

cp LICENSE THIRD_PARTY_NOTICES.md "$out/"
cat > "$out/README" <<END
barec $("$out/barec" --version | sed 's/^barec //'), a static binary for Linux ($(uname -m)).
Copy barec to a folder on your PATH; it needs bash.

barec's own code is under the MIT license (LICENSE). This binary also contains Go's runtime and the libraries in
licenses/, each under its own permissive license. The source: https://github.com/alexradunet/barec-ai-harness at the tag
of this version, with the script that built it.
END
tar -czf "dist/$name.tar.gz" -C "$work" "$name"
rm -rf "$work"
ls -l dist
