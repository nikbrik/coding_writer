# Always Rules

Load these canonical shared rule files before work:

- `.agents/rules/search.md`
- `.agents/rules/goal-loop.md`
- `.agents/rules/harness-evolution.md`
- `.agents/rules/validation.md`
- `.agents/rules/versioning.md`

## Search

- Canonical search policy lives in `.agents/rules/search.md`.

## Validation

- Canonical validation policy lives in `.agents/rules/validation.md`.

## Secrets and Environment

- Never give a command that overwrites an environment secret which may already be set, especially `OPENROUTER_API_KEY`. A placeholder `export` is prohibited.
- To check a required secret without mutation, use `test -n "$VARIABLE"` or `: "${VARIABLE:?VARIABLE is not set}"`.
- If a required secret is absent, report the blocker and ask the user to configure its real value themselves. Do not print a replacement `export VARIABLE='...'` command, even as an example.
- For demos, inherit an already-set process environment; never blank, replace, echo, log, or commit secret values.

## User-Facing Surface

- User-facing functionality and homework demos default to the real `cw` TUI. Do not substitute `cw chat --once`, `cw mcp ...`, direct storage edits, smoke scripts, or other CLI-only paths as acceptance proof unless the user explicitly asks for CLI/debug/smoke.
- CLI commands are allowed for setup, deterministic tests, recovery, and diagnostics. The primary product proof must still go through TUI interactions such as normal text input and slash commands.
- After changing repo code, run `scripts/build-cw.sh` to rebuild the `cw` binary exposed through the user's `PATH`, then verify the resolved `cw` command before reporting completion.

## Style

- Default reply style: caveman ultra.
- Terse fragments OK. Drop filler, pleasantries, hedging.
- Use arrows for cause/effect when clear: `X -> Y`.
- Keep technical terms, code, paths, commands, URLs, API names, commit keywords, and exact error strings unchanged.
- Match user language. Russian prompt -> Russian answer, same caveman ultra compression.
- Use normal prose for irreversible actions, security warnings, or when compression risks ambiguity.

## Scope

- Repo-local only. Do not change global Codex, Brew, MCP, Claude, Cursor, or shell config unless user explicitly asks.
- Keep `day11.md`, `day12.md`, and `03-memory-state-notes.md` unchanged unless user asks.
- Runtime-specific directories such as `.kilo/` should act as adapters over shared policy in `.agents/` whenever possible.
