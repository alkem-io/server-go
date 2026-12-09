# CLAUDE.md — Alkemio Server (Go)

The shared, tool-neutral operating manual lives in `AGENTS.md` (read natively by Codex, imported here so
Claude Code sees the same guidance). Do not add project rules to this file; add them to `AGENTS.md`.

@AGENTS.md

## Claude Code specifics

- Skills are canonical in `.agents/skills/` (shared with Codex); `.claude/skills` is a symlink to it. Never
  put a skill only under `.claude/`.
- `.claude/settings.local.json` is ignored by Git; keep personal settings there.
