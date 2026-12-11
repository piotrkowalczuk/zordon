#!/usr/bin/env bash
# Claim: a stack explicitly imports workspace_fragment modules inside top-level
# `workspace {}`. Multiple fragments coexist cleanly:
#   - `region` blocks get namespaced markers while entrypoint regions keep
#     unnamespaced markers.
#   - `create` uses last-wins precedence in import order and surfaces shadowed
#     entries in `--dry-run`.
#   - `merge` composes disjoint keys and rejects overlapping keys.
#   - `fs::read()` reads verbatim literal content (preserving `${VAR}`), while
#     `source` renders an HCL template with `workspace.*` and `inputs.*`.
#   - Removing an import cleans up unmodified `create` files, removes its
#     `region` span and unmodified `merge` keys, restores shadowed `create`
#     files to the remaining owner, and preserves user-modified files/keys.
EXDIR="$(cd "$(dirname "$0")" && pwd)"
cd "$EXDIR"
source ../_lib.sh

build_bins

# 1. Verify the static example in place: `zordon plan`, `workspace create`,
#    coexistence, last-wins, and idempotency.
reset_state feature
trap 'rm -rf "$EXDIR/workspaces/feature"' EXIT

plan_out="$(zordon --agent plan)" || fail "zordon plan failed"
assert_contains "$plan_out" 'owner       = "agentic_core"' "plan lists agentic_core files"
assert_contains "$plan_out" 'owner = "team_security"' "plan lists team_security files"
assert_contains "$plan_out" 'shadowed_by = "team_security"' "plan marks shadowed create file"
assert_contains "$plan_out" 'Team: payments' "plan renders fragment inputs"

zordon workspace create feature
WS="$EXDIR/workspaces/feature"

assert_present "$WS/CLAUDE.md"
claude="$(cat "$WS/CLAUDE.md")"
assert_contains "$claude" "# >>> zordon: import:agentic_core:guidelines" "agentic_core region is namespaced"
assert_contains "$claude" '${WORKSPACE_TOKEN}' "fs::read preserved literal \${WORKSPACE_TOKEN}"
assert_contains "$claude" "# >>> zordon: import:team_security:security_rules" "team_security region is namespaced"
assert_contains "$claude" "# >>> zordon: guide" "entrypoint region stays unnamespaced"
assert_contains "$claude" "Project-specific notes for workspace feature." "entrypoint region interpolated workspace.name"

assert_present "$WS/WORKSPACE_HEADER.md"
header="$(cat "$WS/WORKSPACE_HEADER.md")"
assert_contains "$header" "# Workspace feature" "source template interpolated workspace.name"
assert_contains "$header" "Team: payments" "source template interpolated inputs.team"

assert_present "$WS/.claude/agents/reviewer.md"
assert_contains "$(cat "$WS/.claude/agents/reviewer.md")" "Security-Hardened Reviewer (team_security override)" "last-wins applied team_security reviewer override"
assert_present "$WS/.claude/agents/security.md"
assert_present "$WS/.claude/agents/audit.md"

assert_present "$WS/.claude/settings.json"
settings="$(cat "$WS/.claude/settings.json")"
assert_contains "$settings" '"AGENTIC_TEAM": "payments"' "agentic_core merged env.AGENTIC_TEAM"
assert_contains "$settings" '"WORKSPACE": "feature"' "agentic_core merged env.WORKSPACE"
assert_contains "$settings" '"Read(.env)"' "team_security merged permissions.deny"
assert_contains "$settings" '"auditMode": "strict"' "team_security merged security.auditMode"

# Idempotent second apply changes nothing.
apply2="$(zordon workspace apply --workspace=feature)" || fail "second apply failed"
assert_contains "$apply2" "already up to date" "second apply is a no-op"

# 2. Isolated temp copy for --dry-run/--diff preview, import removal cleanup,
#    modified-file preservation, and overlapping-merge conflict checks.
TMP="$(mktemp -d)"
cleanup_all() {
	rm -rf "$EXDIR/workspaces/feature" "$TMP"
}
trap cleanup_all EXIT

cp -R "$EXDIR/Alphasfile" "$EXDIR/agentic_core" "$EXDIR/team_security" "$TMP/"
mkdir -p "$TMP/workspaces/sandbox"
touch "$TMP/workspaces/sandbox/.workspace"
SWS="$TMP/workspaces/sandbox"

# --dry-run --diff previews creates, merges, regions, and shadowed entries without writing disk or ledger.
dry="$(cd "$TMP" && zordon workspace apply --workspace=sandbox --dry-run --diff)" || fail "dry-run failed"
assert_contains "$dry" "shadowed .claude/agents/reviewer.md" "dry-run reports shadowed create target"
assert_contains "$dry" "shadowed by team_security" "dry-run names shadowing winner"
assert_contains "$dry" "[dry-run] create .claude/agents/reviewer.md" "dry-run lists planned create"
assert_contains "$dry" "--- /dev/null" "dry-run --diff renders unified diff"
assert_absent "$SWS/CLAUDE.md"
assert_absent "$SWS/.claude/agents/reviewer.md"
assert_absent "$SWS/workspace-files.json"

# Apply into sandbox workspace.
(cd "$TMP" && zordon workspace apply --workspace=sandbox) || fail "sandbox apply failed"
assert_present "$SWS/workspace-files.json"
assert_present "$SWS/.claude/agents/audit.md"
assert_present "$SWS/.claude/agents/security.md"

# Simulate user edits before removing ./team_security:
#  - edit security.md locally (must be preserved with warning, not deleted)
#  - add untracked local-notes.md (must be untouched)
#  - edit permissions.deny in settings.json (must be kept while unmodified security.auditMode is deleted)
printf 'USER CUSTOM SECURITY AGENT\n' >"$SWS/.claude/agents/security.md"
printf 'USER LOCAL NOTES\n' >"$SWS/.claude/agents/local-notes.md"
cat >"$SWS/.claude/settings.json" <<'JSON'
{
  "env": {
    "AGENTIC_TEAM": "payments",
    "WORKSPACE": "sandbox"
  },
  "permissions": {
    "deny": [
      "Read(.env)",
      "Read(secrets/*)"
    ]
  },
  "security": {
    "auditMode": "strict"
  }
}
JSON

# Remove ./team_security import from Alphasfile and re-apply.
cat >"$TMP/Alphasfile" <<'HCL'
sysenv = ["HOME", "USER", "PATH", "LANG", "LC_ALL", "TZ", "TERM", "TMPDIR"]

workspace {
  import "./agentic_core" {
    inputs = {
      team = "payments"
    }
  }

  file "guide" {
    path = "CLAUDE.md"
    region {
      body = "Project-specific notes for workspace ${workspace.name}."
    }
  }
}
HCL

rm_out="$(cd "$TMP" && zordon workspace apply --workspace=sandbox)" || fail "apply after removing import failed"
assert_contains "$rm_out" "kept modified" "apply reports kept modified security.md / merge key"

assert_absent "$SWS/.claude/agents/audit.md"
assert_present "$SWS/.claude/agents/security.md"
assert_contains "$(cat "$SWS/.claude/agents/security.md")" "USER CUSTOM SECURITY AGENT" "user-modified security.md was preserved"
assert_present "$SWS/.claude/agents/local-notes.md"
assert_contains "$(cat "$SWS/.claude/agents/local-notes.md")" "USER LOCAL NOTES" "untracked user file was untouched"

# Removing ./team_security unshadows ./agentic_core's reviewer.md and restores it!
assert_present "$SWS/.claude/agents/reviewer.md"
assert_contains "$(cat "$SWS/.claude/agents/reviewer.md")" "Base Code Reviewer (agentic_core)" "reviewer.md restored to agentic_core"

# CLAUDE.md dropped team_security region while keeping agentic_core and entrypoint regions.
claude_after="$(cat "$SWS/CLAUDE.md")"
assert_contains "$claude_after" "# >>> zordon: import:agentic_core:guidelines" "agentic_core region kept"
assert_contains "$claude_after" "# >>> zordon: guide" "entrypoint region kept"
case "$claude_after" in
	*"team_security"*) fail "CLAUDE.md still contains removed team_security region:\n$claude_after" ;;
	*) pass "CLAUDE.md removed team_security region cleanly" ;;
esac

# settings.json dropped unmodified security.auditMode (and pruned empty security object),
# kept user-edited permissions.deny, and kept agentic_core's env keys.
settings_after="$(cat "$SWS/.claude/settings.json")"
assert_contains "$settings_after" '"AGENTIC_TEAM": "payments"' "agentic_core merge key kept"
assert_contains "$settings_after" '"Read(secrets/*)"' "user-modified merge key kept"
case "$settings_after" in
	*"auditMode"*|*"\"security\""*) fail "settings.json still contains removed security.auditMode:\n$settings_after" ;;
	*) pass "settings.json removed unmodified team_security merge key and pruned empty parent" ;;
esac

# 3. Negative test: overlapping merge key fails clearly without touching disk.
cat >"$TMP/Alphasfile" <<'HCL'
sysenv = ["HOME", "USER", "PATH", "LANG", "LC_ALL", "TZ", "TERM", "TMPDIR"]

workspace {
  import "./agentic_core" {
    inputs = {
      team = "payments"
    }
  }

  file "clash" {
    path = ".claude/settings.json"
    merge {
      data = {
        env = {
          AGENTIC_TEAM = "override-clash"
        }
      }
    }
  }
}
HCL

if conflict_out="$(cd "$TMP" && zordon workspace apply --workspace=sandbox 2>&1)"; then
	fail "overlapping merge key unexpectedly succeeded:\n$conflict_out"
fi
assert_contains "$conflict_out" "env.AGENTIC_TEAM" "merge conflict error names offending key path"
assert_contains "$conflict_out" "agentic_core" "merge conflict error names imported owner"
assert_contains "$(cat "$SWS/.claude/settings.json")" '"AGENTIC_TEAM": "payments"' "failed apply left settings.json untouched"

pass "workspace_fragments end-to-end passed"
