#!/bin/sh
# Fills .laze with the release of laze that this repository builds and tests against. laze.version names
# it: a tag, and the SHA-256 of its SHA256SUMS. .laze then holds the kit, which has the specification and
# the conformance suites, and the tool for this machine, as bin/laze.
#
# With a directory it takes the files of a release from there, such as target/dist of a laze checkout
# after tools/dist.sh.
set -eu
cd "$(dirname "$0")/.."
files="laze-kit.tar.gz laze-$(uname -s)-$(uname -m).tar.gz"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
for file in SHA256SUMS $files; do
	if [ $# -gt 0 ]; then
		cp "$1/$file" "$tmp"
	else
		read -r tag sum <laze.version
		curl -fsSL -o "$tmp/$file" "https://github.com/lazebuild/laze/releases/download/$tag/$file"
	fi
done
[ $# -gt 0 ] || echo "$sum  $tmp/SHA256SUMS" | shasum -a 256 -c - >/dev/null
rm -rf .laze
mkdir .laze
for file in $files; do
	grep " $file\$" "$tmp/SHA256SUMS" >"$tmp/sum"
	(cd "$tmp" && shasum -a 256 -c sum >/dev/null)
	tar -xzf "$tmp/$file" -C .laze
done
