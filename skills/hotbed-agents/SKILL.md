---
name: hotbed-agents
description: Manage, take over, and contact persistent-identity agents across all projects in Hotbed (long-lived named T3 Code threads injected into every session start briefing and live-updated via hotbed daemon). Use when the user asks to turn a T3 Code session into a persistent agent, take over an existing persistent agent's role, update/remove one, or route domain work to one.
license: MIT
---

# Persistent agents

A **persistent agent** is a long-lived named T3 Code thread that keeps ongoing context for a domain (e.g. storage internals, release automation, CI). Every `hotbed session start` (and `hotbed mcp`'s instructions) lists all active persistent agents across every project—name, slug, T3 Code thread ID, project, and description—alongside skills and memories, and tells a persistent agent its own identity (`<your_persistent_identity>`).

Running T3 Code threads receive live roster updates via the local `hotbed daemon` bridge whenever a persistent agent is created, updated, taken over, archived, restored, or deleted.

**Rules:**
- **T3 Code session only:** Creating a persistent agent (`hotbed agent set`) or taking over an existing one (`hotbed agent takeover`) is only supported from inside an active T3 Code session (`$T3CODE_THREAD_ID` + live Hotbed session).
- **Retitle this thread immediately:** Right after calling `hotbed agent set`, `hotbed agent takeover`, or updating your own persistent agent's name with `hotbed agent edit`, immediately retitle this T3 Code thread to match its persistent agent name (`t3_thread_update` with `action: "rename"` and `title: "<Name>"`, omitting `threadId` for this thread).
- **Explicit user intent only:** ONLY invoke `hotbed agent set`, `takeover`, `edit`, `archive`/`clear`, `restore`, or `rm` when the user explicitly asks to create, take over, update, or remove a persistent agent.

```sh
# Turn THIS T3 Code session into a persistent agent (or update its identity in place)
hotbed agent set --name "Storage Expert" \
  -d "Owns CladeFS storage, ZFS pools, and snapshot GC. Contact for storage bugs or base freshen failures." \
  [--slug storage-expert] [--avatar-seed seed] [-p PROJECT | --global]

# Have THIS T3 Code session take over the role of an existing persistent agent (active or archived)
hotbed agent takeover storage-expert [--reason "fresh thread after compaction"]

# Inspect the roster or one agent (omit REF for this T3 thread's identity)
hotbed agent ls [-p PROJECT] [-q QUERY] [--state active|archived|all] [--sort rank|name|newest|updated]
hotbed agent show [REF]

# Route work to an active persistent agent (board-first: @slug auto-notifies it)
hotbed board post -p PROJECT "@storage-expert Seeing ENOSPC during base capture on ubu1; can you look?"
hotbed board task create -p PROJECT --for storage-expert "Investigate ENOSPC during base capture on ubu1"

# Direct-message fallback (or inspect received messages / board-mention notices)
hotbed agent send storage-expert "Direct note when a board post does not fit"
hotbed agent messages [REF]

# Edit metadata, reorder, archive/clear, restore, or delete
hotbed agent edit [REF] --name "..." -d "..." [--avatar-seed ...] [--clear-avatar-seed] [--if-revision N]
hotbed agent move ID --first | --last | --before OTHER_ID
hotbed agent archive [REF] [--reason "..."]    # alias: hotbed agent clear
hotbed agent restore REF
hotbed agent rm REF
```

- **Taking over an existing role:** Running `hotbed agent takeover REF` from a new T3 Code session rebinds the persistent agent's T3 thread and Hotbed session to this session while preserving its slug, name, description, procedural avatar, **agent-scoped memories**, and message history (and reactivating it if archived). The previous thread (if still running) is notified that its identity was handed off, and `previous_t3code_thread_id` is recorded so the new session can inspect prior context via `t3_thread_read`, `hotbed memory ls --agent self`, and `hotbed agent messages`.
- **Agent-scoped memory (USE AGGRESSIVELY):** Every persistent agent has its own private memory scope (`--agent self`, or `--agent SLUG` / `#ID`). Unlike global/project memories (which are a last resort because every session pays for them), agent-scoped memories are loaded **only** for that persistent agent (up to 80 summaries / 16 KiB in its own `<your_persistent_memories>` startup section), cost other sessions nothing, and survive context compaction, restarts, and `hotbed agent takeover`. Persistent agents should use `--agent self` **aggressively** to persist architecture maps, file/symbol pointers, debugging findings, ongoing investigations, decisions, domain-specific user preferences, runbooks, and open threads:
  ```sh
  hotbed memory add --agent self --slug cladefs-gc-map \
    --summary "CladeFS snapshot GC invariants and key files: read before debugging GC leaks." \
    --body "..."
  hotbed memory ls --agent self
  hotbed memory get cladefs-gc-map          # or agent/cladefs-gc-map, agent:storage-expert/cladefs-gc-map
  hotbed memory edit ID --body "..."        # update in place, or --supersede ID
  hotbed memory archive ID                  # prune stale notes (--reason optional for agent scope)
  ```
- **Contacting a persistent agent (board-first):** Always route requests, bugs, and follow-ups to a persistent agent through the **Hotbed board first**—post (`hotbed board post -p PROJECT "@slug ..."`), create a task (`hotbed board task create -p PROJECT --for slug "..."`), or report an issue (`hotbed issue report ...`). Mentioning an active persistent agent's `@<slug>` (or targeting `--for <slug>`) on any board post, reply, task, or issue—and any new board task or `hotbed issue report` in a project with a project-scoped persistent agent—automatically wakes/notifies that agent via the bridge and `SessionEvent` while keeping work visible, deduplicated, and trackable on the board. Persistent agents themselves may still message other threads directly (`t3_thread_send`) whenever appropriate. Use direct messaging (`hotbed agent send REF "message"`, MCP `agent_send`, or `t3_thread_send`) only as a fallback when a board post does not fit.
- **Cross-project by default:** Active persistent agents are visible in every project's session briefing (capped at 40 agents / 12 KiB in startup order; `hotbed agent ls` shows all). Each active agent has a unique `slug` (auto-derived from `--name` if omitted) and unique `t3code_thread_id`.
