package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
)

// OpenPR is an open pull request found by SearchOpenPRs.
type OpenPR struct {
	URL     string
	Number  int
	Title   string
	Branch  string
	HeadSHA string
	Author  string
	Draft   bool
	// Mine is true when the gh login raised it.
	Mine bool
}

const searchQuery = `query($q: String!, $after: String) {
  search(query: $q, type: ISSUE, first: 100, after: $after) {
    pageInfo { hasNextPage endCursor }
    nodes { ... on PullRequest {
      url number title headRefName headRefOid isDraft viewerDidAuthor author { login }
    } }
  }
}`

// SearchOpenPRs returns the repo's open, non-draft pull requests by other people that
// mention term anywhere (title, body or comments), newest first. Callers narrow it down.
func SearchOpenPRs(ctx context.Context, repo, term string) ([]OpenPR, error) {
	q := fmt.Sprintf("repo:%s is:pr is:open draft:false -author:@me sort:created-desc %s", repo, term)
	var out []OpenPR
	after := ""
	for {
		args := []string{"api", "graphql", "-f", "query=" + searchQuery, "-f", "q=" + q}
		if after != "" {
			args = append(args, "-f", "after="+after)
		}
		cmd := exec.CommandContext(ctx, "gh", args...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		body, err := cmd.Output()
		if err != nil {
			return out, fmt.Errorf("gh api graphql: %v: %s", err, strings.TrimSpace(stderr.String()))
		}
		prs, next, err := parseSearch(body)
		if err != nil {
			return out, err
		}
		out = append(out, prs...)
		if next == "" {
			return out, nil
		}
		after = next
	}
}

// parseSearch reads one page of results and the cursor of the next ("" = last page).
func parseSearch(body []byte) (prs []OpenPR, next string, err error) {
	var resp struct {
		Data struct {
			Search struct {
				PageInfo struct {
					HasNextPage bool   `json:"hasNextPage"`
					EndCursor   string `json:"endCursor"`
				} `json:"pageInfo"`
				Nodes []struct {
					URL         string `json:"url"`
					Number      int    `json:"number"`
					Title       string `json:"title"`
					HeadRefName string `json:"headRefName"`
					HeadRefOid  string `json:"headRefOid"`
					IsDraft     bool   `json:"isDraft"`
					Mine        bool   `json:"viewerDidAuthor"`
					Author      *struct {
						Login string `json:"login"`
					} `json:"author"`
				} `json:"nodes"`
			} `json:"search"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, "", fmt.Errorf("parse gh api graphql output: %w", err)
	}
	for _, n := range resp.Data.Search.Nodes {
		pr := OpenPR{URL: n.URL, Number: n.Number, Title: n.Title, Branch: n.HeadRefName,
			HeadSHA: n.HeadRefOid, Draft: n.IsDraft, Mine: n.Mine, Author: "a deleted account"}
		if n.Author != nil {
			pr.Author = n.Author.Login
		}
		if pr.URL != "" {
			prs = append(prs, pr)
		}
	}
	if page := resp.Data.Search.PageInfo; page.HasNextPage {
		next = page.EndCursor
	}
	return prs, next, nil
}
