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
// else's. It is archived once its PRs are closed and the user has opened it.

const (
	reviewsFileName = "reviews.json"
	// reviewAttempts is how often a review that fails to start is tried before it is
	// left alone until cs restarts.
	reviewAttempts = 3
	// reviewReadGrace keeps a review session around after it was last opened.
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
		}
	}
	if changed {
		if err := w.save(); err != nil {
			cmds = append(cmds, m.handleError(err))
		}
	}

	for _, inst := range append([]*session.Instance{}, m.list.GetInstances()...) {
		if m.reviewFinished(inst, time.Now()) {
			cmds = append(cmds, m.archiveSession(inst, "its reviewed PRs are closed and the review was opened", true),
				m.instanceChanged())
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

// reviewFinished reports whether inst was here only to review PRs that are all closed
// by now, and the user has opened it since and left it alone for a while.
func (m *home) reviewFinished(inst *session.Instance, now time.Time) bool {
	if !inst.ForReview || inst.InView || isBusy(inst) || m.delivering[inst] || inst.InWeb {
		return false
	}
	if _, starting := m.reviews.inflight[inst]; starting {
		return false
	}
	found := false
	for _, r := range m.reviews.records {
		if r.Session != inst.Title {
			continue
		}
		found = true
		if !r.Closed || r.OpenedAt.IsZero() || now.Sub(r.OpenedAt) < reviewReadGrace {
			return false
		}
	}
	return found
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
		inst.Status == session.Loading || inst.Attached() || inst.InWeb {
		return nil
	}
	if inst.Paused() {
		inst.ReviewPR, inst.NewsAt = job.pr.Number, time.Now()
		w.inflight[inst] = job
		return m.resumeInBackground(inst, prompt, reason)
	}
	if !acceptsPrompt(inst) {
		return nil
	}
	m.delivering[inst] = true
	w.inflight[inst] = job
	return func() tea.Msg {
		empty, err := inst.InputBoxEmpty()
		if err != nil || !empty {
			return reviewSentMsg{instance: inst, skipped: true}
		}
		return reviewSentMsg{instance: inst, err: inst.SendPrompt(prompt)}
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
		inst.ReviewPR, inst.NewsAt = m.reviews.inflight[inst].pr.Number, time.Now()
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
		inst.ForReview = false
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
