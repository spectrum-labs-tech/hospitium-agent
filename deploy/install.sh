#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
#
# Installs or updates hospitium-agent on a Raspberry Pi or any systemd Linux box, and enrolls it
# when given a token:
#
#   curl -fsSL https://github.com/spectrum-labs-tech/hospitium-agent/releases/latest/download/install.sh \
#     | sudo sh -s -- --server https://hospitium.example.com --token hse_...
#
# Without --token it installs or updates only: an enrolled hub keeps its enrollment, and a new one
# waits to be claimed by its code (which this prints). Run it again any time to update.
#
# --access (off by default) also installs the access service (door codes and climate through a
# local Home Assistant; simulated only until the README says otherwise) as a second unit,
# hospitium-access.service, under its own user. Without --access nothing about it is touched.
#
# It downloads the release for this machine, checks its SHA-256 against the release's
# checksums.txt, installs the binary and the systemd unit, and installs adb when apt can.

set -eu

# Stamped with the release's tag when the release is built; --version overrides it.
VERSION="${HOSPITIUM_AGENT_VERSION:-__VERSION__}"
BASE_URL="${HOSPITIUM_AGENT_BASE_URL:-https://github.com/spectrum-labs-tech/hospitium-agent/releases/download}"

BIN=/usr/local/bin/hospitium-agent
UNIT=/etc/systemd/system/hospitium-agent.service
STATE_DIR=/var/lib/hospitium-agent
ENV_DIR=/etc/hospitium-agent
RUN_AS=hospitium

# The access service (--access only): its own user, state directory and configuration.
ACCESS_USER=hospitium-access
ACCESS_UNIT=/etc/systemd/system/hospitium-access.service
ACCESS_STATE_DIR=/var/lib/hospitium-access
ACCESS_ENV_DIR=/etc/hospitium-access
ACCESS_TOKEN=/etc/hospitium-access/ha-token

say() { printf '%s\n' "$*"; }
die() {
	printf 'install: %s\n' "$*" >&2
	exit 1
}

usage() {
	cat <<'EOF'
usage: install.sh [--server URL] [--token TOKEN] [--version vX.Y.Z]
                  [--access --ha-url WS_URL --ha-token-file FILE]

  --server URL     the control plane (https://...). Needed with --token, and for a new hub that
                   will be claimed by its code.
  --token TOKEN    a single-use enrollment token from Hospitium ("Use my own hardware").
  --version TAG    install this release instead of the one this script came with.
  --access         also install the access service (off by default; simulated only so far).
  --ha-url URL     with --access: Home Assistant's WebSocket URL (ws://host:8123/api/websocket).
  --ha-token-file FILE
                   with --access: a file holding a Home Assistant long-lived access token. It
                   must not be readable by everyone; it is installed as /etc/hospitium-access/ha-token,
                   mode 0600, owned by the hospitium-access user.
EOF
}

# The release build for a machine, from `uname -m`.
arch_label() {
	case "$1" in
	x86_64 | amd64) echo amd64 ;;
	aarch64 | arm64) echo arm64 ;;
	armv7l | armv8l) echo armv7 ;;
	armv6l) echo armv6 ;;
	*) return 1 ;;
	esac
}

# https only, except loopback for development (the agent enforces the same rule).
server_ok() {
	case "$1" in
	https://?*) return 0 ;;
	http://localhost | http://localhost[:/]* | http://127.0.0.1 | http://127.0.0.1[:/]*) return 0 ;;
	*) return 1 ;;
	esac
}

need() {
	command -v "$1" >/dev/null 2>&1 || die "needs $1, which isn't installed"
}

# Home Assistant's WebSocket API: ws:// or wss:// (the access service enforces the same rule).
ha_url_ok() {
	case "$1" in
	ws://?* | wss://?*) return 0 ;;
	*) return 1 ;;
	esac
}

# True when every user on the machine may read FILE (the "other" read bit).
world_readable() {
	mode=$(stat -c %a "$1") || return 1
	case "$mode" in
	*[4567]) return 0 ;;
	*) return 1 ;;
	esac
}

# The value of KEY in an env file (KEY=value lines), or nothing.
env_value() {
	[ -f "$1" ] || return 0
	sed -n "s/^$2=//p" "$1" | tail -n 1
}

# Installs the access service from the extracted release in $1. The service gets its own system
# user and state directory. It reads the TV agent's claim secret only through systemd's
# LoadCredential (a private copy made as root), so it gets no permission on any of the agent's
# files and can never write them.
install_access() {
	id "$ACCESS_USER" >/dev/null 2>&1 ||
		useradd --system --home-dir "$ACCESS_STATE_DIR" --shell /usr/sbin/nologin "$ACCESS_USER"
	install -d -o "$ACCESS_USER" -g "$ACCESS_USER" -m 0700 "$ACCESS_STATE_DIR"
	install -d -m 0755 "$ACCESS_ENV_DIR"
	if [ "$ha_token_file" != "$ACCESS_TOKEN" ]; then
		install -m 0600 -o "$ACCESS_USER" -g "$ACCESS_USER" "$ha_token_file" "$ACCESS_TOKEN"
	else
		chown "$ACCESS_USER:$ACCESS_USER" "$ACCESS_TOKEN"
		chmod 0600 "$ACCESS_TOKEN"
	fi
	printf 'HOSPITIUM_SERVER=%s\nHOSPITIUM_ACCESS_HA_URL=%s\nHOSPITIUM_ACCESS_HA_TOKEN_FILE=%s\n' \
		"$access_server" "$ha_url" "$ACCESS_TOKEN" >"$ACCESS_ENV_DIR/access.env"
	install -m 0644 "$1/hospitium-access.service" "$ACCESS_UNIT"
	# The claim secret the access service proves itself with; made now if the agent has none yet.
	as_agent "$BIN" claim-code >/dev/null
	systemctl daemon-reload
	systemctl enable hospitium-access >/dev/null 2>&1
	systemctl restart hospitium-access
}

# Runs a command as the service user with the service's environment.
as_agent() {
	runuser -u "$RUN_AS" -- env HOME="$STATE_DIR" HOSPITIUM_AGENT_STATE_DIR="$STATE_DIR" "$@"
}

main() {
	server="" token="" access=0 ha_url="" ha_token_file=""
	while [ $# -gt 0 ]; do
		case "$1" in
		--server) server="${2:?--server needs a URL}" && shift 2 ;;
		--token) token="${2:?--token needs a token}" && shift 2 ;;
		--version) VERSION="${2:?--version needs a tag}" && shift 2 ;;
		--access) access=1 && shift ;;
		--ha-url) ha_url="${2:?--ha-url needs a URL}" && shift 2 ;;
		--ha-token-file) ha_token_file="${2:?--ha-token-file needs a file}" && shift 2 ;;
		-h | --help) usage && exit 0 ;;
		*) usage >&2 && die "unknown argument: $1" ;;
		esac
	done

	[ "$(uname -s)" = Linux ] || die "this installs on Linux only"
	[ "$(id -u)" = 0 ] || die "run it as root (pipe to: sudo sh -s -- ...)"
	command -v systemctl >/dev/null 2>&1 || die "needs systemd; see the README to run the agent another way"
	label=$(arch_label "$(uname -m)") || die "no build for this machine ($(uname -m))"
	case "$VERSION" in
	v[0-9]*) ;;
	*) die "no version to install; pass --version vX.Y.Z" ;;
	esac
	if [ -n "$server" ]; then
		server=${server%/}
		server_ok "$server" || die "the server must be https://..., got $server"
	fi
	[ -z "$token" ] || [ -n "$server" ] || die "--token needs --server"
	if [ "$access" = 1 ]; then
		if [ -z "$ha_url" ] || [ -z "$ha_token_file" ]; then
			die "--access needs --ha-url and --ha-token-file"
		fi
		ha_url_ok "$ha_url" || die "--ha-url must be ws://... or wss://..., got $ha_url"
		[ -f "$ha_token_file" ] || die "--ha-token-file $ha_token_file is missing"
		[ -s "$ha_token_file" ] || die "--ha-token-file $ha_token_file is empty"
		if world_readable "$ha_token_file"; then
			die "--ha-token-file $ha_token_file is readable by everyone; chmod 600 it, and treat the token as exposed"
		fi
		access_server=$server
		[ -n "$access_server" ] || access_server=$(env_value "$ACCESS_ENV_DIR/access.env" HOSPITIUM_SERVER)
		[ -n "$access_server" ] || access_server=$(env_value "$ENV_DIR/agent.env" HOSPITIUM_SERVER)
		[ -n "$access_server" ] || die "--access needs --server (no control plane is configured yet)"
		server_ok "$access_server" || die "the server must be https://..., got $access_server"
	elif [ -n "$ha_url$ha_token_file" ]; then
		die "--ha-url and --ha-token-file go with --access"
	fi
	need curl
	need tar
	need sha256sum
	need runuser

	if ! command -v adb >/dev/null 2>&1; then
		if command -v apt-get >/dev/null 2>&1; then
			say "Installing adb..."
			DEBIAN_FRONTEND=noninteractive apt-get update -qq
			DEBIAN_FRONTEND=noninteractive apt-get install -y -qq adb
		else
			die "needs adb (Android platform tools); install it, then run this again"
		fi
	fi
	# The unit runs /usr/bin/adb.
	[ -x /usr/bin/adb ] || ln -s "$(command -v adb)" /usr/bin/adb

	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"' EXIT
	name="hospitium-agent_${VERSION}_linux_${label}"
	say "Downloading hospitium-agent $VERSION ($label)..."
	curl -fsSL -o "$tmp/$name.tar.gz" "$BASE_URL/$VERSION/$name.tar.gz"
	curl -fsSL -o "$tmp/checksums.txt" "$BASE_URL/$VERSION/checksums.txt"
	(cd "$tmp" && grep " $name.tar.gz\$" checksums.txt | sha256sum -c - >/dev/null) ||
		die "the download doesn't match its checksum; nothing was installed"
	tar -xzf "$tmp/$name.tar.gz" -C "$tmp"
	if [ "$access" = 1 ] && [ ! -f "$tmp/$name/hospitium-access.service" ]; then
		die "release $VERSION has no access service; nothing was installed"
	fi

	id "$RUN_AS" >/dev/null 2>&1 ||
		useradd --system --home-dir "$STATE_DIR" --shell /usr/sbin/nologin "$RUN_AS"
	install -d -o "$RUN_AS" -g "$RUN_AS" -m 0700 "$STATE_DIR"
	install -m 0755 "$tmp/$name/hospitium-agent" "$BIN"
	install -m 0644 "$tmp/$name/hospitium-agent.service" "$UNIT"
	if [ -n "$server" ]; then
		install -d -m 0755 "$ENV_DIR"
		printf 'HOSPITIUM_SERVER=%s\n' "$server" >"$ENV_DIR/agent.env"
	fi
	systemctl daemon-reload

	if [ -n "$token" ]; then
		systemctl stop hospitium-agent 2>/dev/null || true
		as_agent "$BIN" enroll --server "$server" --token "$token" ||
			die "enrollment failed; the agent is installed but not running. Get a new token and run this again"
	fi

	systemctl enable hospitium-agent >/dev/null 2>&1
	systemctl restart hospitium-agent
	if [ "$access" = 1 ]; then
		install_access "$tmp/$name"
	fi

	say "hospitium-agent $VERSION is installed and running."
	if [ -n "$token" ]; then
		say "This hub is enrolled. It shows as online in Hospitium within a minute."
	elif [ ! -f "$STATE_DIR/credentials.json" ]; then
		say "This hub isn't enrolled yet. Its claim code:"
		as_agent "$BIN" claim-code || true
	fi
	say "Logs: journalctl -u hospitium-agent -f"
	if [ "$access" = 1 ]; then
		say "The access service is installed and running (simulated only until verified on hardware)."
		say "Its logs: journalctl -u hospitium-access -f"
	fi
}

# install_test.sh sources this file for its functions.
[ "${HOSPITIUM_INSTALL_SOURCED:-}" = 1 ] || main "$@"
