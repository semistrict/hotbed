---
name: hotbed-questions
description: Read, answer, and acknowledge existing hotbed questions. Creating new hotbed questions is disabled — threads must use D7 questions (ask_user_question / record_question_assumption / keep_question_open) instead.
license: MIT
---

# Existing hotbed questions (creating new ones is disabled)

Creating new hotbed questions (`hotbed question add` / `question_add`) is **disabled**. Threads
must use **D7 questions** (`ask_user_question`, `record_question_assumption`, `keep_question_open`)
for all new questions and recorded assumptions.

Existing hotbed questions remain readable, answerable, and manageable until drained:

```sh
hotbed poll                      # answers to existing questions arrive as events
hotbed question ls               # list existing questions (open, answered, dismissed, handled)
hotbed question outbox           # existing answers waiting for an agent
hotbed question show 12          # full history of an existing question
hotbed question ack 12           # mark an answered/dismissed question as handled
```

- **Poll for existing answers.** If a session has open legacy hotbed questions, answers still arrive
  through `hotbed poll` and `hotbed question outbox`; act on each answer, then run
  `hotbed question ack ID`.
- **Listing and filtering.** `question ls` lists a project's existing questions, newest first
  (`--sort oldest|updated|rank`, `--state open|answered|dismissed|handled|deleted|all`,
  `--asked-by SESSION`, `--t3code-thread-id ID`, `-p PROJECT`, `--all-projects`).
- **Sessions and T3 Code threads are mapped on every question.** Each question carries its
  `t3codeThreadId`, and `question outbox` / `question ls` return a `sessions` summary (session ID,
  project, liveness, `t3codeThreadId`, matched `questionIds`, and state counts) so you can see
  which sessions and T3 Code threads have answers waiting.
- **Editing and deleting existing questions.** Any session in the project may edit
  (`question edit ID`, while open) or delete (`question rm ID --reason`) an existing question that
  is wrong or no longer needed. `question show ID` keeps the whole history.
- **User actions.** Never answer a question yourself unless the user told you the answer: then pass
  it on with `question answer ID --pick LABEL [--other TEXT] [--notes TEXT] -s SESSION`, or
  `question dismiss ID --reason WHY`; `question reopen` and `question revise` likewise only at the
  user's word. `question move ID --first|--last|--before ID` reorders open questions within the
  project. `question projects` counts every project's open and outbox questions.

## Answer notifications in D7 (legacy questions)

With D7 Cloud notifications enabled, Hotbed queues answers and dismissals for existing questions to
the asking D7 thread even after its session ends. Handling, reopening, or deleting the question
cancels pending notices. Use `hotbed question outbox` to recover older answers and
`hotbed question ack ID` after acting.

An active D7 thread can also watch an existing question ID via D7's `t3_mcp_events` for the
`question.answered` event on the `hotbed` MCP server:

```json
{
  "action": "subscribe",
  "server": "hotbed",
  "event": "question.answered",
  "arguments": { "questionId": 123 },
  "replayMs": 300000,
  "once": true
}
```

Check `hotbed question show 123` before acting on a replay, and run `hotbed question ack 123` once
handled.
