# Shared Profile with Logical Workspaces on Stock Headless Chrome

We run a single stock headless Chrome instance with a persistent `--user-data-dir` (`Personal Browser`) and enforce `User Space` / `Agent Space` isolation through a thin CDP proxy inside the `Host Daemon`, rather than forking Chromium or isolating agents into separate `BrowserContext`s. This preserves shared logins and cookies across human browsing and AI agent tasks while preventing third-party CDP tools (Playwright, `agent-browser`, MCP) from seeing or hijacking the user's tabs without requiring any changes to those tools.

## Considered Options

- **Separate `BrowserContext` per agent**: Stronger cookie/storage isolation, but agents cannot inherit the user's real logins and hit constant login walls and CAPTCHAs.
- **Custom Chromium fork (like `ego-lite`)**: Necessary for desktop GUI browsers where human and agent share an OS window and cursor, but unnecessary when the `Host Daemon` controls which page is streamed and CDP input is already scoped per `sessionId`.
- **Expose raw Chrome CDP directly**: Simpler, but cannot prevent `pages()[0]` from grabbing `User Space` tabs or block agent writes during human takeover.

## Consequences

- `Host Daemon` owns `127.0.0.1:9222` as a CDP proxy while Chrome listens on an internal port.
- Third-party tools work unmodified against `127.0.0.1:9222` (default `Agent Space`) or `/spaces/<name>` (parallel isolated `Agent Spaces`).
- When the human focuses an `Agent Space` page, the proxy leaves the agent's viewport untouched and returns a descriptive CDP JSON-RPC error to agent writes if the user explicitly toggles takeover pause.
