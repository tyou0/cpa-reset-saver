#!/bin/sh
# Builds the zip for every platform plus checksums.txt into dist/, the layout the
# CLIProxyAPI plugin store installs from. Needs macOS and zig (pip install ziglang).
set -eu
version=${1:?usage: package.sh VERSION}
cd "$(dirname "$0")/.."
rm -rf dist
mkdir dist

package() { # os arch extension c-compiler
	name=reset-saver_${version}_$1_$2
	CGO_ENABLED=1 GOOS=$1 GOARCH=$2 CC=$4 go build -trimpath -buildvcs=false -buildmode=c-shared \
		-ldflags "-s -w -X main.version=$version" -o "dist/$name/reset-saver.$3" .
	(cd "dist/$name" && zip -q "../$name.zip" "reset-saver.$3")
	rm -r "dist/$name"
	rm -f ./-.o # an empty file zig leaves behind
}

export MACOSX_DEPLOYMENT_TARGET=13.0
package darwin arm64 dylib "clang -arch arm64"
package darwin amd64 dylib "clang -arch x86_64"
# glibc 2.28 covers Debian 10, Ubuntu 20.04, RHEL 8 and the official container image.
package linux amd64 so "python3 -m ziglang cc -target x86_64-linux-gnu.2.28"
package linux arm64 so "python3 -m ziglang cc -target aarch64-linux-gnu.2.28"
package windows amd64 dll "python3 -m ziglang cc -target x86_64-windows-gnu"
package windows arm64 dll "python3 -m ziglang cc -target aarch64-windows-gnu"

cd dist && shasum -a 256 *.zip | tee checksums.txt
