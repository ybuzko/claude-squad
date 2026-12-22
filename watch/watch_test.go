package watch

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var t0 = time.Date(2026, 12, 21, 16, 0, 0, 0, time.UTC)

func TestParsePermalink(t *testing.T) {
	c, ts, thread, err := ParsePermalink("https://loop.slack.com/archives/C0BJXR3CF51/p1797899342733149")
	require.NoError(t, err)
	assert.Equal(t, []string{"C0BJXR3CF51", "1797899342.733149", "1797899342.733149"}, []string{c, ts, thread})

	c, ts, thread, err = ParsePermalink("https://loop.slack.com/archives/C0BJXR3CF51/p1797900189781289?thread_ts=1797899342.733149&cid=C0BJXR3CF51")
	require.NoError(t, err)
	assert.Equal(t, []string{"C0BJXR3CF51", "1797900189.781289", "1797899342.733149"}, []string{c, ts, thread})

	_, _, _, err = ParsePermalink("https://example.com/p123")
	assert.Error(t, err)
}

func TestTSAfter(t *testing.T) {
	assert.True(t, TSAfter("1797900189.781289", "1797899342.733149"))
	assert.False(t, TSAfter("1797899342.733149", "1797899342.733149"))
	assert.True(t, TSAfter("1797899342.733151", "1797899342.73315"), "fractions compare as microseconds")
	assert.False(t, TSAfter("1797899342.733150", "1797899342.73315"), "a short fraction is padded")
	assert.False(t, TSAfter("garbage", "1"))
	assert.True(t, TSAfter("1797899342.000001", ""))
	assert.Equal(t, "1797897600.000000", TS(time.Unix(1797897600, 0)))
}

func TestFromHookDraftInThread(t *testing.T) {
	raw := `{"hook_event_name":"PostToolUse","tool_name":"mcp__claude_ai_Slack__slack_send_message_draft",
		"tool_input":{"channel_id":"C1","thread_ts":"1797899342.733149","message":"Does DHL bill fuel on accessorials?"},
		"tool_response":[{"type":"text","text":"{\"channel_link\":\"https://app.slack.com/client/T1/C1\"}"}]}`
	w := FromHook([]byte(raw), "TSA-575", t0)
	require.NotNil(t, w)
	assert.Equal(t, PhaseDraft, w.Phase)
	assert.Equal(t, "TSA-575", w.Title)
	assert.Equal(t, "C1", w.Channel)
	assert.Equal(t, "1797899342.733149", w.ThreadTS)
	assert.Equal(t, "Does DHL bill fuel on accessorials?", w.DraftText)
	assert.Equal(t, TS(t0.Add(-time.Minute)), w.AfterTS)
}

func TestFromHookPostTopLevelUsesTheLink(t *testing.T) {
	raw := `{"hook_event_name":"PostToolUse","tool_name":"mcp__plugin_engineering_slack__slack_send_message",
		"tool_input":{"channel_id":"C1","message":"hi"},
		"tool_response":"Message sent: https://loop.slack.com/archives/C1/p1797900189781289"}`
	w := FromHook([]byte(raw), "session-Other issues", t0)
	require.NotNil(t, w)
	assert.Equal(t, PhaseReplies, w.Phase)
	assert.Equal(t, "Other issues", w.Title)
	assert.Equal(t, "1797900189.781289", w.ThreadTS)
	assert.Equal(t, "1797900189.781289", w.AfterTS)
	assert.Equal(t, "https://loop.slack.com/archives/C1/p1797900189781289", w.Link)
}

func TestFromHookIgnoresOtherToolsErrorsAndNonCsSessions(t *testing.T) {
	draft := `{"hook_event_name":"PostToolUse","tool_name":"mcp__claude_ai_Slack__slack_send_message_draft","tool_input":{"channel_id":"C1","message":"x"},"tool_response":"ok"}`
	assert.Nil(t, FromHook([]byte(draft), "", t0), "not a cs session")
	assert.Nil(t, FromHook([]byte(`{"hook_event_name":"PostToolUse","tool_name":"mcp__claude_ai_Slack__slack_read_thread","tool_input":{"channel_id":"C1"}}`), "TSA-1", t0))
	assert.Nil(t, FromHook([]byte(`{"hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"ls"}}`), "TSA-1", t0))
	failed := `{"hook_event_name":"PostToolUse","tool_name":"mcp__claude_ai_Slack__slack_send_message_draft","tool_input":{"channel_id":"C1","message":"x"},"tool_response":[{"type":"text","text":"error: attached_draft_exists"}]}`
	assert.Nil(t, FromHook([]byte(failed), "TSA-1", t0))
}

func TestAddReusesAndEnds(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	first, added, err := Add(Watch{SessionKey: "TSA-1", Title: "TSA-1", Channel: "C1", ThreadTS: "1.1", Phase: PhaseDraft, DraftText: "v1", AfterTS: "1.2"}, t0)
	require.NoError(t, err)
	assert.True(t, added)
	assert.Equal(t, StateActive, first.State)
	assert.Equal(t, t0.Add(DraftTTL), first.ExpiresAt)

	again, added, err := Add(Watch{SessionKey: "TSA-1", Title: "TSA-1", Channel: "C1", ThreadTS: "1.1", Phase: PhaseDraft, DraftText: "v2", AfterTS: "1.3"}, t0.Add(time.Hour))
	require.NoError(t, err)
	assert.False(t, added, "same session and thread: the watch is reused")
	assert.Equal(t, first.ID, again.ID)
	assert.Equal(t, "v2", again.DraftText, "a newer draft replaces the text to look for")

	other, added, err := Add(Watch{SessionKey: "TSA-2", Title: "TSA-2", Channel: "C1", ThreadTS: "1.1", Phase: PhaseReplies, AfterTS: "1.1"}, t0)
	require.NoError(t, err)
	assert.True(t, added, "another session gets its own watch")

	_, err = End(first.ID, "TSA-2", StateDone, "answered", t0)
	assert.Error(t, err, "a session cannot close another session's watch")
	_, err = End(first.ID, "TSA-1", StateDone, "answered", t0)
	require.NoError(t, err)
	_, err = End(first.ID, "", StateDone, "again", t0)
	assert.Error(t, err, "already done")

	ended, err := EndSession("TSA-2", StateInactive, "archived", t0)
	require.NoError(t, err)
	require.Len(t, ended, 1)
	assert.Equal(t, other.ID, ended[0].ID)

	ws, err := Load()
	require.NoError(t, err)
	assert.Len(t, ws, 2)
	for _, w := range ws {
		assert.False(t, w.Active())
	}
}
