#!/usr/bin/env bash
# Claim: `zordon stop` shuts down a running alpha without loading or parsing
# Alphasfile — even when Alphasfile has syntax errors or has been deleted,
# including from a subdirectory or via a symlinked project root.
EXDIR="$(cd "$(dirname "$0")" && pwd)"
cd "$EXDIR"
source ../_lib.sh
need git
need curl

if [ -n "${ZORDON_BIN:-}" ] && [ -x "$ZORDON_BIN" ]; then
	ZORDON="$ZORDON_BIN"
else
	build_bins
fi

TMP_WORK="$(mktemp -d)"
cp "$EXDIR/Alphasfile" "$TMP_WORK/Alphasfile"
LINK_DIR="$TMP_WORK/link"
ln -s "$EXDIR" "$LINK_DIR"

cleanup() {
	cd "$EXDIR" 2>/dev/null || true
	zordon stop --agent >/dev/null 2>&1 || true
	reap
	if [ -f "$TMP_WORK/Alphasfile" ]; then
		cp "$TMP_WORK/Alphasfile" "$EXDIR/Alphasfile"
	fi
	rm -rf "$TMP_WORK"
}
trap cleanup EXIT

restore_manifest() {
	cp "$TMP_WORK/Alphasfile" "$EXDIR/Alphasfile"
}

last_alpha_pid() {
	sed -nE 's/.*starting pid=([0-9]+).*/\1/p' "$ALPHA_LOG" | tail -1
}

wait_stopped() {
	local pid="$1" port="$2" i
	for i in $(seq 1 40); do
		if ! kill -0 "$pid" 2>/dev/null && ! curl -fsS --max-time 1 "http://127.0.0.1:$port/" >/dev/null 2>&1; then
			return 0
		fi
		sleep 0.2
	done
	fail "alpha pid=$pid or port :$port still alive after zordon stop"
}

start_stack() {
	reset_state main
	mkdir -p "$(dirname "$ALPHA_LOG")"
	rm -f "$ALPHA_LOG"
	info "zordon start"
	zordon start --agent --timeout 90s --alpha-log "$ALPHA_LOG"
	PORT="$(port_of "/app -addr")" || fail "no port for app"
	ALPHA_PID="$(last_alpha_pid)"
	[ -n "$ALPHA_PID" ] || fail "could not parse alpha PID from $ALPHA_LOG"
	body="$(http_get "http://127.0.0.1:$PORT/")" || fail "app not responding on :$PORT"
	assert_contains "$body" "service=app" "app serves on :$PORT"
}

# ── 1. Corrupt Alphasfile -> zordon stop --agent stops running alpha ──────────
start_stack
info "corrupting Alphasfile and running zordon stop --agent"
printf 'service "go" "app" { unclosed\n' > "$EXDIR/Alphasfile"
out="$(zordon stop --agent)"
[ -z "$out" ] || fail "expected empty stdout on stop, got: $out"
wait_stopped "$ALPHA_PID" "$PORT"
pass "corrupt Alphasfile: alpha pid=$ALPHA_PID and port :$PORT stopped cleanly"
restore_manifest

# ── 2. Deleted Alphasfile -> zordon stop --agent from subdir ──────────────────
start_stack
info "deleting Alphasfile and running zordon stop --agent from src/app"
rm -f "$EXDIR/Alphasfile"
out="$( cd "$EXDIR/src/app" && zordon stop --agent )"
[ -z "$out" ] || fail "expected empty stdout on subdir stop, got: $out"
wait_stopped "$ALPHA_PID" "$PORT"
pass "deleted Alphasfile (subdir): alpha pid=$ALPHA_PID and port :$PORT stopped cleanly"
restore_manifest

# ── 3. Deleted Alphasfile -> zordon stop --agent via symlinked project root ───
start_stack
info "deleting Alphasfile and running zordon stop --agent via symlink $LINK_DIR"
rm -f "$EXDIR/Alphasfile"
out="$( cd -L "$LINK_DIR" && PWD="$LINK_DIR" zordon stop --agent )"
[ -z "$out" ] || fail "expected empty stdout on symlink stop, got: $out"
wait_stopped "$ALPHA_PID" "$PORT"
pass "deleted Alphasfile (symlink): alpha pid=$ALPHA_PID and port :$PORT stopped cleanly"
restore_manifest
