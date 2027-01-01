# cs web UI

A browser front end for Claude Code sessions, on localhost. It drives Claude through the
Agent SDK, not through tmux. One server holds every session cs hands to it.

    npm install && npm run build

Then set `"web": {"dir": "<this directory>"}` in `~/.claude-squad/config.json` (`"port"`
defaults to 7433), restart cs and press `w` on a session. See "Web UI" in FORK_NOTES.md.

Without cs: `node server.mjs --cwd <dir> [--resume <id>] [--model <m>] [--port <n>]`, then
open the link it prints. Tests: `npm test`.

- **Session list:** the sessions of cs. One that runs in the terminal is shown read-only
  and live until you press "Continue here".
- **Tool calls** between two responses are one line ("Read 2 files, ran 1 shell command")
  that opens to show each call. A waiting approval is never folded.
- **Archive:** the icon next to the sort buttons lists archived sessions, to read or restore.
- **Model, effort, pause, archive** are in the bar under the title.
- **Permission mode** is Auto unless you pick another in the page; the choice is kept per
  session.
- **From cs:** ticket comments, PR news and `cs send` messages arrive here too, marked "Sent by cs".
- **Approvals** wait on the server, so they survive a page reload. "Allow for this
  session" writes nothing to a settings file.
- **`!cmd`** runs in the worktree at once; Claude gets the output with your next message.
  `!!cmd` is never shown to Claude. No stdin or TTY, so nothing interactive.
- **Billing:** API keys are stripped from Claude's environment, and it refuses to start
  on anything but a Claude plan login.
- **Back to cs** ends the web side, brings the cs window forward and opens the session.
- **Restarting the server** stops running turns and drops `!` output not yet sent. The
  sessions cs handed over are in `~/.claude-squad/webui-sessions.json` and reopen.

`engine.mjs` is the only file that knows the SDK, so another engine can replace it.
