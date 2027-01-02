#!/bin/sh
# Builds the agent for every system into dist/. Usage: scripts/build.sh VERSION
set -eu

version=$1
cd "$(dirname "$0")/.."
rm -rf dist
mkdir -p dist

for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do
	os=${target%/*}
	arch=${target#*/}
	file=agent-$os-$arch
	[ "$os" = windows ] && file=$file.exe
	CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -C src -trimpath \
		-ldflags "-s -w -X main.version=$version" -o "../dist/$file" ./cmd/agent
done
cd dist
sha256sum agent-* >checksums.txt
