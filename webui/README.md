# cs web UI (prototype)

A browser front end for one Claude Code session, on localhost. It drives Claude through
the Agent SDK, not through tmux, and does not touch the TUI or its sessions.

    npm install
    npm start -- --cwd /path/to/worktree [--resume <session id>] [--model <model>] [--port 7433]

Open the link it prints. Tests: `npm test`.

- **Approvals** wait on the server, so they survive a page reload. "Allow for this
  session" writes nothing to a settings file.
- **`!cmd`** runs in the worktree at once; Claude gets the output with your next message.
  `!!cmd` is never shown to Claude. No stdin or TTY, so nothing interactive.
- **Billing:** API keys are stripped from Claude's environment, and it refuses to start
  on anything but a Claude plan login.
- **Open in terminal** closes the web side and gives you the `claude --resume` command.
  Take back refuses while a terminal still has the conversation open.
- **Restarting the server** stops the running turn and drops `!` output not yet sent.
  Continue with `--resume`.

`engine.mjs` is the only file that knows the SDK, so another engine can replace it.
