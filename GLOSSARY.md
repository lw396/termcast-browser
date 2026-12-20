# termcast-browser

A personal browser (local or remote) shared by a human user and AI coding agents, rendered and controlled from a terminal.

## Language

**Personal Browser**:
The long-lived browser instance on the target host (local or remote) that holds the user's persistent logins, cookies, and browsing state, shared across all **Workspaces**.
_Avoid_: Headless chrome, browser instance, profile

**Workspace**:
A logical group of pages inside the **Personal Browser** isolated by ownership so human browsing and agent automation do not steal focus from one another while sharing logins.
_Avoid_: Browser context, session, window

**User Space**:
The **Workspace** owned by the human user for personal browsing.
_Avoid_: Main tab, default workspace

**Agent Space**:
A **Workspace** owned by an AI agent for automated browsing tasks, which a human can inspect or take over on demand.
_Avoid_: Background tab, worker space

**Focused Page**:
The single page currently displayed to the **Viewer** and receiving human input, whether inside the **User Space** or an **Agent Space**.
_Avoid_: Active tab, current window, target

**Host Daemon**:
The long-lived service on the target host (local or remote) that supervises the **Personal Browser**, coordinates **Workspaces**, and streams the **Focused Page**.
_Avoid_: Remote server, backend

**Viewer**:
The local terminal client that displays the **Focused Page**, provides browser navigation controls, and forwards human input and viewport changes.
_Avoid_: Local client, terminal app

**Viewing Session**:
A single active connection between a **Viewer** and the **Host Daemon**; at most one exists at a time, and a new **Viewer** smoothly replaces the previous one without disrupting the **Personal Browser**.
_Avoid_: Browser session, connection
