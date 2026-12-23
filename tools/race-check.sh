#!/bin/sh
# Runs all tests with the race detector on Linux. This compiles everything, so
# it is for a computer with Docker and enough memory, not for a small server.
set -eu
cd "$(dirname "$0")/.."
exec docker run --rm --user 1000:1000 -e HOME=/tmp/home -e GOFLAGS="-mod=readonly -buildvcs=false" \
	-e AYUGRAM_TEST_SMALL_DISK=/small --tmpfs /small:size=48m,mode=1777 \
	-v "$PWD:/src:ro" -w /src golang:1.27 go test -race -timeout 40m ./...
