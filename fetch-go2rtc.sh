#!/bin/sh
# Downloads the pinned go2rtc release that gets embedded into the judasz binary.
# Usage: fetch-go2rtc.sh [amd64|arm64]. Default: this machine's kind.
set -eu
version=1.11.0
arch="${1:-$(uname -m)}"
case "$arch" in
amd64 | x86_64) arch=amd64 sha256=1929e3f41bbb9dae76e0180a25271f019c66e291aef316e225fd044fbb51686c ;;
arm64 | aarch64) arch=arm64 sha256=876cb62cd9140e8bb21db02b4539d44aed5b565bc24996cb94f8b9e87ea035f0 ;;
*) echo "no go2rtc build pinned for $arch" >&2; exit 1 ;;
esac
out="$(dirname "$0")/go2rtc.bin"

if ! echo "$sha256  $out" | sha256sum -c --status 2>/dev/null; then
	curl -fL -o "$out.tmp" "https://github.com/AlexxIT/go2rtc/releases/download/v$version/go2rtc_linux_$arch"
	echo "$sha256  $out.tmp" | sha256sum -c --status || { echo "go2rtc checksum mismatch" >&2; rm -f "$out.tmp"; exit 1; }
	mv "$out.tmp" "$out"
fi
echo "go2rtc $version $arch ok"
