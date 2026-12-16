.permissions.deny = ((.permissions.deny // []) + ["Read(.secrets/*)"] | unique)
| .hooks.PostToolUse = (
    ((.hooks.PostToolUse // []) | map(select(.matcher != "Bash")))
    + [{"matcher": "Bash", "hooks": [{"type": "command", "command": "audit-bash"}]}]
  )
