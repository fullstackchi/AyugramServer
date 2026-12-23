#!/bin/sh
# Builds bin/linux-check-<processor>.tar.gz: all tests as finished programs, for
# a small server without a compiler. It takes the programs that are in bin/.
# Another folder than bin can be named.
# See tools/linux-check.sh for what happens there.
set -eu
cd "$(dirname "$0")/.."
from=${1:-bin}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
for arch in amd64 arm64; do
	export CGO_ENABLED=0 GOOS=linux GOARCH=$arch
	go vet ./...
	to=$work/$arch/linux-check
	mkdir -p "$to/tests/docs"
	cp tools/linux-check.sh "$to/"
	cp "$from/ayugram-server-linux-$arch" "$to/ayugram-server"
	cp -r docs/protocol-fixtures "$to/tests/docs/"
	for package in $(go list -f '{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}' ./...); do
		folder=${package#*/}
		mkdir -p "$to/tests/$folder"
		go test -c -trimpath -buildvcs=false -ldflags="-s -w" -o "$to/tests/$folder/run.test" "./$folder"
	done
	tar -C "$work/$arch" --owner=0 --group=0 --mode=755 -czf "$from/linux-check-$arch.tar.gz" linux-check
done
