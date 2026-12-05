---
name: hotbed-agents
description: Manage and contact persistent-identity agents across all projects in Hotbed (long-lived named agent threads injected into every session start briefing and live-updated via hotbed daemon). Use when the user asks to create, update, or remove a persistent agent, or when routing domain work to one.
license: MIT
---

# Persistent agents

A **persistent agent** is a long-lived named agent thread that keeps ongoing context for a domain (e.g. storage internals, release automation, CI). Every `hotbed session start` (and `hotbed mcp`'s instructions) lists all active persistent agents across every project—name, slug, T3 Code thread ID, project, and description—alongside skills and memories, and tells a persistent agent its own identity (`<your_persistent_identity>`).

Running T3 Code threads receive live roster updates via the local `hotbed daemon` bridge whenever a persistent agent is created, updated, archived, restored, or deleted.

**Guardrail:** ONLY invoke `hotbed agent set`, `edit`, `archive`/`clear`, `restore`, or `rm` when the user explicitly asks to create, update, or remove a persistent agent.

```sh
# Give this T3 Code thread a persistent agent identity (or update it in place)
hotbed agent set --name "Storage Expert" \
  -d "Owns CladeFS storage, ZFS pools, and snapshot GC. Contact for storage bugs or base freshen failures." \
  [--slug storage-expert] [--avatar-seed seed] [-p PROJECT | --global]

# Inspect the roster or one agent (omit REF for this T3 thread's identity)
hotbed agent ls [-p PROJECT] [-q QUERY] [--state active|archived|all] [--sort rank|name|newest|updated]
hotbed agent show [REF]

# Contact an active persistent agent from any machine or harness
hotbed agent send storage-expert "Seeing ENOSPC during base capture on ubu1; can you look?"
hotbed agent messages [REF]

# Edit, reorder, archive/clear, restore, or delete
hotbed agent edit [REF] --name "..." -d "..." [--avatar-seed ...] [--clear-avatar-seed] [--if-revision N]
hotbed agent move ID --first | --last | --before OTHER_ID
hotbed agent archive [REF] [--reason "..."]    # alias: hotbed agent clear
hotbed agent restore REF
hotbed agent rm REF
```

- **Contacting a persistent agent:** If you are in T3 Code and the agent lists a `threadId`, you can message it directly with `t3_thread_send` (or inspect it with `t3_thread_read`). From any machine, CLI, MCP client, or the Cockpit (`/agents`), `hotbed agent send REF "message"` (MCP: `agent_send`) persists the message, wakes/queues the agent's T3 Code thread via `hotbed daemon`, and emits an `agent_message` event to its live Hotbed session (`hotbed poll`).
- **Auto-bound to T3 Code:** Inside T3 Code, `hotbed agent set` defaults `--t3code-thread-id` from `$T3CODE_THREAD_ID` (and resolves its cockpit link via `$T3CODE_CLI_PATH`). Calling `hotbed agent set` again on the same T3 thread updates its identity in place.
- **Cross-project by default:** Active persistent agents are visible in every project's session briefing (capped at 40 agents / 12 KiB in startup order; `hotbed agent ls` shows all). Each active agent has a unique `slug` (auto-derived from `--name` if omitted) and unique `t3code_thread_id`.
