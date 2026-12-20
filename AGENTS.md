# AGENTS.md

## Project

`termcast-browser` is a single Go binary providing a remote **Personal Browser** (stock headless Chrome with a persistent profile) shared by a human user and AI coding agents, rendered and controlled directly inside a local terminal. A **Host Daemon** exposes a thin CDP proxy (`127.0.0.1:9222`) that isolates **User Space** and **Agent Space** tabs while sharing logins and cookies; the **Viewer** connects automatically over an SSH `stdin`/`stdout` compressed video/control stream (Phase 1) with an optional `quic-go` UDP fast-path (Phase 2).

For full requirements, module layout, and architecture conventions, read `docs/summary.md`, `GLOSSARY.md`, and `docs/adr/`.

## Coding standards

- **Unrelated bugs**: If you spot a bug outside the current task, mention it briefly and open a GitHub issue via `gh` (see `docs/agents/issue-tracker.md`) to track it; continue with the current task instead of stopping to fix it.
- **Early returns**: Return early in `if` branches to keep nesting flat, and omit `else` whenever the preceding branch exits.
- **Function signatures**: Keep parameters to at most 3 (excluding `context.Context`) and return values to at most 2; wrap additional inputs or outputs in a struct.
- **Function length**: Keep each function within ~50 lines; split longer logic into cohesive helper functions.
- **File length**: Keep each non-test Go source file within ~500 lines; split larger files along cohesive responsibilities (pairing each new file with its `*_test.go`), and avoid forcing artificial splits just to stay under the limit.
- **Self-documenting code**: Rely on clear variable and function names instead of comments; add a comment only when necessary to explain non-obvious intent or constraints.
- **Test file pairing**: Pair each Go source file `foo.go` with a same-directory `foo_test.go`, and keep a matching `foo.go` for every `*_test.go` file.

## Agent skills

### Issue tracker

Issues and specs are tracked in GitHub Issues (`lw396/termcast-browser`) via the `gh` CLI. See `docs/agents/issue-tracker.md`.

### Triage labels

Uses the five default canonical triage labels (`needs-triage`, `needs-info`, `ready-for-agent`, `ready-for-human`, `wontfix`). See `docs/agents/triage-labels.md`.

### Domain docs

Single-context layout (`GLOSSARY.md` and `docs/adr/` at the repo root). See `docs/agents/domain.md`.

### E2E testing

When creating new issues that touch cross-process flows, terminal protocols, Chrome/CDP/Workspace isolation, media pipelines, or multiplexer plugins—or when implementing E2E tests—read `docs/agents/e2e-testing.md` and attach its applicable E2E acceptance criteria to the issue.
