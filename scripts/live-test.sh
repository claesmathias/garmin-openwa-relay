#!/usr/bin/env bash
# Run the live tests in Docker (no local Go needed).
#
#   scripts/live-test.sh openwa     # OpenWA session + webhook list (read-only)
#   scripts/live-test.sh send       # also send text/image/voice to OPENWA_LIVE_CHAT
#   scripts/live-test.sh garmin     # Garmin login with a saved session
#
# OpenWA settings come from the environment, with prompts for what is missing:
#   OPENWA_LIVE_URL      default http://host.docker.internal:2785 (e.g. an SSH tunnel on this machine)
#   OPENWA_LIVE_API_KEY  prompted (hidden) if unset
#   OPENWA_LIVE_SESSION  prompted if unset
#   OPENWA_LIVE_CHAT     prompted for "send"
# Garmin:
#   GARMIN_LIVE_SESSION_DIR  default ./relay-data/sessions
set -euo pipefail

cd "$(dirname "$0")/.."
mode="${1:-openwa}"

docker_test() {
	local run="$1"; shift
	docker run --rm -t \
		-v "$PWD":/src -w /src \
		-v gomodcache:/go/pkg/mod -v gobuildcache:/root/.cache/go-build \
		"$@" \
		golang:1.27 sh -c "apt-get -qq update >/dev/null && apt-get -qq install -y ffmpeg >/dev/null 2>&1; go test -tags live -count=1 -run '$run' -v ./internal/relay/"
}

openwa_env() {
	: "${OPENWA_LIVE_URL:=http://host.docker.internal:2785}"
	if [ -z "${OPENWA_LIVE_API_KEY:-}" ]; then
		read -rsp "OpenWA API key: " OPENWA_LIVE_API_KEY; echo
	fi
	if [ -z "${OPENWA_LIVE_SESSION:-}" ]; then
		read -rp "OpenWA session (name or UUID): " OPENWA_LIVE_SESSION
	fi
	export OPENWA_LIVE_URL OPENWA_LIVE_API_KEY OPENWA_LIVE_SESSION
}

case "$mode" in
openwa)
	openwa_env
	docker_test 'Live(Session|ListWebhooks)' \
		-e OPENWA_LIVE_URL -e OPENWA_LIVE_API_KEY -e OPENWA_LIVE_SESSION
	;;
send)
	openwa_env
	if [ -z "${OPENWA_LIVE_CHAT:-}" ]; then
		read -rp "Chat ID to send test messages to (e.g. 4712345678@c.us): " OPENWA_LIVE_CHAT
	fi
	export OPENWA_LIVE_CHAT
	docker_test 'Live(Session|Send)' \
		-e OPENWA_LIVE_URL -e OPENWA_LIVE_API_KEY -e OPENWA_LIVE_SESSION -e OPENWA_LIVE_CHAT
	;;
garmin)
	dir="${GARMIN_LIVE_SESSION_DIR:-./relay-data/sessions}"
	if [ ! -f "$dir/hermes_credentials.json" ]; then
		echo "No Garmin session in $dir. Create one with the relay's 'login' command first." >&2
		exit 1
	fi
	docker_test 'LiveGarmin' -v "$(cd "$dir" && pwd)":/garmin-session -e GARMIN_LIVE_SESSION_DIR=/garmin-session
	;;
*)
	echo "usage: $0 openwa|send|garmin" >&2
	exit 2
	;;
esac
