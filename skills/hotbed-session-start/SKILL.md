---
name: hotbed-session-start
description: Open every task in a git checkout with `hotbed session start`, which binds the session your hotbed commands use and lists the skills and memories that apply. Use when beginning work on a machine with the hotbed CLI installed.
license: MIT
---

# Start with `hotbed session start`

A hotbed session is the frame for a task: it binds this thread or worktree, so later `hotbed`
commands need no `-s`, and it lists, one line each, every skill (hotbed's built-in ones first,
then the project's and global ones) and every memory, each saying when it applies. Memories are
what earlier agents learned about this project and this user; you see them only through it.

1. **Before anything else, run it from the checkout:**

   ```sh
   hotbed session start
   ```

   Let its stdout reach you whole, as plain text: the listing is the point. It binds to
   `T3CODE_THREAD_ID` (or, outside T3 Code, the git worktree) and picks the project holding this
   checkout's repo; outside a checkout or when several projects hold it, name one with `-p PROJECT`.

   If it fails with `CONFLICT` naming a live session, that session is already this thread's:
   carry on in it (`hotbed session status` shows it). Pass `--replace` only to end it and begin
   fresh work.

2. **Read what applies.** For every listed skill or memory whose line bears on your task, read it
   in full: `hotbed skills get NAME`, `hotbed memory get SLUG`. Done when each such line has been
   read; the rest stay unread until their case comes up.

3. **Work in the session.** Builds, tests and dev servers go through `hotbed run`; the `hotbed`
   skill holds that loop. The session stays live while you use it and expires after an hour idle.

4. **End it** when the task is done, saving any lesson the `hotbed-memories` skill says to keep:

   ```sh
   hotbed session end
   ```
