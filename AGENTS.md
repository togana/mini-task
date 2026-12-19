<!-- mini-task:start -->
## Task tracking

This project tracks work with `mini-task`. Do not keep task lists in markdown.

- Run `mini-task prime` at the start of a session for the workflow and project memories.
- When asked to do something, split it into tasks with `mini-task create` first, then `mini-task claim <id>` and `mini-task close <id> --reason "..."` each one.
- To work through queued tasks, repeat `mini-task ready --claim --json` until it returns null.
- Store durable project facts with `mini-task remember "..."`.
<!-- mini-task:end -->
