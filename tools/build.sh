#!/bin/sh
# Builds the static programs for all systems into bin/. The same source and the
# same version of Go give the same files, byte for byte.
set -eu
cd "$(dirname "$0")/.."
for target in linux/amd64 linux/arm64 windows/amd64; do
	os=${target%/*} arch=${target#*/} suffix=
	[ "$os" = windows ] && suffix=.exe
	CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -buildvcs=false -ldflags="-s -w" -o "bin/ayugram-server-$os-$arch$suffix" ./cmd/ayugram-server
done
