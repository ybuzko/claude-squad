package app

import (
	"claude-squad/github"
	"claude-squad/linear"
	"claude-squad/session"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const reviewURL = "https://github.com/o/r/pull/7"

func newReviewHome(t *testing.T) *home {
	h := newPollHome(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the rescheduled poll returns at once
	h.ctx = ctx
	h.appConfig.ReviewWatch.Repo, h.appConfig.ReviewWatch.Team = "o/r", "TSA"
	h.appConfig.ReviewWatch.Prompt = "review {PR_URL} for {ISSUE_ID}"
	h.appConfig.Spawn.RepoPath = t.TempDir()
	h.reviews = &reviewWatcher{
		cfg: h.appConfig.ReviewWatch, path: filepath.Join(t.TempDir(), "reviews.json"),
		records:  map[string]*reviewRecord{},
		inflight: map[*session.Instance]reviewJob{}, attempts: map[string]int{},
	}
	return h
}

func job(url string, ids ...string) reviewJob {
	return reviewJob{pr: github.OpenPR{URL: url, Number: 7, Author: "someone", HeadSHA: "abc"}, issues: issues(ids...)}
}

func poll(h *home, jobs ...reviewJob) []any {
	var out []any
	for _, m := range runAll(h.handleReviewPollDone(reviewPollDoneMsg{jobs: jobs})) {
		out = append(out, m)
	}
	return out
}

func TestReviewTickets(t *testing.T) {
	pr := github.OpenPR{Title: "[XS][TSA-12] Fix it, see tsa-13", Branch: "casey/tsa-12-fix"}
	assert.Equal(t, []string{"TSA-12", "TSA-13"}, reviewTickets(pr, "TSA"))
	assert.Equal(t, []string{"TSA-9"}, reviewTickets(github.OpenPR{Title: "x", Branch: "casey/tsa-9-fix"}, "TSA"))
	assert.Empty(t, reviewTickets(github.OpenPR{Title: "NOTSA-9 and ING-1"}, "TSA"))
	draft, mine := pr, pr
	draft.Draft, mine.Mine = true, true
	assert.Empty(t, reviewTickets(draft, "TSA"))
	assert.Empty(t, reviewTickets(mine, "TSA"))
}

func TestReviewRestoresTheArchivedSessionOnce(t *testing.T) {
	h := newReviewHome(t)
	inst := ticket("TSA-1", session.Paused, false)
	inst.Archived = true
	h.archive.AddInstance(inst)

	msgs := poll(h, job(reviewURL, "TSA-1"))
	require.Same(t, inst, h.list.FindByTitle("TSA-1"))
	assert.Nil(t, h.archive.FindByTitle("TSA-1"))
	assert.True(t, inst.ForReview)
	assert.Equal(t, 7, inst.ReviewPR)
	require.Len(t, msgs, 1)
	assert.Equal(t, "review "+reviewURL+" for TSA-1", msgs[0].(resumeDoneMsg).prompt)
	assert.Empty(t, h.reviews.records, "recorded only once the session is up")

	h.handleResumeDone(resumeDoneMsg{instance: inst})
	require.Contains(t, h.reviews.records, reviewURL)
	assert.Equal(t, "TSA-1", h.reviews.records[reviewURL].Session)

	// Found again: not reviewed again, also after a restart reads the file back.
	data, err := os.ReadFile(h.reviews.path)
	require.NoError(t, err)
	assert.Contains(t, string(data), reviewURL)
	assert.Empty(t, poll(h, job(reviewURL, "TSA-1")))
}

func TestReviewOfATicketStillInTheViewDoesNotMarkTheSessionReviewOnly(t *testing.T) {
	h := newReviewHome(t)
	inst := ticket("TSA-1", session.Paused, true)
	inst.Archived = true
	h.archive.AddInstance(inst)
	poll(h, job(reviewURL, "TSA-1"))
	assert.True(t, inst.Restoring)
	assert.False(t, inst.ForReview)
}

func TestReviewFailureIsRetriedThreeTimes(t *testing.T) {
	h := newReviewHome(t)
	inst := ticket("TSA-1", session.Paused, false)
	h.list.AddInstance(inst)
	for range reviewAttempts {
		require.Len(t, poll(h, job(reviewURL, "TSA-1")), 1)
		h.reviewStarted(inst, errors.New("boom"))
		inst.Restoring = false
	}
	assert.Empty(t, poll(h, job(reviewURL, "TSA-1")))
	assert.Empty(t, h.reviews.records)
}

func TestReviewWithoutASessionSpawnsOneWithTheReviewPrompt(t *testing.T) {
	h := newReviewHome(t)
	h.handleReviewPollDone(reviewPollDoneMsg{jobs: []reviewJob{job(reviewURL, "TSA-1"), job(reviewURL+"1", "TSA-1")}})
	inst := h.list.FindByTitle("TSA-1")
	require.NotNil(t, inst)
	assert.Equal(t, 1, h.list.NumInstances(), "the ticket's second PR waits for its session")
	assert.Equal(t, "claude 'review "+reviewURL+" for TSA-1'", inst.Program)
	assert.True(t, inst.ForReview)
	assert.False(t, inst.InView)
	assert.Equal(t, reviewURL, h.reviews.inflight[inst].pr.URL)
}

func TestReviewPrefersTheTicketThatHasASession(t *testing.T) {
	h := newReviewHome(t)
	inst := ticket("TSA-2", session.Paused, false)
	h.list.AddInstance(inst)
	msgs := poll(h, job(reviewURL, "TSA-1", "TSA-2"))
	require.Len(t, msgs, 1)
	assert.Equal(t, "review "+reviewURL+" for TSA-2", msgs[0].(resumeDoneMsg).prompt)
}

func TestReviewWaitsForBusySessionsAndCapacity(t *testing.T) {
	h := newReviewHome(t)
	inst := ticket("TSA-1", session.Running, true)
	h.list.AddInstance(inst)
	assert.Empty(t, poll(h, job(reviewURL, "TSA-1")))

	h.appConfig.Linear.MaxConcurrent = 1
	h.handleReviewPollDone(reviewPollDoneMsg{jobs: []reviewJob{job(reviewURL, "TSA-2")}})
	assert.Nil(t, h.list.FindByTitle("TSA-2"))
}

func TestReviewSessionIsArchivedOnceClosedAndRead(t *testing.T) {
	h := newReviewHome(t)
	inst := ticket("TSA-1", session.Ready, false)
	inst.ForReview = true
	h.list.AddInstance(inst)
	r := &reviewRecord{Repo: "o/r", Number: 7, Session: "TSA-1"}
	h.reviews.records[reviewURL] = r

	h.handleReviewPollDone(reviewPollDoneMsg{states: map[string]github.PRState{reviewURL: {Merged: true}}})
	assert.True(t, r.Closed)
	assert.NotNil(t, h.list.FindByTitle("TSA-1"), "not read yet")

	h.noteReviewOpened(inst)
	h.handleReviewPollDone(reviewPollDoneMsg{})
	assert.NotNil(t, h.list.FindByTitle("TSA-1"), "just read")

	r.OpenedAt = time.Now().Add(-2 * reviewReadGrace)
	h.handleReviewPollDone(reviewPollDoneMsg{})
	assert.Nil(t, h.list.FindByTitle("TSA-1"))
	assert.NotNil(t, h.archive.FindByTitle("TSA-1"))
	assert.False(t, inst.ForReview)
}

func TestReviewSessionGetsNoTicketCommentsUntilTheTicketIsTheUsers(t *testing.T) {
	h := newReviewHome(t)
	h.appConfig.Linear.WatchUpdates = true
	inst := ticket("TSA-1", session.Paused, false)
	inst.IssueUUID = issues("TSA-1")[0].ID
	if inst.IssueUUID == "" {
		inst.IssueUUID = "uuid-1"
	}
	inst.ForReview = true
	h.list.AddInstance(inst)

	ids, _, _ := h.watchedTickets(time.Now())
	assert.Empty(t, ids)
	assert.Empty(t, h.deliverTicketUpdates([]linear.Comment{{IssueID: inst.IssueUUID, CreatedAt: time.Now().Add(time.Hour)}}))

	view := issues("TSA-1")
	assert.True(t, h.claimReviewSessions(view))
	assert.False(t, inst.ForReview)
	dir, err := OutboxDir()
	require.NoError(t, err)
	assert.FileExists(t, filepath.Join(dir, "TSA-1.md"))
}

func TestPRWatchDropsOtherPeoplesPRs(t *testing.T) {
	h := newPRHome(t)
	inst := ticket("TSA-1", session.Paused, true)
	inst.PRs = []session.PullRequest{pr("1")}
	h.list.AddInstance(inst)
	states := map[string]github.PRState{pr("1").URL: {Others: true, HeadSHA: "abc", Failed: []string{"tests"}}}
	assert.Empty(t, runAll(h.handlePRPollDone(prPollDoneMsg{states: states})))
	assert.True(t, inst.PRs[0].Closed)
}

func TestReviewSkipsPRsOfDoneTicketsUntilReopened(t *testing.T) {
	h := newReviewHome(t)
	state := map[string]string{"TSA-1": "completed", "TSA-2": "started"}
	h.reviews.done = linear.DoneRule{StateTypes: []string{"completed", "canceled"}}
	h.reviews.lookup = func(_ context.Context, id string) (linear.Issue, error) {
		return linear.Issue{Identifier: id, StateType: state[id]}, nil
	}
	h.reviews.search = func(context.Context, string, string) ([]github.OpenPR, error) {
		return []github.OpenPR{
			{URL: reviewURL, Title: "TSA-1 stale"},
			{URL: reviewURL + "1", Title: "TSA-1 and TSA-2"},
		}, nil
	}
	h.ctx = context.Background()
	found := func() []reviewJob {
		h.reviews.polling = false
		return h.runReviewPollCmd()().(reviewPollDoneMsg).jobs
	}

	jobs := found()
	require.Len(t, jobs, 1)
	assert.Equal(t, reviewURL+"1", jobs[0].pr.URL)
	require.Len(t, jobs[0].issues, 1)
	assert.Equal(t, "TSA-2", jobs[0].issues[0].Identifier)

	state["TSA-1"] = "started"
	assert.Len(t, found(), 2)
}
