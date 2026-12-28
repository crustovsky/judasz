#!/bin/sh
# Downloads the pinned go2rtc release that gets embedded into the judasz binary.
set -eu
version=1.11.0
sha256=1929e3f41bbb9dae76e0180a25271f019c66e291aef316e225fd044fbb51686c
out="$(dirname "$0")/go2rtc.bin"

if ! echo "$sha256  $out" | sha256sum -c --status 2>/dev/null; then
	curl -fL -o "$out.tmp" "https://github.com/AlexxIT/go2rtc/releases/download/v$version/go2rtc_linux_amd64"
	echo "$sha256  $out.tmp" | sha256sum -c --status || { echo "go2rtc checksum mismatch" >&2; rm -f "$out.tmp"; exit 1; }
	mv "$out.tmp" "$out"
fi
echo "go2rtc $version ok"
