#!/bin/sh
# Builds the release archives for this machine's architecture into dist/.
# Usage: .github/package.sh VERSION ARCH
set -eu
version=$1
arch=$2
cd "$(dirname "$0")/.."
[ "$(go env GOARCH)" = "$arch" ] || { echo "this machine does not build $arch" >&2; exit 1; }

package() { # NAME [GO BUILD ARGUMENTS]
	name=$1
	shift
	mkdir -p "dist/$name"
	go build -trimpath -ldflags "-s -w -X main.version=$version" "$@" -o "dist/$name/wincontrol" .
	[ "$("dist/$name/wincontrol" version)" = "wincontrol $version" ]
	cp -r README.md docs "dist/$name/"
	cp fonts/OFL.txt "dist/$name/font-license.txt"
	tar -C dist --owner=0 --group=0 -czf "dist/$name.tar.gz" "$name"
}

# With FreeRDP, for Windows and Linux desktops.
CGO_ENABLED=1 package "wincontrol_${version}_linux_$arch"
# Static and without FreeRDP, for Linux desktops only.
CGO_ENABLED=0 package "wincontrol_${version}_linux_${arch}_nofreerdp" -tags nofreerdp
