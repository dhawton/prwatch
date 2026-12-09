package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"
)

const graphqlURL = "https://api.github.com/graphql"

const prQuery = `
query($open: String!, $merged: String!) {
  rateLimit { cost remaining resetAt }
  open: search(query: $open, type: ISSUE, first: 100) {
    nodes { ... on PullRequest {
      number title url isDraft reviewDecision mergeable mergeStateStatus updatedAt
      repository { nameWithOwner viewerPermission }
      latestReviews(first: 30) { nodes { state submittedAt author { login } } }
      reviewRequests(first: 30) { nodes { requestedReviewer { ... on User { login } } } }
      commits(last: 1) { nodes { commit { committedDate statusCheckRollup { contexts(first: 100) { nodes {
        __typename
        ... on CheckRun { name status conclusion }
        ... on StatusContext { context state }
      } } } } } }
    } }
  }
  merged: search(query: $merged, type: ISSUE, first: 50) {
    nodes { ... on PullRequest { number title url mergedAt repository { nameWithOwner } } }
  }
}`

// RateLimit is GitHub's GraphQL budget after the last call.
type RateLimit struct {
	Cost      int       `json:"cost"`
	Remaining int       `json:"remaining"`
	ResetAt   time.Time `json:"resetAt"`
}

// Row is one line on the page.
type Row struct {
	Color  Color     `json:"color"`
	Status string    `json:"status"`
	Repo   string    `json:"repo"`
	Number int       `json:"number"`
	Title  string    `json:"title"`
	URL    string    `json:"url"`
	When   time.Time `json:"when"`
}

type checkContext struct {
	Typename   string `json:"__typename"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	Context    string `json:"context"`
	State      string `json:"state"`
}

type repoRef struct {
	NameWithOwner    string `json:"nameWithOwner"`
	ViewerPermission string `json:"viewerPermission"`
}

type openPR struct {
	Number           int       `json:"number"`
	Title            string    `json:"title"`
	URL              string    `json:"url"`
	IsDraft          bool      `json:"isDraft"`
	ReviewDecision   string    `json:"reviewDecision"`
	Mergeable        string    `json:"mergeable"`
	MergeStateStatus string    `json:"mergeStateStatus"`
	UpdatedAt        time.Time `json:"updatedAt"`
	Repository       repoRef   `json:"repository"`
	LatestReviews    struct {
		Nodes []review `json:"nodes"`
	} `json:"latestReviews"`
	ReviewRequests struct {
		Nodes []struct {
			RequestedReviewer struct {
				Login string `json:"login"`
			} `json:"requestedReviewer"`
		} `json:"nodes"`
	} `json:"reviewRequests"`
	Commits struct {
		Nodes []commitNode `json:"nodes"`
	} `json:"commits"`
}

type review struct {
	State       string    `json:"state"`
	SubmittedAt time.Time `json:"submittedAt"`
	Author      struct {
		Login string `json:"login"`
	} `json:"author"`
}

type commitNode struct {
	Commit struct {
		CommittedDate     time.Time `json:"committedDate"`
		StatusCheckRollup *rollup   `json:"statusCheckRollup"`
	} `json:"commit"`
}

type rollup struct {
	Contexts struct {
		Nodes []checkContext `json:"nodes"`
	} `json:"contexts"`
}

func (p openPR) contexts() []checkContext {
	if len(p.Commits.Nodes) == 0 || p.Commits.Nodes[0].Commit.StatusCheckRollup == nil {
		return nil
	}
	return p.Commits.Nodes[0].Commit.StatusCheckRollup.Contexts.Nodes
}

// awaitingReReview reports whether every reviewer who requested changes has
// either been asked to review again or has a newer commit to look at. GitHub
// drops a re-requested reviewer from latestReviews, so a change request with
// none left there but an open review request also counts.
func (p openPR) awaitingReReview() bool {
	requested := map[string]bool{}
	for _, r := range p.ReviewRequests.Nodes {
		if r.RequestedReviewer.Login != "" {
			requested[r.RequestedReviewer.Login] = true
		}
	}
	var head time.Time
	if len(p.Commits.Nodes) > 0 {
		head = p.Commits.Nodes[0].Commit.CommittedDate
	}
	blocking := 0
	for _, r := range p.LatestReviews.Nodes {
		if r.State != "CHANGES_REQUESTED" {
			continue
		}
		blocking++
		if !requested[r.Author.Login] && !head.After(r.SubmittedAt) {
			return false
		}
	}
	return blocking > 0 || len(requested) > 0
}

type mergedPR struct {
	Number     int        `json:"number"`
	Title      string     `json:"title"`
	URL        string     `json:"url"`
	MergedAt   *time.Time `json:"mergedAt"`
	Repository repoRef    `json:"repository"`
}

type queryResponse struct {
	Data struct {
		RateLimit RateLimit `json:"rateLimit"`
		Open      struct {
			Nodes []*openPR `json:"nodes"`
		} `json:"open"`
		Merged struct {
			Nodes []*mergedPR `json:"nodes"`
		} `json:"merged"`
	} `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

// GitHub fetches and classifies the viewer's PRs.
type GitHub struct {
	HTTP         *http.Client
	Token        func() (string, error)
	MergedWindow time.Duration
	ReviewGates  map[string]bool
}

// TokenSource returns GITHUB_TOKEN or GH_TOKEN, else asks the gh CLI.
func TokenSource() (string, error) {
	for _, k := range []string{"GITHUB_TOKEN", "GH_TOKEN"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v, nil
		}
	}
	out, err := exec.Command("gh", "auth", "token").Output()
	if err != nil {
		return "", errors.New("no token: set GITHUB_TOKEN or run gh auth login")
	}
	return strings.TrimSpace(string(out)), nil
}

// Fetch returns rows sorted green, red, yellow, blue, newest first inside each color.
func (g *GitHub) Fetch(ctx context.Context) ([]Row, RateLimit, error) {
	since := time.Now().UTC().Add(-g.MergedWindow)
	vars := map[string]string{
		"open":   "is:pr is:open author:@me archived:false",
		"merged": "is:pr is:merged author:@me merged:>=" + since.Format("2006-01-02T15:04:05") + "+00:00",
	}
	body, err := json.Marshal(map[string]any{"query": prQuery, "variables": vars})
	if err != nil {
		return nil, RateLimit{}, err
	}
	token, err := g.Token()
	if err != nil {
		return nil, RateLimit{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, graphqlURL, bytes.NewReader(body))
	if err != nil {
		return nil, RateLimit{}, err
	}
	req.Header.Set("Authorization", "bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "prwatch")

	resp, err := g.HTTP.Do(req)
	if err != nil {
		return nil, RateLimit{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, RateLimit{}, fmt.Errorf("github: %s", resp.Status)
	}
	var qr queryResponse
	if err := json.NewDecoder(resp.Body).Decode(&qr); err != nil {
		return nil, RateLimit{}, fmt.Errorf("github: decode: %w", err)
	}
	if len(qr.Errors) > 0 {
		return nil, qr.Data.RateLimit, fmt.Errorf("github: %s", qr.Errors[0].Message)
	}

	var rows []Row
	for _, pr := range qr.Data.Open.Nodes {
		if pr == nil || pr.Number == 0 {
			continue
		}
		color, status := Classify(*pr, g.ReviewGates)
		rows = append(rows, Row{color, status, pr.Repository.NameWithOwner, pr.Number, pr.Title, pr.URL, pr.UpdatedAt})
	}
	for _, pr := range qr.Data.Merged.Nodes {
		if pr == nil || pr.MergedAt == nil || pr.MergedAt.Before(since) {
			continue
		}
		rows = append(rows, Row{Blue, "merged", pr.Repository.NameWithOwner, pr.Number, pr.Title, pr.URL, *pr.MergedAt})
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Color.rank() != rows[j].Color.rank() {
			return rows[i].Color.rank() < rows[j].Color.rank()
		}
		return rows[i].When.After(rows[j].When)
	})
	return rows, qr.Data.RateLimit, nil
}
