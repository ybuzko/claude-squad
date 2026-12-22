package watch

import (
	"encoding/json"
	"strings"
	"time"
)

// Tool names end with these whichever server provides Slack (the claude.ai connector
// is mcp__claude_ai_Slack__..., a plugin's mcp__plugin_<name>_slack__...).
const (
	draftToolSuffix = "__slack_send_message_draft"
	sendToolSuffix  = "__slack_send_message"
)

// Errors the Slack tools report in their result; a failed draft or post is not watched.
var slackErrors = []string{"attached_draft_exists", "channel_not_found", "not_in_channel",
	"failed_to_create_draft", "is_archived", "msg_too_long", "restricted_action", "invalid_auth"}

type hookPayload struct {
	HookEventName string          `json:"hook_event_name"`
	ToolName      string          `json:"tool_name"`
	ToolInput     json.RawMessage `json:"tool_input"`
	ToolResponse  json.RawMessage `json:"tool_response"`
}

type slackInput struct {
	ChannelID string `json:"channel_id"`
	ThreadTS  string `json:"thread_ts"`
	Message   string `json:"message"`
}

// FromHook turns a Claude Code PostToolUse payload for a Slack draft or post into a
// watch for the session with that CS_STATUS_KEY. It returns nil when the payload is
// anything else, the session is not a cs session, or the tool reported an error.
func FromHook(raw []byte, key string, now time.Time) *Watch {
	if key == "" {
		return nil
	}
	var p hookPayload
	if json.Unmarshal(raw, &p) != nil || p.HookEventName != "PostToolUse" || !strings.HasPrefix(p.ToolName, "mcp__") {
		return nil
	}
	draft := strings.HasSuffix(p.ToolName, draftToolSuffix)
	if !draft && !strings.HasSuffix(p.ToolName, sendToolSuffix) {
		return nil
	}
	var in slackInput
	if json.Unmarshal(p.ToolInput, &in) != nil || in.ChannelID == "" {
		return nil
	}
	response := strings.Join(collectStrings(p.ToolResponse), "\n")
	for _, e := range slackErrors {
		if strings.Contains(response, e) {
			return nil
		}
	}
	tool := p.ToolName[strings.LastIndex(p.ToolName, "__")+2:]
	w := &Watch{
		SessionKey: key,
		Title:      TitleForKey(key),
		Channel:    in.ChannelID,
		ThreadTS:   in.ThreadTS,
		Source:     "hook: " + tool,
	}
	if !draft {
		// Posted by the session itself: replies are what to wait for, after the post.
		if link, ts := postedLink(response, in.ChannelID); ts != "" {
			w.Link = link
			w.AfterTS = ts
			if w.ThreadTS == "" {
				w.ThreadTS = ts
			}
			w.Phase = PhaseReplies
			return w
		}
		if w.ThreadTS != "" {
			w.AfterTS = TS(now.Add(-time.Minute))
			w.Phase = PhaseReplies
			return w
		}
		// A top-level post whose link we could not read: find it like a draft.
	}
	w.Phase = PhaseDraft
	w.DraftText = in.Message
	// The user posts the draft later; a minute of slack covers clock skew.
	w.AfterTS = TS(now.Add(-time.Minute))
	return w
}

// postedLink finds the permalink of the message posted in channel in a tool result.
func postedLink(response, channel string) (string, string) {
	for _, f := range strings.Fields(response) {
		f = strings.Trim(f, `"'<>()[],`)
		i := strings.Index(f, "https://")
		if i < 0 {
			continue
		}
		c, ts, _, err := ParsePermalink(f[i:])
		if err == nil && c == channel {
			return f[i:], ts
		}
	}
	return "", ""
}

// collectStrings returns every string in a JSON value, however nested: MCP results
// arrive as text blocks, structured content or a plain string.
func collectStrings(raw json.RawMessage) []string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return []string{string(raw)}
	}
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch t := v.(type) {
		case string:
			out = append(out, t)
			// A text block may itself hold JSON.
			if strings.HasPrefix(strings.TrimSpace(t), "{") {
				var inner any
				if json.Unmarshal([]byte(t), &inner) == nil {
					walk(inner)
				}
			}
		case []any:
			for _, e := range t {
				walk(e)
			}
		case map[string]any:
			for _, e := range t {
				walk(e)
			}
		}
	}
	walk(v)
	return out
}
