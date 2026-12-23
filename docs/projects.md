# Claude project statistics

**Projects** is optional. Leave `project_registry_dir` unset to keep the standard **Statistics** view. Plain Claude Code sessions in Git repositories need no issue tracker, worker launcher or extra request headers. Enabling project statistics alone leaves routing, retries, reserve access and worker starts unchanged.

## Enable a private registry

The helper needs macOS or Linux, Python 3.9 or later and Git with `rev-parse --path-format=absolute`. Run the helper and proxy as the same user. The proxy needs read access to the private registry. For a container, mount that directory read-only and use the container's absolute path in the plugin configuration. Only enable this feature on a proxy whose management users may see repository names and any worker metadata.

From the repository or an extracted release, install the helper in your own account.

```sh
mkdir -p "$HOME/.local/bin"
install -m 755 scripts/quota-project "$HOME/.local/bin/quota-project"
mkdir -p -m 700 "$HOME/.local/share/weekly-quota-router/projects"
```

Add the following under `weekly-quota-router` and reload the plugin. SQLite history must be enabled.

```yaml
project_registry_dir: ~/.local/share/weekly-quota-router/projects
```

Append a [SessionStart hook](https://code.claude.com/docs/en/hooks#sessionstart) in your personal `~/.claude/settings.json`. Preserve existing hooks and other settings. If using a custom registry, add `--registry /absolute/path` to the command.

```json
{
  "hooks": {
    "SessionStart": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "\"$HOME/.local/bin/quota-project\" register",
            "timeout": 3
          }
        ]
      }
    ]
  }
}
```

Start or resume Claude Code inside a Git repository and send a request through CLIProxyAPI. Once usage has been written, open **Projects** next to **Statistics** and choose the repository. Existing sessions without a registration need a new hook invocation. Earlier usage cannot be assigned retroactively.

Open a project to see usage by **GitHub issue** when the selected dates and filters include linked issues. Otherwise, usage is grouped by **Worker group** if available, then **Model**. Select **Projects** beside the project name to return to the list.

Reloading the dashboard in the same browser tab restores the selected project, view, grouping, filters and date range. Relative dates such as **Today** follow the current day. The browser keeps these choices in tab-scoped session storage, including the project ID and any selected account filter. The plugin reloads the data after authentication. The URL stays unchanged, including when the dashboard is embedded in the management console.

To disable collection, remove the registry setting, reload the plugin and remove only this hook. If you also scheduled `quota-issues`, stop that job to end GitHub checks for previously recorded issues. Previously recorded aggregates remain subject to normal SQLite retention.

## Pause a worker after a Claude refusal

This optional safeguard applies to a registered Claude session with a worker group. Enable the [private registry](#enable-a-private-registry) and configure [worker metadata](#other-launchers) first. Use a trusted local proxy on macOS or Linux. Both processes must run as the same user and share a writable directory on a local disk.

```sh
install -m 755 scripts/quota-review "$HOME/.local/bin/quota-review"
mkdir -p -m 700 "$HOME/.local/share/weekly-quota-router/review"
```

Set the following alongside `project_registry_dir` and reload the plugin.

```yaml
worker_review_dir: ~/.local/share/weekly-quota-router/review
```

Append these two command hooks to your personal Claude Code settings, preserving any existing entries. If you use custom paths, pass both `--registry /absolute/path` and `--directory /absolute/path` to the helper for hooks and manual commands.

```json
{
  "hooks": {
    "UserPromptSubmit": [
      {"hooks": [{"type": "command", "command": "\"$HOME/.local/bin/quota-review\" hook", "timeout": 3}]}
    ],
    "StopFailure": [
      {"hooks": [{"type": "command", "command": "\"$HOME/.local/bin/quota-review\" hook", "timeout": 3}]}
    ]
  }
}
```

Check `/hooks` in a new Claude Code session. [StopFailure](https://code.claude.com/docs/en/hooks#stopfailure) records a confirmed `reasoning_extraction` error. [UserPromptSubmit](https://code.claude.com/docs/en/hooks#userpromptsubmit) blocks further prompts for that session, including scheduled prompts delivered to the hook. The proxy also records the host's confirmed refusal and rejects matching Claude messages locally with HTTP 400 before account selection. A hold covers the worker's session and its agent suffixes across models. Other sessions, including those working on the same issue, continue normally. A 429 never creates a hold.

The proxy receives usage asynchronously. A request already in flight or sent before detection can still reach Claude. A hold leaves scheduled timers in place. Protection requires an identifiable session and access to the private directories. Use `quota-review list` for current holds. Each line contains a worker key and the available project and issue information.

Inspect the worker, cancel pending tasks and resolve the cause before lifting its hold. Never resubmit the declined request. Release only the reviewed worker, replacing `WORKER_KEY` with its full key.

```sh
"$HOME/.local/bin/quota-review" list
"$HOME/.local/bin/quota-review" reviewed WORKER_KEY
```

The command starts no work. A future scheduled task can run after release. Empty `.hold` files persist across restarts. A release leaves an empty `.reviewed` file whose timestamp prevents older proxy events from restoring the hold. The helper uses a digest of the session identifier and reads no transcript. To disable both checks, remove only these two hook entries and `worker_review_dir`, then reload. Review pending work before doing so.

**Statistics → Routing** shows the first and last decline and the number of provider attempts per model, project and issue in the selected period. Projects show the same history for their own workers. Local blocks never increment these counts. SQLite keeps this history with the other usage totals for 90 days. The report can include attempts with no worker registration.

## Names and worktrees

The helper reads the local Git origin to identify a repository across worktrees. It groups GitHub SSH and HTTPS origins under the same identity. For a repository with no recognized remote it uses the canonical Git common directory. Moving a local-only repository can therefore change its identity.

Run the following inside a repository to get the opaque project key and label without writing a registration.

```sh
"$HOME/.local/bin/quota-project" identify
```

For a custom display name add the returned `project` value as a key under `project_aliases`. Replace the placeholder with the actual 64-character lowercase hex key before reloading the configuration.

```yaml
project_aliases:
  "<project key>": Airfield Directory
```

## Optional Vendis metadata

To include Vendis groups and issue numbers, append `--vendis /absolute/path/to/main/checkout` to the hook command. This scope applies only to the named checkout and its Git worktrees. Other projects continue to register normally.

To include existing Vendis workers, preview the eligible count, then import the mappings. Use the same `--registry` option on both commands if you changed the default.

```sh
"$HOME/.local/bin/quota-project" seed --vendis "$HOME/Dev/vendis" --dry-run
"$HOME/.local/bin/quota-project" seed --vendis "$HOME/Dev/vendis"
```

The importer verifies a current Git worktree, a private worker marker and a matching version 2 reservation with a confirmed launch and an explicit session ID. This associates future usage. The count does not establish that the processes are still running. A live hook can also recognize a pending reservation with the exact session ID. A reservation alone creates no usage.

The group comes from the launch queue. An Epic worker's issue is its child task. The current reservation format omits the verified parent number and the worker tier, so the helper never infers either from a title, prompt, branch or model. An interactive session with another ID in the same worktree still belongs to the project.

Issue and parent numbers open in a new tab when the project identity matches a GitHub.com origin. Display aliases leave the links intact. Other origins show plain numbers. The plugin makes no GitHub requests.

## Other launchers

A compatible local launcher can write a private registration before the first request. Use the same project fields returned by `quota-project identify`. Create a temporary file with mode `0600` inside the user-owned `0700` registry, then publish it atomically. Use a single writer per root session and preserve existing worker fields on resume. The filename is the lowercase SHA-256 hex digest of the ASCII bytes `quota-project:v1`, one NUL byte and the lowercase canonical UUID, followed by `.json`.

```json
{
  "version": 1,
  "project": "<64 lowercase hex characters>",
  "owner": "example",
  "name": "sample",
  "group": "epic",
  "issue": 1042,
  "parent": 1000
}
```

The owner, group, issue and parent are optional. Valid groups are `epic`, `bug`, `issue`, `backlog` and `micro`. Supply a parent only alongside its verified child. Keep each registration within 2 KiB.

## GitHub titles and parent issues

In **Projects**, choose a repository and then **GitHub issue**. Select a date range to see **Est. API cost** for each issue, including closed tasks. The figures estimate the API value of recorded Claude usage at list prices. They exclude subscription fees. Only requests linked to issues when recorded can be attributed to them, for up to 90 days.

The optional helper shows a task as **#1000 › #1042** with a title below each link. A green circle with a dot marks an open issue and a purple check marks a closed one. Hover over the number for the last check time. Without a verified status the link has no icon. Each date range shows the latest known GitHub status and parent, even if an issue has since reopened or moved. A worker finishing does not by itself close the issue.

Run the updated plugin once to initialize or upgrade SQLite before installing or replacing the helper. Install the [GitHub CLI](https://cli.github.com/) and sign in to GitHub.com with read access to the selected repositories. Run the following as the owner of the private history database, replacing `owner/repo` with the actual repository.

```sh
install -m 755 scripts/quota-issues "$HOME/.local/bin/quota-issues"
"$HOME/.local/bin/quota-issues" --repo owner/repo --gh "$(command -v gh)"
```

Schedule the second command with launchd or cron every ten minutes. Use absolute paths to the helper and `gh`, and make sure the scheduled user can run `gh` without a prompt. Repeat `--repo` for additional repositories (up to eight per invocation). For a custom history path, add `--db /absolute/path/to/history.db`.

By default the helper uses `gh api graphql` only for known issues in the selected repositories. New issues and cached titles without a status are eligible immediately. After a successful check, the next check depends on the issue's latest state.

| GitHub result | Next check due |
|---|---|
| Open | After 60 minutes |
| Closed | After 48 hours |
| Missing or inaccessible | After 24 hours |

The helper fetches the direct parent alongside the child, using the child's schedule. A reopened issue returns to hourly checks once the helper sees it open. Each run processes up to 60 due issues per repository in batches of 20, starting with the earliest deadlines. Actual refresh times depend on the schedule and any backlog. Temporary failures preserve the previous result and leave the issue due for retry. A run with no due issues makes no GitHub requests.

The local `project_issues` table holds the number, title and status of each issue and its direct parent in the same repository, plus the last check time. When several tasks share an epic, Projects uses the most recently verified title and status for that parent. Hover over each link to see its own check time. Management users can see these titles, including private ones. Issue bodies, comments and credentials are excluded. Stopping the schedule stops updates. Cached records expire with the last usage record for the issue. Without a cached result the dashboard still shows the numbers supplied by the launcher.

## Project progress

To see issue and epic timelines, install the current helper as above. Sign in to GitHub CLI with read access to the repository and its project board. Add `--progress` to the scheduled command. Select the repository owner's board with `--board` and the number from the board URL. For example, for project 1 run

```sh
"$HOME/.local/bin/quota-issues" --repo owner/repo --progress --board 1 --gh "$(command -v gh)"
```

**Everyone with dashboard management access** can see titles, issue relationships, status changes and dates for the whole selected repository, including private issues unrelated to local sessions. The helper uses GitHub read queries only. It never requests issue bodies, comments or conversations. The proxy reads the cache locally.

Choose one board per repository. Changing `--board` replaces its cached timeline. Without a board number, the helper skips status changes for issues with activity on multiple boards to avoid mixing their histories.

The project must have recorded local usage in the last 90 days. The first sync discovers open issues and issues updated in the last 90 days, then follows parent and child links in the same repository. It reads earlier events for these issues so a filter such as **Yesterday** can still show a start from last month. By default a run checks up to eight batches of 25 issue histories per repository. Large repositories take several runs. Increase `--progress-batches` to process more due issues per run, up to 200 batches. The dashboard identifies partial results during the import. New issues are discovered hourly. Open and closed issues follow the refresh intervals above.

Choose **Projects → your repository → Progress**. The dates follow the browser's local calendar. The view combines all models and accounts.

| View | What it shows |
|---|---|
| Tracked work | Issues linked to retained local usage. **Worked on** counts issues with at least one successful local request during the selected period. |
| Repository | GitHub activity across the repository, including issues without local requests. |
| Open epics | Unfinished epics at the end of the period, with their direct task counts and active task links. |
| Completed epics | Epics completed during the period after their remaining tasks closed. |

**Started** counts the first move to **In progress**. **In progress** shows issues still in that state at the end of the period. **Completed** requires GitHub's completed close reason. Reopening an issue puts it back into the open work until it closes again. Dropped tasks and duplicates are separate. A missing board history leaves the start unknown. Issue creation and first observed usage are not substitutes.

GitHub's **Epic** issue type identifies epics. For untyped issues, a title starting with `EPIC:` or a top-level issue with children also qualifies. Epic timing starts with the first task in progress while it belongs to the epic and ends when the epic and its last task have closed. Counts show direct children. Nested tasks can delay completion. The dashboard warns when later changes to parent links could affect historical totals.

Elapsed time includes nights and pauses. **Issue completion time** uses completed issues with known starts. It shows the average, median, middle 50%, shortest and longest durations, and the number measured. Select **Usage → GitHub issue** to inspect API cost estimates for the selected period.

**Epic completion time** shows the median and an average weighted by completed direct sub-issues. An epic with ten completed tasks has twice the weight of an epic with five. The result is still the duration of a whole epic. Dropped tasks carry no weight.

The comparison table shows the median for locally tracked issues and for each epic size across the repository. Size counts completed direct sub-issues. Each timed epic counts once within its size group. **Measured** shows how many items contributed to each median. The epic start filter leaves the tracked issue row unchanged.

When a task has no recorded start but could have begun before the first recorded task, **All epics** shows a range. The short end uses the first confirmed task start. The long end uses the earliest possible start based on creation and parent links. A task added later cannot move a confirmed start backwards. Choose **with known starts** to exclude uncertain epics. A blank duration or a minimum marked **≥** stays out of the calculations.

Removing `--progress` from the schedule stops refreshes. The progress cache persists separately from the 90-day usage data and remains visible until removed. To remove it for a repository, stop its scheduled sync, back up the database, and run these statements on the private history database with the correct lowercase repository name.

```sql
BEGIN;
DELETE FROM project_progress WHERE project_id IN
  (SELECT project_id FROM project_progress_sync WHERE repo = 'owner/repo');
DELETE FROM project_progress_queue WHERE project_id IN
  (SELECT project_id FROM project_progress_sync WHERE repo = 'owner/repo');
DELETE FROM project_progress_sync WHERE repo = 'owner/repo';
COMMIT;
```

## Coverage and privacy

- **Unassigned** means the registry was readable and the recorded session had no matching project. Short-lived or unsupported session formats can appear here.
- **Not measured** includes usage before activation, missing registration data during a registry outage and periods with collection disabled. Start with the directory owner and permissions if coverage unexpectedly drops.
- Sessions with a known project and no worker information still contribute to the project's usage. Filters and pricing coverage affect comparisons with Claude totals in **Statistics**. Token share and API price estimates do not measure subscription quota directly.

`quota-project` uses only the hook's `cwd` and `session_id` for identification. It reads no transcripts and makes no network requests. Registry entries contain local labels, digests and optional worker metadata. The helper refreshes a matching registration on repeat events and prunes entries older than 90 days during periodic housekeeping. Losing the registry requires new registrations for future requests. Losing SQLite history loses the aggregates.
