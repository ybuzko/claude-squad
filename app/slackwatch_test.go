package app

import (
	"claude-squad/config"
	"claude-squad/session"
	"claude-squad/watch"
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestApplySlackResultsChecksTheModelsReport(t *testing.T) {
	now := time.Now()
	ws := []watch.Watch{
		{ID: "wdraft", State: watch.StateActive, Phase: watch.PhaseDraft, Channel: "C1", AfterTS: "100.000000", Title: "TSA-1"},
		{ID: "wtop", State: watch.StateActive, Phase: watch.PhaseDraft, Channel: "C1", AfterTS: "100.000000", Title: "TSA-1"},
		{ID: "wreply", State: watch.StateActive, Phase: watch.PhaseReplies, Channel: "C2", ThreadTS: "90.000000", AfterTS: "100.000000", Title: "TSA-2"},
		{ID: "wnoise", State: watch.StateActive, Phase: watch.PhaseReplies, Channel: "C3", ThreadTS: "90.000000", AfterTS: "100.000000", Title: "TSA-3"},
		{ID: "wdone", State: watch.StateDone, Phase: watch.PhaseReplies, Channel: "C4", ThreadTS: "90.000000", AfterTS: "100.000000"},
	}
	results := []slackWatchResult{
		// Posted by someone else: not the draft.
		{ID: "wdraft", OK: true, PostedTS: "105.000000", PostedUserID: "UOTHER"},
		// My top-level post: its ts becomes the thread.
		{ID: "wtop", OK: true, PostedTS: "106.000000", PostedUserID: "UME"},
		{ID: "wreply", OK: true, Messages: []slackMessage{
			{TS: "90.000000", UserID: "UME", Relevant: true}, // the parent, never news
			{TS: "99.000000", UserID: "UX", Relevant: true},  // older than seen
			{TS: "101.000000", UserID: "UX", Relevant: false, Reason: "thanks"},
			{TS: "102.000000", UserID: "UY", Relevant: true},
		}},
		{ID: "wnoise", OK: true, Messages: []slackMessage{{TS: "103.000000", UserID: "UX", Relevant: false, Reason: "bump"}}},
		{ID: "wdone", OK: true, Messages: []slackMessage{{TS: "104.000000", Relevant: true}}},
		{ID: "unknown", OK: true, Messages: []slackMessage{{TS: "104.000000", Relevant: true}}},
	}
	wakes := applySlackResults(ws, results, "UME", now)

	require.Len(t, wakes, 1)
	assert.Equal(t, "wreply", wakes[0].ID)

	assert.Equal(t, watch.PhaseDraft, ws[0].Phase, "a post by someone else is not my draft")
	assert.Equal(t, watch.PhaseReplies, ws[1].Phase)
	assert.Equal(t, "106.000000", ws[1].ThreadTS)
	assert.Equal(t, "106.000000", ws[1].AfterTS)
	assert.Equal(t, now.Add(watch.ReplyTTL), ws[1].ExpiresAt)
	assert.Equal(t, "102.000000", ws[2].AfterTS, "seen up to the newest reply")
	assert.Equal(t, "103.000000", ws[3].AfterTS, "noise is marked seen but wakes nobody")
	assert.Equal(t, "100.000000", ws[4].AfterTS, "closed watches are left alone")
}

func TestPrepareWatchesExpiresAndDeactivates(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	now := time.Now()
	keep, _, err := watch.Add(watch.Watch{SessionKey: "TSA-1", Title: "TSA-1", Channel: "C1", ThreadTS: "1.1", Phase: watch.PhaseReplies, AfterTS: "1.1"}, now)
	require.NoError(t, err)
	gone, _, err := watch.Add(watch.Watch{SessionKey: "TSA-2", Title: "TSA-2", Channel: "C1", ThreadTS: "1.1", Phase: watch.PhaseReplies, AfterTS: "1.1"}, now)
	require.NoError(t, err)
	old, _, err := watch.Add(watch.Watch{SessionKey: "TSA-1", Title: "TSA-1", Channel: "C2", Phase: watch.PhaseDraft, AfterTS: "1.1"}, now.Add(-watch.DraftTTL-time.Hour))
	require.NoError(t, err)
	_, err = QueueWatchWake("TSA-2", gone.ID, "wake")
	require.NoError(t, err)

	active, err := prepareWatches(map[string]bool{"TSA-1": true}, now)
	require.NoError(t, err)
	require.Len(t, active, 1)
	assert.Equal(t, keep.ID, active[0].ID)

	ws, err := watch.Load()
	require.NoError(t, err)
	state := map[string]string{}
	for _, w := range ws {
		state[w.ID] = w.State
	}
	assert.Equal(t, watch.StateInactive, state[gone.ID])
	assert.Equal(t, watch.StateExpired, state[old.ID])
	dir, _ := OutboxDir()
	wakes, _ := filepath.Glob(filepath.Join(dir, "TSA-2~watch-*.md"))
	assert.Empty(t, wakes, "a deactivated watch's wake-up is dropped")
}

func TestArchivingEndsTheSessionsWatchesForGood(t *testing.T) {
	h := newPollHome(t)
	inst := ticket("TSA-1", session.Ready, true)
	h.list.AddInstance(inst)
	w, _, err := watch.Add(watch.Watch{SessionKey: inst.StatusKey(), Title: "TSA-1", Channel: "C1", ThreadTS: "1.1", Phase: watch.PhaseReplies, AfterTS: "1.1"}, time.Now())
	require.NoError(t, err)
	_, err = QueueWatchWake("TSA-1", w.ID, "wake")
	require.NoError(t, err)

	h.archiveSession(inst, "test", false)

	ws, err := watch.Load()
	require.NoError(t, err)
	require.Len(t, ws, 1)
	assert.Equal(t, watch.StateInactive, ws[0].State)
	dir, _ := OutboxDir()
	wakes, _ := filepath.Glob(filepath.Join(dir, "TSA-1~watch-*.md"))
	assert.Empty(t, wakes)

	h.restoreSession(inst, "", "test")
	ws, err = watch.Load()
	require.NoError(t, err)
	assert.Equal(t, watch.StateInactive, ws[0].State, "restoring does not bring watches back")
}

func TestSlackPollQueuesWakeUpsAndBacksOffOnFailure(t *testing.T) {
	h := newPollHome(t)
	inst := ticket("TSA-1", session.Ready, true)
	h.list.AddInstance(inst)
	w, _, err := watch.Add(watch.Watch{SessionKey: inst.StatusKey(), Title: "TSA-1", Channel: "C1", ThreadTS: "90.000000", Phase: watch.PhaseReplies, AfterTS: "100.000000", Note: "asked about DHL"}, time.Now())
	require.NoError(t, err)

	calls := 0
	h.slackWatch = &slackWatcher{cfg: config.DefaultConfig().SlackWatch}
	h.slackWatch.cfg.WakePrompt = "wake {ID} {WHERE} {NOTE}"
	h.slackWatch.run = func(ctx context.Context, cfg config.SlackWatchConfig, ws []watch.Watch) (slackPollOutput, slackPollUsage, error) {
		calls++
		require.Len(t, ws, 1)
		return slackPollOutput{Watches: []slackWatchResult{{ID: w.ID, OK: true, Messages: []slackMessage{{TS: "101.000000", UserID: "UX", Relevant: true}}}}},
			slackPollUsage{CostUSD: 0.01}, nil
	}
	msg := h.runSlackPollCmd()().(slackPollDoneMsg)
	require.NoError(t, msg.err)
	assert.Equal(t, 1, calls)
	h.handleSlackPollDone(msg)
	assert.InDelta(t, 0.01, h.slackWatch.dayCost, 1e-9)

	dir, _ := OutboxDir()
	q, err := readOutboxFile(filepath.Join(dir, "TSA-1~watch-"+w.ID+".md"))
	require.NoError(t, err)
	assert.Equal(t, "wake "+w.ID+" Slack channel C1, thread 90.000000 asked about DHL", q.Text)

	h.slackWatch.run = func(context.Context, config.SlackWatchConfig, []watch.Watch) (slackPollOutput, slackPollUsage, error) {
		return slackPollOutput{}, slackPollUsage{}, errors.New("connector down")
	}
	for i := 1; i <= 2; i++ {
		h.handleSlackPollDone(h.runSlackPollCmd()().(slackPollDoneMsg))
		assert.Equal(t, i, h.slackWatch.failures)
	}
}

func TestSlackPollSkipsClaudeWhenNothingIsWatched(t *testing.T) {
	h := newPollHome(t)
	h.slackWatch = &slackWatcher{cfg: config.DefaultConfig().SlackWatch}
	h.slackWatch.run = func(context.Context, config.SlackWatchConfig, []watch.Watch) (slackPollOutput, slackPollUsage, error) {
		t.Fatal("no watches: claude must not run")
		return slackPollOutput{}, slackPollUsage{}, nil
	}
	msg := h.runSlackPollCmd()().(slackPollDoneMsg)
	assert.Equal(t, 0, msg.polled)
	assert.NoError(t, msg.err)
}
