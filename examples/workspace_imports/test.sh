#!/usr/bin/env bash
# Claim: a stack explicitly imports named `workspace "<name>"` modules inside
# top-level `workspace {}`. Multiple imports coexist cleanly across all 4 ops:
#   - `create` uses last-wins precedence in import order, `tpl::render(fs::read(...))`,
#     and surfaces shadowed entries in `plan` and `--dry-run`.
#   - `region` blocks get namespaced markers while entrypoint regions keep
#     unnamespaced markers; `fs::read()` preserves literal `${VAR}`.
#   - `merge` composes disjoint keys and rejects overlapping keys.
#   - `expr = jq::expr(...)` pipelines idempotent jq transforms across modules
#     (e.g. composing `permissions.deny` and `hooks.PostToolUse` by `.matcher`)
#     and rejects non-idempotent filters.
#   - `features` + `enabled` gate optional files per import.
#   - Removing imports cleans up unmodified `create` files, removes `region`
#     spans and unmodified `merge` keys, restores shadowed `create` files,
#     preserves user-modified files/keys, and leaves `jq`-modified files intact
#     with an actionable note.
EXDIR="$(cd "$(dirname "$0")" && pwd)"
cd "$EXDIR"
source ../_lib.sh

build_bins

# 1. Verify the static example in place: `zordon plan`, `workspace create`,
#    coexistence of all 4 ops, last-wins, and idempotency.
reset_state feature
trap 'rm -rf "$EXDIR/workspaces/feature"' EXIT

plan_out="$(zordon --agent plan)" || fail "zordon plan failed"
assert_contains "$plan_out" 'owner       = "agentic_core"' "plan lists agentic_core files"
assert_contains "$plan_out" 'owner = "team_security"' "plan lists team_security files"
assert_contains "$plan_out" 'shadowed_by = "team_security"' "plan marks shadowed create file"
assert_contains "$plan_out" 'Team: payments' "plan renders tpl::render inputs"
assert_contains "$plan_out" 'expr  = jq::expr(' "plan renders jq::expr attribute"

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
assert_contains "$header" "# Workspace feature" "tpl::render interpolated workspace.name"
assert_contains "$header" "Team: payments" "tpl::render interpolated inputs.team"

assert_present "$WS/.claude/agents/reviewer.md"
assert_contains "$(cat "$WS/.claude/agents/reviewer.md")" "Security-Hardened Reviewer (team_security override)" "last-wins applied team_security reviewer override"
assert_present "$WS/.claude/agents/security.md"
assert_present "$WS/.claude/agents/audit.md"

# Two-module jq::expr pipeline composed hooks + deny lists onto .claude/settings.json.
assert_present "$WS/.claude/settings.json"
settings="$(cat "$WS/.claude/settings.json")"
assert_contains "$settings" '"AGENTIC_TEAM": "payments"' "agentic_core jq set env.AGENTIC_TEAM"
assert_contains "$settings" '"WORKSPACE": "feature"' "agentic_core jq set env.WORKSPACE"
assert_contains "$settings" '"Read(.env)"' "agentic_core jq added Read(.env)"
assert_contains "$settings" '"Read(.secrets/*)"' "team_security jq added Read(.secrets/*)"
assert_contains "$settings" '"gofmt -w"' "agentic_core jq added Edit|Write PostToolUse hook"
assert_contains "$settings" '"audit-bash"' "team_security jq added Bash PostToolUse hook"

# Three-way disjoint merge composed onto project.json.
assert_present "$WS/project.json"
proj_json="$(cat "$WS/project.json")"
assert_contains "$proj_json" '"core": true' "agentic_core merged core=true"
assert_contains "$proj_json" '"team": "payments"' "agentic_core merged team=payments"
assert_contains "$proj_json" '"auditMode": "strict"' "team_security merged security.auditMode"
assert_contains "$proj_json" '"workspace": "feature"' "entrypoint merged workspace=feature"

# Idempotent second apply changes nothing.
apply2="$(zordon workspace apply --workspace=feature)" || fail "second apply failed"
assert_contains "$apply2" "already up to date" "second apply is a no-op"

# 2. Isolated temp copy for --dry-run/--diff, features toggling, import removal,
#    modified-file/key preservation, jq removal note, and negative conflict checks.
TMP="$(mktemp -d)"
cleanup_all() {
	rm -rf "$EXDIR/workspaces/feature" "$TMP"
}
trap cleanup_all EXIT

cp -R "$EXDIR/Alphasfile" "$EXDIR/agentic_core" "$EXDIR/team_security" "$TMP/"
mkdir -p "$TMP/workspaces/sandbox"
touch "$TMP/workspaces/sandbox/.workspace"
SWS="$TMP/workspaces/sandbox"

# --dry-run --diff previews shadowed create + unified diff without writing disk or ledger.
dry="$(cd "$TMP" && zordon workspace apply --workspace=sandbox --dry-run --diff)" || fail "dry-run failed"
assert_contains "$dry" "shadowed .claude/agents/reviewer.md" "dry-run reports shadowed create target"
assert_contains "$dry" "shadowed by team_security" "dry-run names shadowing winner"
assert_contains "$dry" "[dry-run] create .claude/agents/reviewer.md" "dry-run lists planned create"
assert_contains "$dry" "--- /dev/null" "dry-run --diff renders unified diff"
assert_absent "$SWS/CLAUDE.md"
assert_absent "$SWS/.claude/agents/reviewer.md"
assert_absent "$SWS/.claude/settings.json"
assert_absent "$SWS/workspace-files.json"

# Feature toggling: importing agentic_core without features omits reviewer.md and settings.json.
cat >"$TMP/Alphasfile" <<'HCL'
sysenv = ["HOME", "USER", "PATH", "LANG", "LC_ALL", "TZ", "TERM", "TMPDIR"]

workspace {
  import "./agentic_core" {
    inputs = { team = "payments" }
  }
}
HCL
(cd "$TMP" && zordon workspace apply --workspace=sandbox) || fail "feature-off apply failed"
assert_present "$SWS/WORKSPACE_HEADER.md"
assert_absent "$SWS/.claude/agents/reviewer.md"
assert_absent "$SWS/.claude/settings.json"

# Restore full Alphasfile and apply both imports with all features enabled.
cp "$EXDIR/Alphasfile" "$TMP/Alphasfile"
(cd "$TMP" && zordon workspace apply --workspace=sandbox) || fail "sandbox apply failed"
assert_present "$SWS/workspace-files.json"
assert_present "$SWS/.claude/agents/audit.md"
assert_present "$SWS/.claude/agents/security.md"
assert_present "$SWS/.claude/settings.json"
assert_present "$SWS/project.json"

# Simulate user edits before removing ./team_security:
#  - edit security.md locally (must be preserved with warning)
#  - add untracked local-notes.md (must be untouched)
#  - edit security.policy in project.json (kept) while leaving security.auditMode untouched (deleted)
printf 'USER CUSTOM SECURITY AGENT\n' >"$SWS/.claude/agents/security.md"
printf 'USER LOCAL NOTES\n' >"$SWS/.claude/agents/local-notes.md"
cat >"$SWS/project.json" <<'JSON'
{
  "core": true,
  "security": {
    "auditMode": "strict",
    "policy": "custom-warn"
  },
  "team": "payments",
  "workspace": "sandbox"
}
JSON

# Remove ./team_security import and re-apply.
cat >"$TMP/Alphasfile" <<'HCL'
sysenv = ["HOME", "USER", "PATH", "LANG", "LC_ALL", "TZ", "TERM", "TMPDIR"]

workspace {
  import "./agentic_core" {
    features = ["agents", "hooks"]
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

  file "project_meta" {
    path = "project.json"
    merge {
      data = {
        workspace = workspace.name
      }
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

# Removing ./team_security unshadows ./agentic_core's reviewer.md and restores it.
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

# project.json dropped unmodified security.auditMode while keeping user-edited security.policy.
proj_after="$(cat "$SWS/project.json")"
assert_contains "$proj_after" '"team": "payments"' "agentic_core merge key kept"
assert_contains "$proj_after" '"policy": "custom-warn"' "user-modified merge key kept"
case "$proj_after" in
	*"auditMode"*) fail "project.json still contains removed security.auditMode:\n$proj_after" ;;
	*) pass "project.json removed unmodified team_security merge key" ;;
esac

# Remove remaining import -> jq-modified .claude/settings.json is preserved with note.
cat >"$TMP/Alphasfile" <<'HCL'
sysenv = ["HOME", "USER", "PATH", "LANG", "LC_ALL", "TZ", "TERM", "TMPDIR"]
HCL
rm_all_out="$(cd "$TMP" && zordon workspace apply --workspace=sandbox)" || fail "apply after removing all imports failed"
assert_contains "$rm_all_out" "modified by jq; remove changes manually if needed" "jq removal prints manual-cleanup note"
assert_present "$SWS/.claude/settings.json"
assert_absent "$SWS/WORKSPACE_HEADER.md"

# 3. Negative tests: overlapping merge key and non-idempotent jq::expr fail cleanly.
cat >"$TMP/Alphasfile" <<'HCL'
sysenv = ["HOME", "USER", "PATH", "LANG", "LC_ALL", "TZ", "TERM", "TMPDIR"]

workspace {
  import "./agentic_core" {
    inputs = { team = "payments" }
  }

  file "clash" {
    path = "project.json"
    merge {
      data = {
        team = "override-clash"
      }
    }
  }
}
HCL
if conflict_out="$(cd "$TMP" && zordon workspace apply --workspace=sandbox 2>&1)"; then
	fail "overlapping merge key unexpectedly succeeded:\n$conflict_out"
fi
assert_contains "$conflict_out" "team" "merge conflict error names offending key"
assert_contains "$conflict_out" "agentic_core" "merge conflict error names imported owner"

cat >"$TMP/Alphasfile" <<'HCL'
sysenv = ["HOME", "USER", "PATH", "LANG", "LC_ALL", "TZ", "TERM", "TMPDIR"]

workspace {
  file "non_idem" {
    path = ".claude/settings.json"
    expr = jq::expr(".items += [\"dup\"]")
  }
}
HCL
if jq_err="$(cd "$TMP" && zordon workspace apply --workspace=sandbox 2>&1)"; then
	fail "non-idempotent jq::expr unexpectedly succeeded:\n$jq_err"
fi
assert_contains "$jq_err" "not idempotent" "non-idempotent jq::expr rejected clearly"

pass "workspace_imports end-to-end passed"
