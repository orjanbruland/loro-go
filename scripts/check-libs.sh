#!/usr/bin/env bash
# Checks that Go accepts every prebuilt library in libs/.
#
# `go build` inspects the library it links through cgo and refuses to build
# when it holds LLVM bitcode or the other leftovers scripts/strip-lib.sh
# removes. It only looks at the library of the platform it builds for, so this
# script asks for each platform in turn. Go inspects the library before it
# runs the C compiler, so `go build -n` is enough and no cross compiler is
# needed.
set -euo pipefail
cd "$(dirname "$0")/.."

# The inspection arrived in Go 1.26.11 and 1.27.4, an older Go accepts
# anything. Set GOTOOLCHAIN to check with another release.
export GOTOOLCHAIN="${GOTOOLCHAIN:-go1.27.4+auto}"

STATUS=0
for PLATFORM in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64; do
	if OUTPUT="$(GOOS="${PLATFORM%/*}" GOARCH="${PLATFORM#*/}" CGO_ENABLED=1 CC=false go build -n . 2>&1)"; then
		echo "▸ $PLATFORM ok"
	else
		echo "▸ $PLATFORM rejected"
		echo "$OUTPUT" | grep -F '#cgo LDFLAGS' || echo "$OUTPUT" | tail -n 5
		STATUS=1
	fi
done
exit $STATUS
