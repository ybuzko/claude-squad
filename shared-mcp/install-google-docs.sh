#!/usr/bin/env bash
# Run one Google Docs MCP server for all Claude Code sessions instead of one per session.
#
# The server (github.com/dbuxton/google-docs-mcp, installed with `uv tool install`) is a
# FastMCP app whose own entry point only speaks stdio, so Claude Code starts a private
# copy for every session: with ~50 cs sessions that was ~4 GB of RAM and swap. FastMCP's
# launcher serves the same app over HTTP, so this installs it as a user systemd service
# on 127.0.0.1 and points Claude Code's user-scope `google-docs` server at it.
#
# Idempotent. Sessions already running keep their own copy until they restart.
# Undo: systemctl --user disable --now google-docs-mcp && claude mcp remove google-docs -s user
#       && claude mcp add google-docs -s user -- ~/.local/bin/google-docs-mcp
set -euo pipefail

PORT="${PORT:-8765}"
NAME=google-docs-mcp
VENV="${VENV:-$HOME/.local/share/uv/tools/google-docs-mcp}"
HERE="$(cd "$(dirname "$0")" && pwd)"
UNIT_DIR="$HOME/.config/systemd/user"
URL="http://127.0.0.1:$PORT/mcp"

[ -x "$VENV/bin/fastmcp" ] || { echo "no fastmcp in $VENV (uv tool install google-docs-mcp first)" >&2; exit 1; }
SERVER="$(ls "$VENV"/lib/python*/site-packages/server.py 2>/dev/null | head -1)"
[ -n "$SERVER" ] || { echo "no server.py under $VENV" >&2; exit 1; }
[ -f "$HOME/.google-docs-mcp/token.json" ] || echo "warning: ~/.google-docs-mcp/token.json missing; run google-docs-mcp-auth" >&2

mkdir -p "$UNIT_DIR"
sed -e "s|@VENV@|$VENV|g" -e "s|@SERVER@|$SERVER|g" -e "s|@PORT@|$PORT|g" \
  "$HERE/$NAME.service.in" > "$UNIT_DIR/$NAME.service"
systemctl --user daemon-reload
systemctl --user enable --now "$NAME.service"
systemctl --user restart "$NAME.service"

# Wait for the server and check it lists its tools before switching Claude over.
python3 - "$URL" <<'PY'
import json, sys, time, urllib.request
url = sys.argv[1]
def post(body, sid=None):
    h = {"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
    if sid: h["mcp-session-id"] = sid
    r = urllib.request.urlopen(urllib.request.Request(url, json.dumps(body).encode(), h), timeout=20)
    return r.headers.get("mcp-session-id"), r.read().decode()
for _ in range(60):
    try:
        sid, _ = post({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "install", "version": "0"}}})
        break
    except OSError:
        time.sleep(0.5)
else:
    sys.exit(f"server did not answer on {url}")
post({"jsonrpc": "2.0", "method": "notifications/initialized"}, sid)
_, body = post({"jsonrpc": "2.0", "id": 2, "method": "tools/list"}, sid)
line = [l for l in body.splitlines() if l.startswith(("data:", "{"))][-1].removeprefix("data:").strip()
tools = json.loads(line)["result"]["tools"]
if not tools: sys.exit("server answered but lists no tools")
print(f"{len(tools)} tools on {url}")
PY

claude mcp remove google-docs -s user >/dev/null 2>&1 || true
claude mcp add --transport http google-docs "$URL" -s user
echo "google-docs now points at $URL; new and resumed sessions share one server."
