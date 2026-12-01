#!/usr/bin/env bash
# Zordon plugin lifecycle hook dispatcher for Antigravity (and Claude Code).
# Delegates to sidecars/dashboard/server.py --hook <event>, keeping state
# shared between the lifecycle hooks and the Zordon sidecar dashboard pane.
set -u

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
root="$(cd "$here/.." && pwd)"
event="${1:-session-start}"

# shellcheck source=./adapter.sh
source "$here/adapter.sh"
hook_read_stdin

if command -v python3 >/dev/null 2>&1; then
	if out="$(printf '%s' "$HOOK_INPUT" | python3 "$root/sidecars/dashboard/server.py" --hook "$event")"; then
		[ -n "$out" ] && printf '%s\n' "$out"
		exit 0
	fi
fi

# Fallback when python3 is missing or failed: neutral output, so the agent loop
# never blocks or errors and no tool call is approved on the user's behalf.
case "$event" in
	pre-tool) hook_pre_defer ;;
	post-tool) hook_post_ok ;;
	*) hook_session_message "" ;;
esac
