#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
#
# Checks install.sh's decisions without installing anything: which build a machine gets, which
# server and Home Assistant addresses it accepts, which token files it refuses, and that it
# refuses to run unstamped. Run with: task install:test
set -eu
cd "$(dirname "$0")"

fail=0
check() { # check NAME WANT GOT
	if [ "$2" != "$3" ]; then
		printf 'FAIL %s: want %s, got %s\n' "$1" "$2" "$3"
		fail=1
	fi
}

# shellcheck disable=SC2034 # read by install.sh, which then defines its functions without running
HOSPITIUM_INSTALL_SOURCED=1
# shellcheck source=deploy/install.sh
. ./install.sh

# uname -m -> release build
for pair in x86_64:amd64 amd64:amd64 aarch64:arm64 arm64:arm64 armv7l:armv7 armv8l:armv7 armv6l:armv6; do
	check "arch ${pair%%:*}" "${pair##*:}" "$(arch_label "${pair%%:*}")"
done
for machine in riscv64 i686 ""; do
	if arch_label "$machine" >/dev/null; then check "arch $machine" refused accepted; fi
done

# server addresses: https, or loopback http for development
for url in https://hospitium.example.com http://localhost:8080 http://127.0.0.1:8080 http://localhost; do
	server_ok "$url" || check "server $url" accepted refused
done
for url in http://hospitium.example.com http://localhost.evil.example https:// ftp://x ""; do
	if server_ok "$url"; then check "server $url" refused accepted; fi
done

# Home Assistant addresses (--access): its WebSocket API only
for url in ws://10.0.50.2:8123/api/websocket wss://ha.example/api/websocket; do
	ha_url_ok "$url" || check "ha url $url" accepted refused
done
for url in http://10.0.50.2:8123 ws:// "" https://ha.example; do
	if ha_url_ok "$url"; then check "ha url $url" refused accepted; fi
done

# The Home Assistant token file: refused when everyone may read it. (Needs a filesystem that
# keeps Unix modes; skipped where chmod can't take the read bit away, as on some Windows shells.)
tok=$(mktemp)
trap 'rm -f "$tok" "$tok.env"' EXIT
echo "abc.def" >"$tok"
chmod 600 "$tok"
if [ "$(stat -c %a "$tok")" = 600 ]; then
	for mode in 600 640 400 660; do
		chmod "$mode" "$tok"
		if world_readable "$tok"; then check "token mode $mode" accepted refused; fi
	done
	for mode in 644 604 666 755; do
		chmod "$mode" "$tok"
		world_readable "$tok" || check "token mode $mode" refused accepted
	done
else
	echo "install_test: this filesystem keeps no Unix modes; token-mode checks skipped"
fi
if world_readable "$tok.missing" 2>/dev/null; then check "missing token file" "not world-readable" "world-readable"; fi

# The control plane --access reuses when not given --server: the last value in an env file.
printf 'HOSPITIUM_SERVER=https://old.example
OTHER=x
HOSPITIUM_SERVER=https://hospitium.example
' >"$tok.env"
check "env value" https://hospitium.example "$(env_value "$tok.env" HOSPITIUM_SERVER)"
check "env value absent" "" "$(env_value "$tok.env" MISSING)"
check "env file absent" "" "$(env_value "$tok.env.missing" HOSPITIUM_SERVER)"

# Unstamped and not root: it must stop before touching anything, whichever check comes first.
if out=$(HOSPITIUM_INSTALL_SOURCED=0 sh ./install.sh --bogus 2>&1); then
	check "unknown argument" refused accepted
fi
case "$out" in *"unknown argument: --bogus"*) ;; *) check "unknown argument message" "unknown argument: --bogus" "$out" ;; esac
if HOSPITIUM_INSTALL_SOURCED=0 sh ./install.sh --token hse_x >/dev/null 2>&1; then
	check "run without root, version or server" refused accepted
fi

[ "$fail" = 0 ] && echo "install.sh: ok"
exit "$fail"
