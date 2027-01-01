package session

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// ReviewUse is what the transcript says about one review a session was asked for.
type ReviewUse struct {
	// Found is false when the transcript does not have the request: it never got there.
	Found bool
	// Wrote means someone wrote in the session after the request and before the next
	// one; without the request, that they ever wrote in it.
	Wrote bool
	// NeedsChanges means the last verdict given was "needs changes" or the like.
	NeedsChanges bool
}

var reviewVerdict = regexp.MustCompile(`(?i)\bverdict[\s*_:.#\d]*(looks|needs|cannot)\b`)

// ReadReviewUse reads, from the transcript of conversation id run in worktreeDir, what
// became of the review of each PR. prompt is how every review request starts.
func ReadReviewUse(worktreeDir, id, prompt string, urls []string) (map[string]ReviewUse, error) {
	dir, err := ClaudeProjectDir(worktreeDir)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(filepath.Join(dir, id+".jsonl"))
	if err != nil {
		return nil, err
	}
	defer f.Close()

	prompt = strings.Join(strings.Fields(prompt), " ")
	uses := make(map[string]ReviewUse)
	current := "" // the PR asked about last
	wrote := false
	for r := bufio.NewReader(f); ; {
		line, err := r.ReadBytes('\n')
		if who, text := transcriptText(line); text != "" {
			flat := strings.Join(strings.Fields(text), " ")
			use := uses[current]
			switch {
			case who == "user" && prompt != "" && strings.HasPrefix(flat, prompt):
				current = ""
				for _, url := range urls {
					// Not /pull/12 in /pull/123.
					if k := strings.Index(flat, url); k >= 0 && !startsWithDigit(flat[k+len(url):]) {
						current = url
					}
				}
				use = ReviewUse{Found: true}
			case who == "user":
				use.Wrote, wrote = true, true
			default:
				if all := reviewVerdict.FindAllStringSubmatch(text, -1); all != nil {
					use.NeedsChanges = strings.EqualFold(all[len(all)-1][1], "needs")
				}
			}
			if current != "" {
				uses[current] = use
			}
		}
		if errors.Is(err, io.EOF) {
			for _, url := range urls {
				if !uses[url].Found {
					uses[url] = ReviewUse{Wrote: wrote}
				}
			}
			return uses, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

func startsWithDigit(s string) bool { return s != "" && s[0] >= '0' && s[0] <= '9' }

// transcriptText returns what the user or Claude said in a transcript line, and which of
// them. Entries Claude Code wrote itself (tool results, summaries, task notifications)
// have none.
func transcriptText(line []byte) (who, text string) {
	if !bytes.Contains(line, []byte(`"type":"user"`)) && !bytes.Contains(line, []byte(`"type":"assistant"`)) {
		return "", ""
	}
	var e struct {
		Type             string
		IsMeta           bool
		IsSidechain      bool
		IsCompactSummary bool
		Origin           *struct{ Kind string }
		Message          struct{ Content json.RawMessage }
	}
	if json.Unmarshal(line, &e) != nil || e.IsMeta || e.IsSidechain || e.IsCompactSummary ||
		e.Type != "user" && e.Type != "assistant" || e.Origin != nil && e.Origin.Kind != "human" {
		return "", ""
	}
	if json.Unmarshal(e.Message.Content, &text) != nil {
		var blocks []struct{ Type, Text string }
		if json.Unmarshal(e.Message.Content, &blocks) != nil {
			return "", ""
		}
		for _, b := range blocks {
			if b.Type == "text" {
				text += b.Text + "\n"
			}
		}
	}
	text = strings.TrimSpace(text)
	if e.Type == "user" && (strings.HasPrefix(text, "<local-command-") || strings.HasPrefix(text, "<bash-std") ||
		strings.HasPrefix(text, "<task-notification")) {
		return "", ""
	}
	return e.Type, text
}
