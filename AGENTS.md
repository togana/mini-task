<!-- mini-task:start -->
## Task tracking

This project tracks work with `mini-task`. Do not keep task lists in markdown.

- Run `mini-task prime` at the start of a session for the workflow and the decisions in effect.
- When asked to do something, split it into tasks with `mini-task create` first, then `mini-task claim <id>` and `mini-task close <id> --reason "..."` each one.
- To work through queued tasks, repeat `mini-task ready --claim --json` until it returns null.
- Each time you choose between ways forward, record it then: `mini-task decide "..." --why "..." --task <id>`. Leave out `--task` for a decision on the whole project, and give it a `--key` if a later decision may replace it.
- Close a task with a reason that says what was done and why that way. `mini-task log` shows tasks and decisions as one timeline.
<!-- mini-task:end -->
