---
name: hotbed-agents
description: Read historical Hotbed persistent-agent records, messages, and legacy agent-scoped memories (read-only). Creating, updating, messaging, or taking over Hotbed persistent agents is disabled — use Dockyard 7 persistent-agent workstreams instead.
license: MIT
---

# Persistent agents (legacy read-only)

Hotbed persistent agents have been **retired** in favor of **Dockyard 7 persistent-agent workstreams**, where each published workstream's coordinator acts as the persistent agent across every org thread and machine.

- **Use Dockyard 7 workstreams for persistent agents:** publish a workstream with `persistentAgent` (`d7_create_workstream` / `d7_update_workstream`) and assign its coordinator (`d7_set_workstream_coordinator`). Route domain tasks to a published persistent-agent workstream using `d7_suggest_task` (with `workstreamId` and `autoFileAfterMs: 0`) or `d7_add_workstream_item` (`kind: "task"`), and store private coordinator knowledge as workstream notes (`d7_add_workstream_item`, `kind: "note"`) and checkpoints (`d7_save_coordinator_state`).
- **Disabled in Hotbed:** `hotbed agent set`, `takeover`, `edit`, `archive`/`clear`, `restore`, `rm`, `move`, `send`, and creating new agent-scoped Hotbed memories (`hotbed memory add --agent ...`) are disabled and return `PLATFORM_NOT_SUPPORTED`. Session start briefings no longer inject Hotbed `<persistent_agents>` or `<your_persistent_memories>` sections.
- **Historical records remain readable:**

```sh
# Inspect historical persistent agents, details, and message logs
hotbed agent ls [--state active|archived|all] [-p PROJECT] [-q QUERY]
hotbed agent show REF
hotbed agent messages REF

# Read historical agent-scoped memories
hotbed memory ls --agent SLUG
hotbed memory get agent:SLUG/MEMORY-SLUG
```
