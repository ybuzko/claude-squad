package app

import (
	"claude-squad/config"
	"claude-squad/github"
	"claude-squad/linear"
	"claude-squad/log"
	"claude-squad/session"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// The review watcher looks for open pull requests other people raised for the team's
// tickets and has each reviewed once, in the ticket's session: an archived session is
// restored with the review prompt, so what it learned while triaging is not lost, an
// active one gets the prompt when it is idle, and a ticket without a session gets a new
// one. The review stays in the session; nothing is posted.
//
// A session brought in only for a review (Instance.ForReview) is not handed new Linear
// comments, since those tell it to push the ticket ahead and the ticket is someone
// else's. It is archived once each of its PRs is merged or closed, or its ticket is done,
// even mid-review. It stays until the user has opened it if they wrote in it, or if the
// PR was merged although the review said it needs changes.

const (
	reviewsFileName = "reviews.json"
	// reviewAttempts is how often a review that fails to start is tried before it is
	// left alone until cs restarts.
	reviewAttempts = 3
	// reviewReadGrace keeps a review session that is not archived unread around after it
	// was last opened.
	reviewReadGrace = time.Hour
)

// reviewRecord says a PR was handed to a session for review. Records outlive their
// sessions, so a PR is reviewed once even if the session is deleted.
type reviewRecord struct {
	Repo        string    `json:"repo"`
	Number      int       `json:"number"`
	Title       string    `json:"title"`
	Author      string    `json:"author"`
	Ticket      string    `json:"ticket"`
	Session     string    `json:"session"`
	HeadSHA     string    `json:"head_sha"` // the PR's head when the review was asked for
	RequestedAt time.Time `json:"requested_at"`
	// OpenedAt is when the user last opened the session after the review was asked for.
	OpenedAt time.Time `json:"opened_at,omitempty"`
	// Closed means the PR was merged or closed.
	Closed bool `json:"closed,omitempty"`
	// FlaggedAt is when the PR was found merged although the review said it needs
	// changes. Settled means the record no longer keeps or archives a session.
	FlaggedAt time.Time `json:"flagged_at,omitempty"`
	Settled   bool      `json:"settled,omitempty"`
}

type reviewWatcher struct {
	cfg     config.ReviewWatchConfig
	path    string
	records map[string]*reviewRecord // by PR URL
	polling bool
	// inflight holds sessions being started, resumed or typed into for a review. The
	// record is written once that worked.
	inflight map[*session.Instance]reviewJob
	attempts map[string]int // failed starts, by PR URL

	search func(ctx context.Context, repo, term string) ([]github.OpenPR, error)
	states func(context.Context, []github.PRRef) (map[string]github.PRState, error)
	lookup func(ctx context.Context, identifier string) (linear.Issue, error)
	done   linear.DoneRule
}

// reviewJob is a PR to review and the tickets it names, the main one first.
type reviewJob struct {
	pr     github.OpenPR
	issues []linear.Issue
}

type reviewPollTickMsg struct{}

type reviewPollDoneMsg struct {
	jobs   []reviewJob
	states map[string]github.PRState
	// done holds the tickets of review sessions that are done, by id, and uses what came
	// of each review that is over, by PR URL.
	done map[string]bool
	uses map[string]session.ReviewUse
}

// activeReview is a review whose session is in the list only for reviews.
type activeReview struct {
	url, ticket, dir, conversation string
	closed                         bool
}

// activeReviews lists the reviews that decide when a review session is archived.
func (m *home) activeReviews() []activeReview {
	var out []activeReview
	for url, r := range m.reviews.records {
		inst := m.list.FindByTitle(r.Session)
		if r.Settled || inst == nil || !inst.ForReview {
			continue
		}
		a := activeReview{url: url, ticket: r.Ticket, conversation: inst.ClaudeSessionID, closed: r.Closed}
		if inst.Started() {
			a.dir = inst.GetWorktreePath()
		}
		out = append(out, a)
	}
	return out
}

// checkActive finds out which reviews are over and what came of them, off the UI
// goroutine.
func (w *reviewWatcher) checkActive(ctx context.Context, active []activeReview, msg *reviewPollDoneMsg) {
	msg.done = make(map[string]bool)
	msg.uses = make(map[string]session.ReviewUse)
	looked := make(map[string]bool)
	prompt, _, _ := strings.Cut(w.cfg.Prompt, "{PR_URL}")
	for _, a := range active {
		over := a.closed || msg.states[a.url].Merged || msg.states[a.url].Closed
		if !over && !looked[a.ticket] {
			looked[a.ticket] = true
			issue, err := w.lookup(ctx, a.ticket)
			if err != nil {
				log.WarningLog.Printf("review watch: looking up %s: %v", a.ticket, err)
			}
			msg.done[a.ticket] = err == nil && w.done.IsDone(issue)
		}
		if !over && !msg.done[a.ticket] || a.dir == "" || a.conversation == "" {
			continue
		}
		uses, err := session.ReadReviewUse(a.dir, a.conversation, prompt, []string{a.url})
		if err != nil {
			log.WarningLog.Printf("review watch: reading the review of %s: %v", a.url, err)
			continue
		}
		msg.uses[a.url] = uses[a.url]
	}
}

// reviewSentMsg reports a review prompt typed into an idle session; see
// ticketUpdateSentMsg.
type reviewSentMsg struct {
	instance *session.Instance
	skipped  bool
	err      error
}

func newReviewWatcher(cfg *config.Config, d *dispatcher) (*reviewWatcher, error) {
	rc := cfg.ReviewWatch
	if !rc.Enabled {
		return nil, nil
	}
	if d == nil {
		return nil, fmt.Errorf("review_watch is enabled but linear is not")
	}
	if rc.Repo == "" || rc.Team == "" {
		return nil, fmt.Errorf("review_watch is enabled but review_watch.repo or review_watch.team is not set")
	}
	path, records, err := loadReviews()
	if err != nil {
		return nil, err
	}
	return &reviewWatcher{
		cfg: rc, path: path, records: records,
		inflight: make(map[*session.Instance]reviewJob),
		attempts: make(map[string]int),
		search:   github.SearchOpenPRs,
		states:   github.FetchPRs,
		lookup:   d.client.IssueByIdentifier,
		done:     d.rule,
	}, nil
}

func loadReviews() (string, map[string]*reviewRecord, error) {
	dir, err := config.GetConfigDir()
	if err != nil {
		return "", nil, err
	}
	path := filepath.Join(dir, reviewsFileName)
	records := make(map[string]*reviewRecord)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return path, records, nil
	}
	if err != nil {
		return "", nil, err
	}
	// Starting over from a damaged file would review every open PR again.
	if err := json.Unmarshal(data, &records); err != nil {
		return "", nil, fmt.Errorf("reading %s: %w", path, err)
	}
	return path, records, nil
}

func (w *reviewWatcher) save() error {
	data, err := json.MarshalIndent(w.records, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(w.path), 0o755); err != nil {
		return err
	}
	tmp := w.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, w.path)
}

// reviewTickets returns the team's ticket ids in the PR's title, then its branch, each
// once. The body does not count: it also mentions tickets the PR is not for. Nil means
// the PR is not one to review: a draft, the user's own, or for no ticket of the team.
func reviewTickets(pr github.OpenPR, team string) []string {
	if pr.Draft || pr.Mine {
		return nil
	}
	re := regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(` + regexp.QuoteMeta(team) + `-[0-9]+)`)
	var ids []string
	for _, text := range []string{pr.Title, pr.Branch} {
		for _, match := range re.FindAllStringSubmatch(text, -1) {
			if id := strings.ToUpper(match[1]); !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

func (m *home) scheduleReviewPollCmd() tea.Cmd {
	interval := time.Duration(m.reviews.cfg.PollIntervalSec) * time.Second
	return func() tea.Msg {
		select {
		case <-m.ctx.Done():
			return nil
		case <-time.After(interval):
			return reviewPollTickMsg{}
		}
	}
}

// runReviewPollCmd searches GitHub for PRs to review, looks their tickets up in Linear,
// and checks whether the PRs already handed over are closed, all in the background.
// Every step is best effort: what fails is tried again next poll.
func (m *home) runReviewPollCmd() tea.Cmd {
	w := m.reviews
	if w == nil || w.polling {
		return nil
	}
	w.polling = true

	known := make(map[string]bool, len(w.records))
	var open []github.PRRef
	for url, r := range w.records {
		known[url] = true
		if !r.Closed {
			open = append(open, github.PRRef{Repo: r.Repo, Number: r.Number, URL: url})
		}
	}

	active := m.activeReviews()

	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, 90*time.Second)
		defer cancel()
		var msg reviewPollDoneMsg
		prs, err := w.search(ctx, w.cfg.Repo, w.cfg.Team)
		if err != nil {
			log.WarningLog.Printf("review watch: searching PRs: %v", err)
		}
		for _, pr := range prs {
			if known[pr.URL] {
				continue
			}
			job := reviewJob{pr: pr}
			for _, id := range reviewTickets(pr, w.cfg.Team) {
				issue, err := w.lookup(ctx, id)
				if err != nil {
					log.WarningLog.Printf("review watch: looking up %s for %s: %v", id, pr.URL, err)
					continue
				}
				// A PR still open after its ticket was closed is most likely abandoned. It is
				// not recorded, so it is reviewed if the ticket is reopened.
				if w.done.IsDone(issue) {
					continue
				}
				job.issues = append(job.issues, issue)
			}
			if len(job.issues) > 0 {
				msg.jobs = append(msg.jobs, job)
			}
		}
		if len(open) > 0 {
			if msg.states, err = w.states(ctx, open); err != nil {
				log.WarningLog.Printf("review watch: PR lookup: %v", err)
			}
		}
		w.checkActive(ctx, active, &msg)
		return msg
	}
}

// handleReviewPollDone files closed PRs, archives review sessions that are finished
// with, and starts the reviews there is room for. It always reschedules.
func (m *home) handleReviewPollDone(msg reviewPollDoneMsg) tea.Cmd {
	w := m.reviews
	w.polling = false
	var cmds []tea.Cmd

	changed := false
	for url, st := range msg.states {
		if r := w.records[url]; r != nil && !r.Closed && (st.Merged || st.Closed) {
			log.InfoLog.Printf("%s: reviewed PR %s is closed (merged: %v)", r.Session, url, st.Merged)
			r.Closed = true
			changed = true
			inst := m.list.FindByTitle(r.Session)
			if st.Merged && inst != nil && inst.ForReview && msg.uses[url].NeedsChanges {
				log.InfoLog.Printf("%s: keeping the review of %s: it said the PR needs changes, and the PR was merged", r.Session, url)
				r.FlaggedAt = time.Now()
				inst.ReviewPR, inst.ReviewNote = r.Number, "merged despite \"needs changes\""
				markNews(inst)
				cmds = append(cmds, m.instanceChanged())
			}
		}
	}
	for _, r := range w.records {
		// Closed while its session was not here for reviews: old news if it ever is again.
		if inst := m.list.FindByTitle(r.Session); r.Closed && !r.Settled && (inst == nil || !inst.ForReview) {
			r.Settled = true
			changed = true
		}
	}
	if changed {
		if err := m.saveInstances(); err != nil {
			cmds = append(cmds, m.handleError(err))
		}
		if err := w.save(); err != nil {
			cmds = append(cmds, m.handleError(err))
		}
	}

	for _, inst := range append([]*session.Instance{}, m.list.GetInstances()...) {
		if reason := m.reviewFinished(inst, msg, time.Now()); reason != "" {
			cmds = append(cmds, m.archiveReview(inst, reason), m.instanceChanged())
		}
	}

	for _, job := range msg.jobs {
		if m.deliveryRoom() <= 0 {
			break // the rest are found again next poll
		}
		cmds = append(cmds, m.startReview(job))
	}
	return tea.Batch(append(cmds, m.scheduleReviewPollCmd())...)
}

// deliveryRoom is how many more sessions may be put to work under max_concurrent.
func (m *home) deliveryRoom() int {
	room := m.appConfig.Linear.MaxConcurrent - m.workingCount()
	// Deliveries still in flight are about to turn their sessions busy.
	for inst := range m.delivering {
		if !isBusy(inst) {
			room--
		}
	}
	return room
}

// reviewFinished returns why inst, here only to review PRs, can be archived, or "". A
// review still running does not keep it; someone looking at it does.
func (m *home) reviewFinished(inst *session.Instance, msg reviewPollDoneMsg, now time.Time) string {
	if !inst.ForReview || inst.InView || m.delivering[inst] || inst.Attached() || inst.Restoring || inst.Pausing ||
		inst.Status == session.Loading || inst.InWeb && (inst.WebViewed || inst.WebState == "") {
		return ""
	}
	if _, starting := m.reviews.inflight[inst]; starting {
		return ""
	}
	reason := ""
	for url, r := range m.reviews.records {
		if r.Session != inst.Title || r.Settled {
			continue
		}
		switch {
		case r.Closed:
			if reason == "" {
				reason = "its reviewed PRs are merged or closed"
			}
		case msg.done[r.Ticket]:
			reason = "its ticket is done"
		default:
			return ""
		}
		use, known := msg.uses[url]
		if r.FlaggedAt.IsZero() && known && !use.Wrote {
			continue
		}
		// Worth a look, or in use: wait until it was opened and then left alone.
		if isBusy(inst) || webBusy(inst) || !r.OpenedAt.After(r.FlaggedAt) || now.Sub(r.OpenedAt) < reviewReadGrace {
			return ""
		}
	}
	return reason
}

// archiveReview archives a review session, stopping a review that is still running.
func (m *home) archiveReview(inst *session.Instance, reason string) tea.Cmd {
	if inst.InWeb {
		return m.stopInWeb(inst, webStop{reason: reason, archive: true, force: true, auto: true, retried: true})
	}
	return m.archiveSession(inst, reason, true)
}

// startReview hands a PR to its ticket's session, or leaves it for the next poll when
// that session is busy or open.
func (m *home) startReview(job reviewJob) tea.Cmd {
	w := m.reviews
	url := job.pr.URL
	if w.records[url] != nil || w.attempts[url] >= reviewAttempts {
		return nil
	}
	issue := job.issues[0]
	inst, archived := m.findTicketSession(issue)
	for _, other := range job.issues[1:] {
		if inst != nil {
			break
		}
		if inst, archived = m.findTicketSession(other); inst != nil {
			issue = other
		}
	}
	prompt := strings.NewReplacer("{PR_URL}", url, "{ISSUE_ID}", issue.Identifier).Replace(w.cfg.Prompt)
	reason := fmt.Sprintf("review of %s by %s", url, job.pr.Author)

	switch {
	case inst == nil:
		if m.list.NumInstances() >= m.instanceLimit() {
			return nil
		}
		cmd, err := m.spawnTicketWith(issue, false, m.reviewProgram(prompt), reason)
		if err != nil {
			w.attempts[url]++
			return m.handleError(err)
		}
		inst, _ = m.findTicketSession(issue)
		inst.ForReview, inst.ReviewPR, inst.NewsAt = true, job.pr.Number, time.Now()
		w.inflight[inst] = job
		return tea.Batch(cmd, m.instanceChanged())

	case archived:
		refreshTicketDetails([]linear.Issue{issue}, []*session.Instance{inst})
		reopen(inst)
		// Archived by hand while its ticket is in the view: the ticket is still the user's.
		inst.ForReview = !inst.InView
		inst.ReviewPR, inst.NewsAt = job.pr.Number, time.Now()
		w.inflight[inst] = job
		return m.restoreSession(inst, prompt, reason)
	}

	if _, starting := w.inflight[inst]; starting || m.delivering[inst] || inst.Restoring || inst.Pausing ||
		inst.Status == session.Loading || inst.Attached() {
		return nil
	}
	if inst.Paused() && !inst.InWeb {
		inst.ReviewPR, inst.NewsAt = job.pr.Number, time.Now()
		w.inflight[inst] = job
		return m.resumeInBackground(inst, prompt, reason)
	}
	if !takesPrompt(inst) {
		return nil
	}
	m.delivering[inst] = true
	w.inflight[inst] = job
	send := m.sender(inst, prompt)
	return func() tea.Msg {
		skipped, err := send()
		return reviewSentMsg{instance: inst, skipped: skipped && err == nil, err: err}
	}
}

// reviewProgram is the command of a new session that starts with the review: the same
// Claude Code binary ticket sessions use, with the review prompt.
func (m *home) reviewProgram(prompt string) string {
	binary := "claude"
	if fields := strings.Fields(m.dispatcher.cfg.Spawn.Program); len(fields) > 0 {
		binary = fields[0]
	}
	return binary + " " + session.ShellQuote(prompt)
}

func (m *home) handleReviewSent(msg reviewSentMsg) tea.Cmd {
	inst := msg.instance
	delete(m.delivering, inst)
	if msg.skipped {
		delete(m.reviews.inflight, inst)
		return nil
	}
	if msg.err == nil {
		inst.ReviewPR = m.reviews.inflight[inst].pr.Number
		markNews(inst)
	}
	cmd := m.reviewStarted(inst, msg.err)
	if msg.err != nil {
		return tea.Batch(cmd, m.handleError(fmt.Errorf("sending a review to %s: %w", inst.Title, msg.err)))
	}
	if err := m.saveInstances(); err != nil {
		return tea.Batch(cmd, m.handleError(err))
	}
	return cmd
}

// reviewStarted settles the review inst was being started, resumed or typed into for,
// if any: recorded when that worked, tried again on a later poll when it failed.
func (m *home) reviewStarted(inst *session.Instance, err error) tea.Cmd {
	w := m.reviews
	if w == nil {
		return nil
	}
	job, ok := w.inflight[inst]
	if !ok {
		return nil
	}
	delete(w.inflight, inst)
	url := job.pr.URL
	if err != nil {
		w.attempts[url]++
		log.WarningLog.Printf("%s: review of %s did not start (attempt %d of %d): %v",
			inst.Title, url, w.attempts[url], reviewAttempts, err)
		return nil
	}
	log.InfoLog.Printf("%s: review of %s by %s handed over (head %s)", inst.Title, url, job.pr.Author, job.pr.HeadSHA)
	w.records[url] = &reviewRecord{
		Repo: w.cfg.Repo, Number: job.pr.Number, Title: job.pr.Title, Author: job.pr.Author,
		Ticket: inst.IssueID, Session: inst.Title, HeadSHA: job.pr.HeadSHA, RequestedAt: time.Now(),
	}
	if err := w.save(); err != nil {
		return m.handleError(err)
	}
	return nil
}

// noteReviewOpened records that the user opened inst, and so saw its reviews.
func (m *home) noteReviewOpened(inst *session.Instance) {
	if m.reviews == nil {
		return
	}
	changed := false
	for _, r := range m.reviews.records {
		if r.Session == inst.Title {
			r.OpenedAt = time.Now()
			changed = true
		}
	}
	if changed {
		if err := m.reviews.save(); err != nil {
			log.ErrorLog.Printf("saving reviews: %v", err)
		}
	}
}

// claimReviewSessions turns review sessions whose ticket is now in the view into regular
// ticket sessions: the ticket is the user's, so the session is told to take it up.
func (m *home) claimReviewSessions(view []linear.Issue) bool {
	changed := false
	for _, inst := range m.list.GetInstances() {
		if !inst.ForReview || !slices.ContainsFunc(view, func(is linear.Issue) bool { return ticketMatches(inst, is) }) {
			continue
		}
		log.InfoLog.Printf("%s: ticket came into the view; the review session takes it up", inst.Title)
		inst.ForReview, inst.ReviewNote = false, ""
		inst.LinearSeenAt = time.Now() // the prompt has it read the comments
		changed = true
		if _, err := QueueMessage(inst.Title, m.resumePrompt(inst.IssueID), "cs review watch", false); err != nil {
			log.ErrorLog.Printf("%s: queueing the resume prompt: %v", inst.Title, err)
		}
	}
	return changed
}

// PreviewReviews prints what the review watcher would do now, without doing it.
func PreviewReviews(ctx context.Context, cfg *config.Config, instances []session.InstanceData) error {
	rc := cfg.ReviewWatch
	fmt.Printf("\nReview watch: enabled %v, repo %s, team %s\n", rc.Enabled, rc.Repo, rc.Team)
	_, records, err := loadReviews()
	if err != nil {
		return err
	}
	prs, err := github.SearchOpenPRs(ctx, rc.Repo, rc.Team)
	if err != nil {
		return err
	}
	client := linear.NewClient(cfg.LinearAPIKey())
	done := linear.DoneRule{StateTypes: cfg.Linear.DoneStateTypes, StateIDs: cfg.Linear.DoneStateIDs}
	for _, pr := range prs {
		ids := reviewTickets(pr, rc.Team)
		if len(ids) == 0 {
			continue
		}
		action := "new session"
		if r := records[pr.URL]; r != nil {
			action = "already reviewed in " + r.Session
		} else {
			var open []string
			for _, id := range ids {
				issue, err := client.IssueByIdentifier(ctx, id)
				if err != nil {
					return fmt.Errorf("looking up %s: %w", id, err)
				}
				if !done.IsDone(issue) {
					open = append(open, id)
				}
			}
			if len(open) == 0 {
				action = "skipped: ticket is done"
			}
			for _, d := range instances {
				if slices.Contains(open, d.IssueID) {
					action = "send to session " + d.Title
					if d.Archived {
						action = "restore archived session " + d.Title
					}
					break
				}
			}
		}
		fmt.Printf("  #%d %s %-18s %s\n      -> %s\n", pr.Number, strings.Join(ids, ","), pr.Author, pr.Title, action)
	}
	return nil
}
