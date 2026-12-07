package app

import (
	"claude-squad/session"
	"claude-squad/status"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQueueMessageRejectsBadNamesAndEmptyText(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	_, err := QueueMessage("../x", "hi")
	assert.Error(t, err)
	_, err = QueueMessage("TSA-1", " \n ")
	assert.Error(t, err)
	path, err := QueueMessage("TSA-1", "first")
	require.NoError(t, err)
	_, err = QueueMessage("TSA-1", "second\nline")
	require.NoError(t, err)
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "second line", flattenPrompt(string(raw)), "a newer message replaces the waiting one")
}

func TestDeliverOutboxWaitsForIdleSessionsAndCapacity(t *testing.T) {
	h := newPollHome(t)
	h.dispatcher.cfg.Linear.MaxConcurrent = 2
	idle := ticket("TSA-1", session.Ready, true)
	busy := ticket("TSA-2", session.Running, true)
	second := ticket("TSA-3", session.Ready, true)
	third := ticket("TSA-4", session.Ready, true)
	for _, inst := range []*session.Instance{idle, busy, second, third} {
		h.list.AddInstance(inst)
	}
	require.NoError(t, status.Write("TSA-1", status.Status{State: status.StateBlocked, Notification: "idle_prompt"}))
	require.NoError(t, status.Write("TSA-2", status.Status{State: status.StateRunning}))
	require.NoError(t, status.Write("TSA-3", status.Status{State: status.StateBlocked, Notification: "idle_prompt"}))
	require.NoError(t, status.Write("TSA-4", status.Status{State: status.StateBlocked, Notification: "idle_prompt"}))

	assert.Empty(t, h.deliverOutbox(), "nothing queued")

	var paths []string
	for _, name := range []string{"tsa-1", "TSA-2", "TSA-3", "TSA-4", "TSA-99"} {
		p, err := QueueMessage(name, "re-triage\nplease")
		require.NoError(t, err)
		paths = append(paths, p)
	}

	// One session is working and max_concurrent is 2, so one message goes out now.
	cmds := h.deliverOutbox()
	require.Len(t, cmds, 1)
	assert.True(t, h.delivering[idle], "matched by ticket id whatever the case")
	assert.False(t, h.delivering[second])
	assert.Empty(t, h.deliverOutbox(), "the delivery in flight uses the last free slot")

	// The session is not running here, so the input-box check fails and the message
	// stays queued for the next poll.
	msg := cmds[0]().(outboxSentMsg)
	assert.True(t, msg.skipped)
	h.handleOutboxSent(msg)
	assert.False(t, h.delivering[idle])
	for _, p := range paths {
		assert.FileExists(t, p)
	}

	// A delivered message is filed under sent and not offered again.
	h.delivering[idle] = true
	h.handleOutboxSent(outboxSentMsg{instance: idle, path: paths[0]})
	assert.NoFileExists(t, paths[0])
	sent, err := filepath.Glob(filepath.Join(filepath.Dir(paths[0]), outboxSentName, "tsa-1-*.md"))
	require.NoError(t, err)
	assert.Len(t, sent, 1)
	assert.False(t, idle.NewsAt.IsZero())

	cmds = h.deliverOutbox()
	require.Len(t, cmds, 1)
	assert.True(t, h.delivering[second], "the busy session's message waits; the next idle one goes")
	assert.FileExists(t, paths[1])
	assert.FileExists(t, paths[4], "a message for an unknown session waits")
}

func TestQueuedResumeRestoresPausedSessionsAFewAtATime(t *testing.T) {
	h := newPollHome(t)
	h.dispatcher.cfg.Linear.MaxConcurrent = 1
	busy := ticket("TSA-1", session.Running, true)
	h.list.AddInstance(busy)
	require.NoError(t, status.Write("TSA-1", status.Status{State: status.StateRunning}))
	var paused []*session.Instance
	for _, name := range []string{"TSA-2", "TSA-3", "TSA-4", "TSA-5"} {
		inst := ticket(name, session.Paused, true)
		h.list.AddInstance(inst)
		paused = append(paused, inst)
	}
	_, err := QueueResume("../x")
	assert.Error(t, err)
	var paths []string
	for _, name := range []string{"TSA-1", "tsa-2", "TSA-3", "TSA-4", "TSA-5"} {
		p, err := QueueResume(name)
		require.NoError(t, err)
		paths = append(paths, p)
	}

	// max_concurrent is used up by the working session, but a resume without a prompt
	// leaves Claude idle, so it goes anyway: resumeLimit at a time.
	cmds := h.deliverOutbox()
	assert.Len(t, cmds, resumeLimit)
	assert.NoFileExists(t, paths[0], "a session that is not paused needs nothing")
	for k, inst := range paused[:resumeLimit] {
		assert.True(t, inst.Restoring)
		assert.NoFileExists(t, paths[k+1])
	}
	assert.FileExists(t, paths[4], "waits for a restore slot")
	assert.Empty(t, h.deliverOutbox())

	paused[0].Restoring = false
	paused[0].SetStatus(session.Ready)
	assert.Len(t, h.deliverOutbox(), 1)
	assert.NoFileExists(t, paths[4])
	sent, err := filepath.Glob(filepath.Join(filepath.Dir(paths[0]), outboxSentName, "*.resume"))
	require.NoError(t, err)
	assert.Len(t, sent, 5)
}

func TestQueuedResumeRestoresAnArchivedSession(t *testing.T) {
	h := newPollHome(t)
	done := ticket("TSA-7", session.Done, false)
	done.Archived = true
	h.archive.AddInstance(done)
	path, err := QueueResume("TSA-7")
	require.NoError(t, err)

	cmds := h.deliverOutbox()
	assert.Len(t, cmds, 1)
	assert.NoFileExists(t, path)
	assert.False(t, done.Archived)
	assert.True(t, done.Reopened, "the poller leaves the done ticket's session alone")
	assert.True(t, done.Restoring)
	assert.Same(t, done, h.outboxTarget("tsa-7"), "back in the active list")
	assert.Empty(t, h.archive.GetInstances())
}
