# CLAUDE.md — Alkemio Server (Go)

The shared, tool-neutral operating manual lives in `AGENTS.md` (read natively by Codex, imported here so
Claude Code sees the same guidance). Do not add project rules to this file; add them to `AGENTS.md`.

@AGENTS.md

## Claude Code specifics

- Skills are canonical in `.agents/skills/` (shared with Codex); `.claude/skills` is a symlink to it. Never
  put a skill only under `.claude/`.
- `.claude/settings.json` is shared. It allows the build, generator, gate, lint and test commands without a
  prompt (each `make` command exactly as listed, so a second goal on the same line still asks), and runs `.claude/hooks/guard-edit.py` before every file edit. The hook refuses an edit of generator
  output (rule 1). It also refuses every edit under `db/seed/rules/` or `integration/authz/native/` and has
  the agent file an issue for the maintainer instead (rule 5); filing that issue is allowed without a prompt.
  It sees edits made with the editing tools only; the drift check and the gates remain the proof.
- `.claude/settings.local.json` is ignored by Git; keep personal settings there.
