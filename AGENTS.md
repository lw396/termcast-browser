# AGENTS.md

## Project

`termcast-browser` is a single Go binary for low-latency viewing and interactive takeover of a headless Chrome browser running on a remote Linux server, directly inside a local terminal. It uses one-shot SSH (`stdin`/`stdout`) for SDP signaling and direct WebRTC UDP (`ICEUDPMux` single fixed port) for H.264/VP8 video and input events, while keeping local CDP (`127.0.0.1:9222`) open for AI coding agents (Playwright / `agent-browser`).

For full requirements, module layout, and architecture conventions, read `docs/summary.md`.

## Coding standards

- **Unrelated bugs**: If you spot a bug outside the current task, mention it briefly and open a GitHub issue via `gh` (see `docs/agents/issue-tracker.md`) to track it; continue with the current task instead of stopping to fix it.
- **Early returns**: Return early in `if` branches to keep nesting flat, and omit `else` whenever the preceding branch exits.
- **Function signatures**: Keep parameters to at most 3 (excluding `context.Context`) and return values to at most 2; wrap additional inputs or outputs in a struct.
- **Function length**: Keep each function within ~50 lines; split longer logic into cohesive helper functions.
- **Self-documenting code**: Rely on clear variable and function names instead of comments; add a comment only when necessary to explain non-obvious intent or constraints.

## Agent skills

### Issue tracker

Issues and specs are tracked in GitHub Issues (`lw396/termcast-browser`) via the `gh` CLI. See `docs/agents/issue-tracker.md`.

### Triage labels

Uses the five default canonical triage labels (`needs-triage`, `needs-info`, `ready-for-agent`, `ready-for-human`, `wontfix`). See `docs/agents/triage-labels.md`.

### Domain docs

Single-context layout (`GLOSSARY.md` and `docs/adr/` at the repo root). See `docs/agents/domain.md`.
