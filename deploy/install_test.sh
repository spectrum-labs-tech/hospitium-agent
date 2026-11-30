#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
#
# Checks install.sh's decisions without installing anything: which build a machine gets, which
# server addresses it accepts, and that it refuses to run unstamped. Run with: task install:test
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
