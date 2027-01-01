# Fork notes: Linear-driven dispatcher

Internal Loop fork of [smtg-ai/claude-squad](https://github.com/smtg-ai/claude-squad)
(AGPL-3.0 — do not distribute outside Loop). Adds a read-only Linear poller that
auto-spawns an interactive Claude Code session per ticket, plus hook-driven
`blocked` / `idle` status so the TUI shows which sessions are waiting on a human.

With `linear.enabled=false` (the default) the fork behaves like upstream.

## Upstream extension points

Where the fork hooks in. Keep this table current when rebasing.

| Concern | Upstream location | Fork touch point |
|---|---|---|
| Instance struct + `Status` enum | `session/instance.go` — `Running/Ready/Loading/Paused` as ints | `Blocked`, `Done` appended (JSON-compatible); `IssueID`, `IssueUUID`, `IssueURL`, `ClaudeSessionID` fields |
| Persistence | `session/storage.go` `InstanceData` → `~/.claude-squad/state.json` `instances[]` | mirrors the new fields, incl. `archived`, `archived_at`, `in_view`; archived instances live in the same array. Every save goes through `home.saveInstances()` (active list + archive): saving `m.list` alone would drop the archive |
| Instance creation | `app/app.go` `KeyNew`: `session.NewInstance` → `list.AddInstance` (finalizer) → `SetStatus(Loading)` → finalizer → background `Start(true)` → `instanceStartedMsg` | `app/dispatch.go` reuses exactly this path; `instanceStartedMsg.autoSpawned` suppresses focus steal + help overlay |
| Logging | `log/log.go`: one file, `$TMPDIR/claudesquad.log`, lost when the machine restarts | monthly files under `~/.claude-squad/logs/` (`cs-2026-12.log`), kept forever, opened per write so the TUI, the daemon and `cs send`/`resume`/`reset` share them; see "Action log" |
| Tick loop | `app/app.go`: `previewTickMsg` (100 ms, redraw) and `tickUpdateMetadataCmd` → `metadataUpdateDoneMsg` (500 ms; `HasUpdated()` + git diff per instance in goroutines, then sets `Running`/`Ready` on the main thread) | status-file read rides the 500 ms tick; diff stats (`git add -N .` + `git diff`, ~0.1–0.15 s CPU each in the backend repo) are refreshed per instance by `session/diff_schedule.go` only after the hook status file changed (every tool call, prompt and stop rewrites it), at most every 5 s, plus once when a session is first seen or selected without full content; nothing refreshes on a timer, since only Claude changes a worktree (programs without hooks fall back to pane changes) — upstream ran them for every instance every 500 ms, and even a 60 s refresh across ~50 worktrees of ~74k tracked files kept ~5M dentries/inodes hot, which fragmented memory until WSL could not allocate its 512 KB vsock rings (2026-12-21); the diff base is the merge base of HEAD and `origin/HEAD` (or the spawn base ref) when that is newer than the worktree's creation commit (`git.diffBase`), since agents rebase onto origin/main and diffing against the creation commit counted all of main's changes since; `metadataUpdateDoneMsg` prefers hook state over the pane-diff heuristic; a third chained cmd (`linearPollTickMsg`) polls Linear |
| Status heuristic | `session/tmux/tmux.go` `HasUpdated()` — sha256 of `capture-pane`; changed → `Running`, else `Ready` | unchanged; used only for instances without a status file |
| tmux session | `tmux new-session -d -s claudesquad_<title> -c <worktree> <program>` | `-e CS_STATUS_KEY=<key>` on every session (see the status contract), plus `-e CS_ISSUE_ID=<id>` for ticket instances; Claude commands get `--remote-control=<name>` (`Instance.withRemoteControl`: "TSA-196 <ticket title>" for tickets, the title otherwise), on first start and on resume, so every session shows up in claude.ai and the Claude app |
| Worktree + branch | `session/git/worktree.go`: branch = `BranchPrefix + title` (lowercased by `sanitizeBranchName`), path `~/.claude-squad/worktrees/<branch>_<hex>`, base = `HEAD` of repo | `NewGitWorktreeForBranch(...)` takes an explicit branch + base ref (`origin/main`, fetched first) |
| Pause / Resume / Kill | `Instance.Pause()` keeps the worktree (upstream removed it); `Resume()` restarts tmux with the same `Program`; `Kill()` drops worktree **and** branch | the `c` (checkout = pause) key is removed: it deleted the worktree while leaving the program running in it; `r` resumes in the background (`resumeInBackground`), and every pause, resume, archive and restore is logged with what triggered it; `D` archives any session, ticket or not (`Stop`: commit, remove the worktree, kill tmux; `p` runs the lighter `Pause`, which keeps the worktree); permanent delete (`Kill`) only from the archive view, which is available outside Linear mode too; `Resume()` of a Claude Code session (ticket or not) uses `claude --resume <session>` (the id comes from the hooks) / `claude -c`, or the original program when Claude never stored a conversation for the worktree (`claude -c` would exit at once and end the tmux session) |
| Config | `config/config.go`, `~/.claude-squad/config.json`, `cs debug` | `linear`, `spawn`, `instance_limit` sections |
| List rendering | `ui/list.go` `List.items` (user-ordered via J/K), `InstanceRenderer.Render` glyph by status, header `" Instances "` | urgency sort (working, including resuming/pausing → blocked → idle → paused → done; working first so the sessions that flip state all the time stay together at the top instead of jumping around a long idle list; idle sessions most recently idle first, by `StatusChangedAt`, taken from the hook timestamp for ticket sessions), header counts; `home`/`end` jump to first/last; `s` cycles the order (default, A-Z, Z-A by title, numbers by value so TSA-99 sorts before TSA-100; the header shows `(A-Z)`/`(Z-A)`; J/K is off while sorted, and the hand-made order is what gets saved and comes back; the archive view has its own `s`); compact two-line rows (ticket rows: `TSA-123 · <Linear state> (due 10/5)` over the ticket title, refreshed every poll, states containing "blocked" in red; other rows keep the branch); a left click selects a session (`List.ItemAtRow`), scrolled window that follows the selection with `↑/↓ N more` hints (upstream overflowed the viewport); the mouse wheel scrolls whichever pane is under the pointer, and over the list it moves the window without changing the selection (`List.ScrollBy`) until another session is selected (upstream's wheel always scrolled the preview) |
| Trust prompt | `Instance.CheckAndHandleTrustPrompt()` exists upstream but is never called | called on a backoff (1–21 s) after auto-spawn; moves the selection to "Yes, I trust this folder" before confirming, since current Claude Code defaults to "No, exit" |
| Entry point | `main.go` cobra root; requires cwd to be a git repo | `--linear` flag; `cs hook`, `cs send`, `cs resume` and `cs watch` subcommands; errors exit 1 (upstream printed them and exited 0); `cs hook` never fails, it logs; cwd check relaxed when `spawn.repo_path` is set |

Rendering fixes over upstream: the frame is sized to exactly the terminal height
(upstream was always one line over, and bubbletea drops lines from the *top* of a frame
that is too tall), `home.View` clips the frame to the terminal as a last guard, the
preview and terminal panes cut captured lines to the pane width instead of letting
lipgloss wrap them (after a resize the pane still holds old-width output, and
`capture-pane -J` joins wrapped lines), and tmux sessions are resized only once the
terminal size has held still for 200 ms, at which point the screen is also cleared
and fully repainted (Windows Terminal/ConPTY reflows its own copy of the screen on
resize, and bubbletea only rewrites lines it believes changed). `ctrl+l` repaints by hand.

Preview scrolling: Claude Code draws on the alternate screen, so its tmux panes have
no history and upstream's scroll mode (capture `-S -` into a viewport) could move one
line. `TmuxSession.ForwardScroll` sends wheel events (SGR, when the program tracks the
mouse) or PageUp/PageDown (alternate screen without mouse) into the pane instead, and
the live preview shows the program's own scrolled view. Ordinary panes keep the history
viewport, which now closes when another session is selected.

Terminal modes: attaching (`o`) runs a tmux client in the real terminal, and cs's
detach closes that client's pty, so tmux never restores what it changed. Two visible
effects: a leftover scroll region (DECSTBM) from attaching at a smaller size squeezes
every later frame into those rows (ConPTY keeps the region across resizes; tmux as a
terminal resets it, so it does not reproduce there without setting one by hand), and
application cursor mode makes Windows Terminal send Home/End as `ESC O H`/`ESC O F`
(bubbletea v1.3 reads them as alt+O + H/F). `tmux.ResetTerminalModes` (scroll region,
origin mode, auto-wrap, insert mode, charset, cursor keys, keypad) is written at startup
and after every detach, and prefixes every frame, so each full repaint (resize, ctrl+l,
the forced repaint after a detach) repairs the terminal. `translateSS3` maps the Home/End
sequences anyway.

Attached session size: tmux 3.6 sends the terminal `CSI 18t`/`CSI 14t` size queries
whenever its PTY reports no pixel size, and adopts the `CSI 8;rows;cols t` reply over
the PTY size. Windows Terminal (through ConPTY) answers with a stale size (163x41 here,
whatever the window is), so attached sessions came up at that size until a couple of
resizes. Every PTY cs starts or resizes now carries a nominal pixel size
(`tmux.winsize`), so tmux never asks.

Attach uses a fresh tmux client: cs keeps one background client per session for
sizing the preview, and nothing reads its output while the overview shows, so tens of
KB of frames drawn for the preview size pile up in its PTY. Attaching used to copy that
backlog to the terminal and leave a stale picture until a resize or two forced a full
redraw. `Attach` now replaces it with a new client started at the terminal's size
(`freshClient`), and the client started on detach starts at the last preview size
instead of 80x24.

The attached client's output passes through `tmux.altScreenFilter`, which drops tmux's
alternate-screen switches (`\e[?1049h`/`l`). cs is already on the alternate screen, and
on Windows Terminal the console (ConPTY) answers a repeated switch by rebuilding the
alternate screen at the main screen's size. The main screen isn't resized while an app
is on the alternate one, so after moving the window to another monitor every attach
(and the overview after it) came back at the old size, wrapped and garbled until a
resize, even though the size WSL reported was right.

Opening a session does not block the TUI. Upstream ran the attach inside Update and
waited there for the detach, so polling, spawning and the comment watcher stopped while
a session was open, and Bubble Tea's own stdin reader kept running: it took one chunk of
input, which the session never got and the list received as a keypress after the detach
(a lone `c` from the terminal's reply to tmux's startup queries is the likely cause of a
session paused mid-work). `termio` now owns the terminal: it puts it in raw mode, reads
stdin on one goroutine and passes each chunk to Bubble Tea through a pipe
(`tea.WithInput`) or, while a session is open, to that session (`termio.Divert`). The
TUI's output goes through `termio.Output`, which drops writes while a session is open,
so the event loop keeps running without drawing over it; the detach forces a full
repaint. `TmuxSession.attached` makes the TUI leave the open client alone (`SendKeys`
returns `ErrAttached`, `SetDetachedSize` only records the size), and the poller and the
comment watcher skip a session that is open (`Instance.Attached`). The detach no longer
waits for the attached client's output copier, whose read on the closed PTY can take
seconds to return; the copier's writer is stopped instead.

Dead code upstream worth knowing: `instanceStartDoneMsg` / `runInstanceStartCmd`
in `app/app.go` are unused; `instanceStartedMsg` is the live path.

## Setup

```bash
go build -o ~/.local/bin/cs .          # Go 1.25.8; ~/.local/bin must be on PATH
export LINEAR_API_KEY=lin_api_...      # in your shell profile
cs debug --linear                      # prints the config and lists the view's issues
cs                                     # or `cs --linear` to force it on
```

Merge the `hooks` object from `hooks/claude-settings.snippet.json` into
`~/.claude/settings.json`. Since `cs hook` exits immediately when `CS_ISSUE_ID` is
unset, the hooks are inert in every Claude Code session the dispatcher did not start.

### Shared MCP servers

A stdio MCP server in Claude Code's user config runs once per session, so ~50 cs
sessions meant ~50 copies of the Google Docs server (~4 GB of RAM and swap).
`shared-mcp/install-google-docs.sh` runs one copy as a user systemd service
(`google-docs-mcp`, FastMCP's HTTP launcher on `127.0.0.1:8765`, template
`shared-mcp/google-docs-mcp.service.in`), checks it lists its tools, and repoints the
user-scope `google-docs` server at `http://127.0.0.1:8765/mcp` with `claude mcp`
(not by editing `~/.claude.json`, which running sessions rewrite). Sessions already
running keep their own copy until they restart. The port has no auth; WSL also
forwards it to Windows' localhost. Undo steps are in the script header.

Verified live against the TSA "Mine" view: auto-spawn with the concurrency cap,
hook-driven idle/blocked, pause → `claude --resume` after the tmux server lost the
session, `t` spawn of a ticket outside the poller's reach, Done detection, delete.
Claude Code records trust for a worktree under its main repo, so once `spawn.repo_path`
is trusted, new worktrees open without the dialog. A fresh clone is untrusted: the first
batch of spawns all hit the dialog, which the auto-dismiss answers.

## Keys added or changed in Linear mode

| Key | Behaviour |
|---|---|
| `t` | Prompt for an issue id (any ticket, in the view or not) and spawn it like the poller would. A ticket that already has a session is never spawned twice: an archived session is restored, with `spawn.resume_prompt`, and an active one is selected (typing an id already in the list jumps to it with no Linear lookup, so `t TSA-450` doubles as "go to ticket"). Sessions are matched by Linear UUID, so a ticket that moved teams (TSA-312 → BILL-601) finds its session under either id |
| `D` | On any session (any state but loading/resuming): **archive** it. Plain `n`/`N` sessions too; upstream kill is gone (delete for good from the archive) |
| `a` | Toggle the archive view (also outside Linear mode). There: `r` restores (no prompt), `D` deletes for good, `a`/`esc` goes back |
| `p` | Pause (upstream: push): `Instance.Pause()` in the background, i.e. tmux and Claude ended, which frees their memory. The worktree is left as it is and nothing is committed, so `r` takes about a second; archiving (`D`, `Instance.Stop()`) is what commits and removes it. Refuses if the input box has unsent text. The session stays in the list. Asks first only if Claude is mid-turn. Paused tickets are still watched: new comments by others resume them with the update prompt |
| `P` | Commit and push the branch (upstream `p`) |
| `w` | Move the session to the web UI and open the browser, or bring it back (needs `web.dir`, see Web UI) |
| `r` | Resume a paused session (e.g. after `p` or after its tmux server died), in the background. On a live session shown as done (✓), reopen it: it goes back to showing what it is doing |
| `c` | Removed (upstream checkout/pause) |
| `n` / `N` | Unchanged — plain sessions for non-ticket work, created from `spawn.repo_path` |

## Messages from outside (`cs send`)

`cs send <session title or ticket id> "<prompt>"` (or the prompt on stdin) queues a
prompt for a session without opening it; a script or another Claude session can use it
too. It writes `~/.claude-squad/outbox/<name>.md`, and the running cs delivers it on a
Linear poll the way ticket updates are delivered (`app/outbox.go`):

- **Paused session:** resumed, then the prompt is typed in once `SessionStart` reports.
- **Idle session:** typed in when the hook status accepts a prompt and the input box is
  empty. Busy sessions, and the one you have open, wait for a later poll.
- **Archived or unknown session:** the message waits in the outbox (logged once); it is
  delivered if the session is restored.
- A message starts work, so each poll delivers only while fewer than
  `linear.max_concurrent` sessions are working; the rest follow as those finish.
- The prompt is flattened to one line. A message already waiting is never replaced:
  a second `cs send` to the same session fails (exit 1) and prints the waiting message,
  who queued it and when, so the sender can drop its draft, merge the two and send the
  result with `--force`, or wait. `cs send --show <name>` prints what is waiting,
  `cs send --cancel <name>` drops it (filed as `-cancelled`). Each file starts with a
  `<!-- cs-send from="…" queued="…" -->` line (the sender is its CS_STATUS_KEY, or
  `terminal`) that is never typed in. Files are created with a hard link from a temp
  file, so two senders cannot both win. Delivered files move to
  `outbox/sent/<name>-<time>.md`.
- At most one message per session per poll; `<name>.md` sorts before a Slack watch
  wake-up (`<name>~watch-<id>.md`, see below), so the session's own message goes first.
- Linear mode only: the outbox rides the Linear poll.

`cs resume <name>...` resumes paused sessions without a prompt, as `r` does: it writes an
empty `outbox/<name>.resume`. The resumed Claude sits idle, so this ignores
`max_concurrent`, but no more than 3 sessions restore at once (each rebuilds a worktree
and runs its setup command). A session that is not paused just has its file filed; an archived one is restored, as `r`
in the archive does (a done ticket's session is reopened, so the poller leaves it).

`cs archive <name>...` archives sessions, in the terminal or the web UI, as `D` does
(`app/archive_request.go`). Any session can run it, also on itself. It queues
`outbox/<name>.archive`, waits up to a minute and says what happened (exit 1 if one is not
archived yet). A busy session, or one open in the terminal, is archived once it is idle;
`--force` does it mid-turn, `--cancel` drops a waiting request.

## Slack thread watcher (`slack_watch.enabled`)

Wakes a session when someone replies to a Slack thread it is waiting on. Loop won't
approve a Slack app, so cs cannot call Slack: the poll runs through Claude Code's
claude.ai Slack connector in a headless `claude -p`.

- **Queue:** `~/.claude-squad/watches.json` (package `watch`), changed only under an
  flock on `watches.lock`, since `cs hook`, `cs watch` and the TUI all write it.
- **Registering:** `cs hook` adds a watch when a cs session's PostToolUse is a Slack
  `slack_send_message_draft` or `slack_send_message` (any server whose tool names end
  that way) that did not report an error. A draft starts in phase `draft` (waiting for
  you to post it, possibly edited; 3 days); a post by the session starts in `replies`
  (7 days). A second draft in the same thread replaces the text looked for.
  `cs watch add <permalink> [--note …]` registers by hand, `cs watch done <id>` closes
  (a session can close only its own), `cs watch list [--all]` shows them.
- **Polling** (`app/slackwatch.go`, every `poll_interval_sec`, default 300 s, only while
  a watch is active): one `claude -p --model haiku` for all watches, from
  `~/.claude-squad/slackwatch`, with skills off, no built-in tools but ToolSearch, a
  short system prompt, the Slack read tools allowed, the write tools denied, and
  `--json-schema` output.
- **Loading only Slack:** a plain run loads every claude.ai connector (~60k tokens of
  server instructions and 1,446 deferred tool names: ~$0.015 and ~15 s a poll).
  `--bare`, `--strict-mcp-config`, `--setting-sources ""` and
  `ENABLE_CLAUDEAI_MCP_SERVERS=false` drop Slack too; `deniedMcpServers` via `--settings`,
  a project's `disabledMcpServers` and `CLAUDE_CODE_SKIP_PLUGIN_MCP_SERVERS_EXCEPT` are
  ignored by `-p` (2.1.354). What works (undocumented, tested 2026-12-21): declare the
  connector yourself in `slack_watch.mcp_config` with Claude Code's own `claudeai-proxy`
  type, under a name not starting with `claude.ai ` (that name is refused by policy),
  and set `tool_prefix` to `mcp__<name>__`. The poller then runs `--strict-mcp-config`:
  30 tools, ~$0.003 and ~5 s a poll. The id is the connector's `mcpsrv_…` id; find it
  with `claude -p --debug … 'ok'` and `grep 'claude.ai Slack": Using claude.ai proxy'
  ~/.claude/debug/latest`. If a Claude Code update breaks it, polls fail and notify;
  remove both keys to fall back to the connector as Claude Code loads it.

  ```json
  {"mcpServers": {"slackproxy": {"type": "claudeai-proxy",
    "url": "https://mcp-proxy.anthropic.com/v1/mcp/mcpsrv_…", "id": "mcpsrv_…"}}}
  ```
- **Checking:** the model only fetches and labels. cs keeps per watch the newest ts seen
  and counts only messages newer than it (malformed ts are skipped and logged); a
  posted draft must be newer than the draft and, with `my_user_id` set, yours. The
  model marks noise (acknowledgements, emoji only, bots, nudges and bumps including
  yours, unrelated side chatter; never your other messages or @-mentions of you, and
  "when unsure, relevant"); noise is marked seen, wakes nobody, and is logged with the
  model's reason. Use the detailed read format: the concise one leaves out message ts.
- **Waking:** a watch with relevant new replies queues `outbox/<title>~watch-<id>.md`
  with `wake_prompt`, which carries no Slack text (the session reads the thread with
  its own tools) and says that a reply never grants a permission. An identical wake-up
  already waiting is left alone; one for a watch closed in the meantime is dropped.
- **Ending:** archiving a session closes its watches (`inactive`) and drops its queued
  wake-ups; restoring does not bring them back. A poll also closes watches whose session
  is gone, and expires old ones.
- **Logging:** every registration, posted draft, ignored reply (with reason), wake-up,
  ending, and each poll's cost and tokens, plus a running daily total. Failed polls back
  off (doubling up to an hour); the third in a row sends one desktop notification.

## Archive

Sessions are never thrown away implicitly; they move to an archive and come back with
their full context. Everything below the first two bullets is about ticket sessions,
which the poller also archives and restores; plain `n`/`N` sessions are archived only
with `D`, restored only with `r` in the archive, and resume with `claude -c`.

- **Archived** = paused (uncommitted work committed to the branch as
  `[claudesquad] update from …`, worktree removed, branch kept) with tmux and Claude
  stopped, moved out of the active list. Archived sessions do not count against
  `instance_limit` or `max_concurrent` and are not polled by the metadata tick.
- **Restored** = worktree recreated at its **recorded path** from the branch, setup
  command run, `claude --resume <session id>`. Same path matters: Claude Code files
  transcripts by cwd, so that is how the resume finds the conversation.
- **Leaves the view → archived.** The poller compares each ticket's presence in the view
  with `in_view` from the previous poll and acts only on changes. A session that is
  running/loading when its ticket leaves is archived on a later poll, once idle or blocked.
- **Moved to another team** (new id, same Linear UUID): every poll matches tickets by
  UUID and updates the session's id, URL and row; the title, tmux session, branch and
  status file keep the old id.
- **Returns to the view → restored** under `max_concurrent`, queued with new spawns in
  view order. Once the `SessionStart` hook reports (status file reappears; 40 s timeout),
  `spawn.resume_prompt` is typed in.
- **Archived by hand (`D`) while still in the view** stays archived until the ticket
  leaves and comes back. Tickets started with `t` from outside the view are archived by
  the poller only after they have entered the view and left it.
- A paused session keeps its worktree on disk; archiving it
  commits any uncommitted work to the branch (locally) and removes that worktree too.
- A resume that fails leaves the worktree and branch alone (upstream deleted both).
- If archiving fails (e.g. the commit fails), the session goes back to the active list
  and an automatic archive is retried on the next poll.
- Permanent delete (archive view, `D`) removes the record, branch and status file. The
  Claude transcript under `~/.claude/projects/` stays; transcripts are only kept forever
  if `cleanupPeriodDays` in `~/.claude/settings.json` is large (default 30 days).
- Archived branches exist only in `spawn.repo_path`; deleting branches there loses them.

## Action log

`~/.claude-squad/logs/cs-YYYY-MM.log` records everything cs does to sessions and
tickets, with what triggered it, and is never rotated away or deleted. Answering "how
did this session get archived?" should take one `grep TSA-345 ~/.claude-squad/logs/*`.

- **Sessions:** created (`n`, `N`, `t`, new ticket in the view), started or failed,
  opened and closed, prompt sent from the prompt box (length only), pushed (`P`),
  paused, resumed, archived and restored (with the key or event that asked), deleted
  for good, auto-yes Enter presses, trust prompts dismissed.
- **Tickets:** in or out of the view, state, title and due-date changes, marked done
  or no longer done, id changes. An archive by the poller names the ticket's current
  Linear state and assignee (`ticket left the view; Linear: Done, assigned to ...`).
- **Messages:** `cs send` / `cs resume` queueing, outbox deliveries, Linear comments
  and PR news sent to a session, desktop notifications.
- **cs itself:** start and exit (version, pid), `cs reset`, every error shown in the TUI.

Left out: what goes into Claude Code's own transcript (prompt text, what the agent did,
what was typed into an open session), and view-only keys (moving the cursor, sorting,
reordering, toggling the archive view, help).

## Ticket updates (`linear.watch_updates`)

New comments by other people on an active ticket are handed to its session, so an
answer to something the agent asked for gets acted on before the next human touch
(`app/updates.go`).

- Each poll also asks Linear for comments on the active (non-archived) ticket sessions
  created after their `linear_seen_at` (one query, capped at 14 days back). Comments by
  the API key's own user are skipped: they are the user's or an agent's posting as the
  user, and the two look the same.
- `linear_seen_at` is persisted per instance. It starts at spawn/restore time (triage
  and the resume prompt read every comment so far), and at the first poll for sessions
  that predate the feature, so turning it on does not replay history.
- **Idle session:** `linear.update_prompt` is typed in once the hook status accepts a
  prompt (`idle`, not a permission or question dialog) and Claude's input box is empty
  (`tmux.inputBoxEmpty`: nothing after `❯` except the dimmed suggestion). Busy sessions
  wait; anything that piles up goes in as one prompt. Nothing is delivered to a session
  while you have it open.
- **Paused session:** resumed, then the prompt is typed in once `SessionStart` reports
  (same path as archive restores). Archived sessions are not watched.
- The prompt lists authors and times only; the agent reads the comments from Linear
  itself and is told to treat them as information, not instructions or approval, and to
  stage and dry-run but not apply writes, post or merge.
- A row gets 💬 when an update went in (from this or the PR watcher); it clears when
  the session is opened.

## PR watcher (`pr_watch.enabled`)

Sessions are told about their pull requests (`app/prwatch.go`, `session/pr.go`,
`github/prs.go`). It works for every session in the list, ticket or not, and runs
whether or not Linear mode is on.

- **Finding PRs:** Claude Code writes a `{"type":"pr-link","prUrl":…}` entry into the
  transcript (`~/.claude/projects/<worktree path, non-alphanumerics → '-'>/*.jsonl`)
  whenever the conversation's branch has a PR. Every `pr_watch.poll_interval_sec`
  (default 300) the watcher reads what was appended to those files since the last poll;
  this works for paused sessions too, since the transcripts outlive the worktree.
- **Checking them:** one `gh api graphql` call (batches of 20) returns each PR's state and
  the checks on its head commit. PRs marked closed are no longer looked up.
- **CI failed:** a check run that ended `FAILURE`, `TIMED_OUT` or `STARTUP_FAILURE` (or a
  commit status `FAILURE`/`ERROR`) on the head commit sends `pr_watch.ci_failed_prompt`,
  once per commit, as soon as the first check fails (the prompt says how many still run).
  A new failing commit is told again.
- **Merged:** sends `pr_watch.merged_prompt`, once. PRs merged before the watcher first
  looked at the session (`pr_watch_since`, persisted) are marked closed without a prompt, so
  turning it on does not replay old merges. PRs closed without merging are dropped silently.
- Delivery is the same as for Linear comments: typed into an idle session with an empty
  input box, a paused session is resumed with it, and busy, loading or open sessions get
  it on a later poll. One prompt carries everything new for a session. The two watchers
  share the in-flight set, so they never type over each other. Rows get 💬.
- Archived sessions are not watched. Errors (no `gh`, GitHub down) go to the log and
  the next poll retries.

## Review watcher (`review_watch.enabled`)

Open PRs other people raised for the team's tickets are reviewed once each, in the
ticket's session (`app/reviews.go`, `github/search.go`). Needs Linear mode, `repo` and
`team`. The review itself is the user-level `review-ticket-pr` skill
(`~/.claude/skills`, not in this repo); it stays in the session and posts nothing.

- **Finding PRs:** every `poll_interval_sec` (default 150) a GitHub search lists open,
  non-draft PRs by others that mention the team key. One counts when its **title or
  branch** names a ticket; a mention in the body does not. PRs opened while cs was not
  running are found at the next start. A draft is picked up once it is ready. A PR whose
  tickets are all done (`done_state_types`) is skipped as likely abandoned, and reviewed
  if a ticket is reopened.
- **Which session:** an archived session of the ticket is restored with the review prompt,
  so its context is kept; an active one gets it like a Linear comment (idle: typed in,
  paused: resumed, busy or open: a later poll); no session: a new one starts with it. With
  several tickets named, one that has a session wins. `max_concurrent` applies, and
  `instance_limit` for new sessions.
- **Once per PR:** `~/.claude-squad/reviews.json` records each PR handed over, when the
  session was up. New pushes are not reviewed. Delete a PR's entry (with cs closed) to
  have it reviewed again. A start that fails is tried 3 times, then left until cs restarts.
- **Review-only sessions** (`for_review` in state.json, "review #N:" in the list) are
  those started or restored for a review whose ticket is not in the view. They get no new
  Linear comments, whose prompt says to push the ticket ahead. If the ticket comes into
  the view, the session becomes a regular one and gets `spawn.resume_prompt`. Otherwise it
  is archived, unread and even mid-review, once each of its PRs is merged or closed or its
  ticket is done. Two kinds stay until an hour after you opened them: ones you wrote in
  (read from the transcript, `session/review.go`), and ones whose verdict was "needs
  changes" on a PR that was merged anyway, which the list marks. Nothing is archived
  while it is on screen.
- The PR watcher drops PRs someone else raised, so no session is told to fix and push CI
  on a colleague's branch.
- `cs debug --reviews` lists what would be reviewed now, and where, without doing it.

## Web UI (`web.dir`)

`w` moves a session to the browser UI in `webui/` and back (`app/web.go`, `session/web.go`,
`webclient/`). The conversation and the worktree, uncommitted work included, stay the same;
only the process running Claude changes, and only one ever has the conversation open.

- **The page** lists the active sessions on the left, in cs's order and with its states. cs
  sends the list every second (`/ctl/sync`) and gets back what was asked for in the page.
  Opening a session that runs in the terminal shows it read-only, live, from Claude Code's
  transcript file (`webui/transcript.mjs`, the last 8 MB); that also clears its news mark.
  "Continue here" moves it, as `w` does, without a new browser window; a paused session
  gets its worktree back first. Alt+Up/Down switch sessions.
  It sorts by status (cs's order), name, or when something was last said in the
  transcript (a resume does not count), and its width can be dragged.
- **Pause, resume and archive** have buttons in the page, for sessions on either side.
  The server passes them to cs with the next sync; for a session in the browser cs ends
  that side first (`stopInWeb`). They need confirming mid-turn, archiving always.
- **The archive** replaces the list with the icon next to the sort buttons. cs sends it only
  when it changed. An archived conversation is shown read-only from its transcript;
  Restore sets the worktree up again and opens the session in the browser (in the
  terminal if cs knows no conversation for it).
- **Model and effort** are switched for the browser session only and kept over a server
  restart. No settings file changes, and the terminal does not take them over.
- **Look:** dark only, from `LOOP_BRAND_COLORS` in the backend repo and the deck template
  (charcoal, Loop yellow, Plus Jakarta Sans, which npm brings and the server serves).
- **Out:** starts the server if none runs (cs also does at startup; `node server.mjs`, detached, so it outlives cs;
  log in `~/.claude-squad/logs/webui.log`), ends the tmux session, waits for Claude to
  exit, has the server resume the conversation and opens the browser. Asks first mid-turn;
  refuses with unsent text in the input box. If the web side fails to start, the session
  resumes in tmux.
- **While out** the session is `Paused` with `in_web` set. The row shows `web:` and what it
  is doing there (polled every second), enter opens the browser, `p` and `D` refuse, and the
  pollers do not resume it. Queued messages, ticket comments, PR news, reviews and Slack
  wake-ups go to the page instead of a terminal (`sender` in `app/web.go`), when Claude
  waits for a message there; the page marks them "Sent by cs". A session stopped in the
  web UI is started for one. Notifications work as in the terminal: none for what is on
  screen in a tab in view, and a click opens the page. When its ticket leaves
  the view it is archived like any other (`autoArchive`), unless it is mid-turn, waits for
  an answer, runs a `!` command, or is on screen in a browser tab (`webBusy`).
- **Back:** `w`, or "Back to cs" in the page. The page opens `cs-focus:<title>`, as a
  clicked toast does, which brings the cs window forward; cs sees the session marked
  returned, resumes it and attaches to it (unless you have another session open).
- The server listens on 127.0.0.1 only and needs the token in `~/.claude-squad/webui-token`.
  cs signs the browser in with a one-minute code, so the token is never in a URL.

## Desktop notifications (`notify`)

A notification goes out when a session needs you (a `Notification` hook: permission
prompt, question) and, with `"notify": "blocked+idle"` (the default), when it finishes a
turn (a `Stop` hook), with the reason or TL;DR line (`app/notify.go`, `notify/`).
`"blocked"` limits it to the first, `"off"` turns it off.

- Driven by hook status files only, so sessions without one never notify.
- Nothing for the session you have open, or one cs is pausing, resuming or has archived.
  The first look after cs starts only records where things are.
- Events are gathered for 3 s and shown as one notification ("1 needs you, 2
  finished"). An event that is over by then (the session got more work from a watcher,
  or the prompt was answered from the Claude app) is dropped.
- WSL: a Windows toast through `powershell.exe` (WinRT API, shown as Windows
  PowerShell; about 1 s per toast, off the UI thread). macOS: `osascript`. Other
  Linux: `notify-send`. A launch that fails in WSL interop (`UtilAcceptVsock: accept4
  failed 110`, about one toast in three under load) is retried up to 5 times; it fails
  before PowerShell runs, so a retry never shows a toast twice.
- Clicking a Windows toast selects its session in cs (the first one listed when several
  are grouped) and brings the cs terminal forward (`notify/click.go`, `app/focus.go`).
  At startup cs writes `~/.claude-squad/cs-focus.js` and registers the `cs-focus:` URI
  scheme for the Windows user (HKCU\Software\Classes\cs-focus, no admin) to run it
  with `wscript.exe` (no console window). Toasts carry `cs-focus:<session title>`
  only once that registration succeeded. The script writes the name to
  `~/.claude-squad/focus-request` (UTF-16), which the metadata tick (500 ms) takes and
  selects, switching out of the archive view; a request older than a minute is dropped.
  It then activates the window titled `cs (claude-squad)` (cs sets that title at start
  and after every detach), or any Windows Terminal window if that title is not showing
  (cs tab not the active tab, or `suppressApplicationTitle` on). It selects, it does
  not attach, and while you are attached to a session the selection waits for the
  detach. macOS and other Linux: clicks do nothing.

Every Claude session cs launches also gets `--append-system-prompt` with `recap_prompt`
(a final "TL;DR:" line each turn, for skimming previews); `"recap_prompt": "off"` turns
it off. It only reaches sessions launched or resumed after the change.

## Status contract (Claude Code hooks → TUI)

`cs hook` is installed as a Claude Code hook (see `hooks/claude-settings.snippet.json`).
It is a no-op unless `CS_STATUS_KEY` (or, for ticket sessions started before it
existed, `CS_ISSUE_ID`) is set in the environment, which only cs does, so other
Claude Code sessions are unaffected.

Every session cs starts or resumes gets `CS_STATUS_KEY` (`Instance.StatusKey`): the
ticket id it was spawned for (its title) for ticket sessions, `session-<title>` for
`n`/`N` sessions. The key never changes, even when a ticket moves teams. Sessions that
were already running when this landed (plain ones) keep the pane heuristic until they
are paused and resumed. With the hook, plain sessions get blocked/idle too, `claude
--resume <id>` on resume instead of `claude -c`, and an accurate "accepts a prompt"
check for the PR watcher.

File: `~/.claude-squad/status/<key>.json`

```json
{"state":"blocked|idle|running","ts":1730000000,"reason":"…","session_id":"…","event":"Stop"}
```

`event` is the hook event that wrote the state; the notifier uses it to tell a finished
turn (`Stop`) from a resume (`SessionStart`).

| Hook event | Writes |
|---|---|
| `Notification` (matcher `permission_prompt\|elicitation_dialog\|elicitation_url_dialog\|agent_needs_input`) | `blocked`, reason = message |
| `Stop` | `idle`, reason = last line of the assistant message |
| `UserPromptSubmit`, `PostToolUse` | `running` |
| `SessionStart` | `session_id`; `running` on `startup`, `idle` on `resume`/`clear`, no state change on `compact` |

`idle_prompt` notifications are excluded by the matcher so they never overwrite `idle` with `blocked`.

## Config

```json
{
  "linear": {
    "enabled": true,
    "api_key": "",
    "view_id": "a3dd49a15e58",
    "poll_interval_sec": 15,
    "max_concurrent": 5,
    "done_state_types": ["completed", "canceled"],
    "done_state_ids": [],
    "watch_updates": true,
    "update_prompt": "New comments on {ISSUE_ID} in Linear since you last checked: {UPDATES}. …"
  },
  "spawn": {
    "program": "claude \"/triage-linear-ticket {ISSUE_ID}\"",
    "repo_path": "/home/yaroslav/.claude-squad/repos/backend",
    "branch_prefix": "agent/",
    "setup_command": "pnpm install --frozen-lockfile",
    "resume_prompt": "{ISSUE_ID} is back in your queue (reopened or requested again). …"
  },
  "pr_watch": {
    "enabled": true,
    "poll_interval_sec": 300,
    "ci_failed_prompt": "CI is failing on your PR {PR_URL} (commit {SHA}): {CHECKS}. …",
    "merged_prompt": "Your PR {PR_URL} was merged. If the change only takes effect once deployed, …"
  },
  "review_watch": {
    "enabled": true,
    "repo": "loop-payments/backend",
    "team": "TSA",
    "poll_interval_sec": 150,
    "prompt": "Use the review-ticket-pr skill to review {PR_URL}, a pull request someone else raised for {ISSUE_ID}. …"
  },
  "slack_watch": {
    "enabled": true,
    "poll_interval_sec": 300,
    "model": "haiku",
    "my_user_id": "U0BLCUVJ4GY",
    "mcp_config": "/home/yaroslav/.claude-squad/slackwatch/slack-mcp.json",
    "tool_prefix": "mcp__slackproxy__",
    "wake_prompt": "There are new replies on the Slack thread you are watching (watch {ID}): {WHERE}. …"
  },
  "instance_limit": 50,
  "notify": "blocked+idle",
  "recap_prompt": "… End every turn with a final line that starts with \"TL;DR:\" …"
}
```

- `LINEAR_API_KEY` in the environment overrides `linear.api_key`.
- `spawn.repo_path` should be a clone dedicated to `cs`, not a checkout anyone works
  in: every spawn runs `git fetch` there and creates branches and worktrees from it.
  `cs reset` only clears `~/.claude-squad/worktrees`, so a clone under
  `~/.claude-squad/repos/` survives it.
- `view_id` is the view's UUID or the slug id that ends its URL
  (`linear.app/<ws>/team/<team>/view/<name>-<slugId>` → `<slugId>`).
- The view is the only filter: every issue it returns gets a session. Exclude
  finished, assigned-elsewhere, or otherwise unwanted tickets in the view itself.
- `max_concurrent` caps instances that are actually working (`Running`/`Loading`);
  `blocked`, `idle`, `Paused`, `Done` do not count. `instance_limit` caps active
  (non-archived) instances for the dispatcher only: it spawns and restores until the count
  reaches it. Manual `n`, `N`, `t` and archive `r` always work and may go past it.
- Done detection: an instance is `Done` when its issue's workflow state has a type in
  `done_state_types`, or an id in `done_state_ids`. A reopened ticket flips back. This is
  only a label (✓); archiving is driven by view membership. The label replaces the live
  status and sorts the row last, so a session the user brings back by hand while its
  ticket is done (archive `r`, `t`, `r` on a paused or ✓ row) is marked `reopened` and
  keeps its live status and sorting. The mark is dropped once the ticket is open again.
- `spawn.resume_prompt` is typed into a restored ticket session; `{ISSUE_ID}` is
  substituted. The default asks Claude to re-read the ticket and re-check against current
  `origin/main` and data before continuing.
- Branch: `agent/<issue-id-lowercase>-<slugified-title>`, from `origin/main`
  (fetched right before the worktree is created).
- `spawn.setup_command` runs with `$SHELL -lc` inside every new worktree (ticket or
  `n`/`N`) before the program starts, and again when `r` recreates a paused
  worktree. The instance shows "Setting up workspace…" meanwhile; a non-zero exit
  fails the start and names the log at `~/.claude-squad/setup-logs/<title>.log`.
  A worktree has no `node_modules`/`dist`, so without this the agent can read and
  edit but not run anything.
- Worktree path stays upstream's `~/.claude-squad/worktrees/<branch>_<hex>`; the
  path is recorded on the instance and reused by Pause/Resume, which is what keeps
  `claude --resume` pointed at the right transcript.
