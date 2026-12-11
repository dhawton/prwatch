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
	"path"
	"sort"
	"strings"
	"sync"
	"time"
)

const graphqlURL = "https://api.github.com/graphql"

// GitHub computes reviewDecision and mergeStateStatus on the fly, and one query
// asking for all of it runs close to GitHub's 10 second limit (504). So we ask
// in pieces: details and review state in parallel, then the check list only
// for PRs whose checks have not all passed, then the slow merge state only
// for the PRs that could be ready to merge.
const detailQuery = `
query($open: String!, $merged: String!) {
  rateLimit { cost remaining resetAt }
  open: search(query: $open, type: ISSUE, first: 100) {
    nodes { ... on PullRequest {
      id number title url isDraft createdAt baseRefName headRefName
      mergeQueueEntry { position }
      repository { nameWithOwner viewerPermission }
      latestReviews(first: 30) { nodes { state submittedAt author { login } } }
      reviewRequests(first: 30) { nodes { requestedReviewer { ... on User { login } } } }
      commits(last: 1) { nodes { commit { committedDate
        statusCheckRollup { state }
        status { tide: context(name: "tide") { __typename context state description } }
      } } }
    } }
  }
  merged: search(query: $merged, type: ISSUE, first: 50) {
    nodes { ... on PullRequest { number title url createdAt mergedAt repository { nameWithOwner } } }
  }
}`

const reviewQuery = `
query($open: String!) {
  rateLimit { cost remaining resetAt }
  open: search(query: $open, type: ISSUE, first: 100) {
    nodes { ... on PullRequest { id reviewDecision mergeable } }
  }
}`

// The full check list is heavy, so it is asked only for PRs whose checks
// have not all passed.
const checksQuery = `
query($ids: [ID!]!) {
  rateLimit { cost remaining resetAt }
  nodes(ids: $ids) { ... on PullRequest { id
    commits(last: 1) { nodes { commit { statusCheckRollup { contexts(first: 100) { nodes {
      __typename
      ... on CheckRun { name status conclusion }
      ... on StatusContext { context state description }
    } } } } } }
  } }
}`

const mergeStateQuery = `
query($ids: [ID!]!) {
  rateLimit { cost remaining resetAt }
  nodes(ids: $ids) { ... on PullRequest { id mergeStateStatus } }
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
	Opened time.Time `json:"opened"`
	// StackedOn is the PR this one is stacked on, in the same repo.
	StackedOn int `json:"stacked_on,omitempty"`
	// Reply means someone commented and is waiting on you.
	Reply bool `json:"reply,omitempty"`
	// ID is GitHub's node ID, what /api/ack takes.
	ID string `json:"id,omitempty"`

	// The color and status before reply-needed, for an ack.
	baseColor  Color
	baseStatus string
}

type checkContext struct {
	Typename    string `json:"__typename"`
	Name        string `json:"name"`
	Status      string `json:"status"`
	Conclusion  string `json:"conclusion"`
	Context     string `json:"context"`
	State       string `json:"state"`
	Description string `json:"description"`
}

type repoRef struct {
	NameWithOwner    string `json:"nameWithOwner"`
	ViewerPermission string `json:"viewerPermission"`
}

type openPR struct {
	ID               string    `json:"id"`
	Number           int       `json:"number"`
	Title            string    `json:"title"`
	URL              string    `json:"url"`
	IsDraft          bool      `json:"isDraft"`
	BaseRefName      string    `json:"baseRefName"`
	HeadRefName      string    `json:"headRefName"`
	ReviewDecision   string    `json:"reviewDecision"`
	Mergeable        string    `json:"mergeable"`
	MergeStateStatus string    `json:"mergeStateStatus"`
	CreatedAt        time.Time `json:"createdAt"`
	Repository       repoRef   `json:"repository"`
	MergeQueueEntry  *struct {
		Position int `json:"position"`
	} `json:"mergeQueueEntry"`
	// StackedOn is N when the PR targets open PR #N's branch.
	StackedOn     int `json:"-"`
	LatestReviews struct {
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
		Status            *struct {
			Tide *checkContext `json:"tide"`
		} `json:"status"`
	} `json:"commit"`
}

type rollup struct {
	State    string `json:"state"`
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

// needsChecks reports whether the PR has checks that have not all passed.
func (p openPR) needsChecks() bool {
	if len(p.Commits.Nodes) == 0 || p.Commits.Nodes[0].Commit.StatusCheckRollup == nil {
		return false
	}
	return p.Commits.Nodes[0].Commit.StatusCheckRollup.State != "SUCCESS"
}

// tide returns the head commit's tide status, or nil.
func (p openPR) tide() *checkContext {
	if len(p.Commits.Nodes) > 0 {
		if s := p.Commits.Nodes[0].Commit.Status; s != nil && s.Tide != nil {
			return s.Tide
		}
	}
	for _, c := range p.contexts() {
		if c.Typename == "StatusContext" && strings.EqualFold(c.Context, "tide") {
			return &c
		}
	}
	return nil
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
	CreatedAt  time.Time  `json:"createdAt"`
	MergedAt   *time.Time `json:"mergedAt"`
	Repository repoRef    `json:"repository"`
}

type detailData struct {
	RateLimit RateLimit `json:"rateLimit"`
	Open      struct {
		Nodes []*openPR `json:"nodes"`
	} `json:"open"`
	Merged struct {
		Nodes []*mergedPR `json:"nodes"`
	} `json:"merged"`
}

type reviewData struct {
	RateLimit RateLimit `json:"rateLimit"`
	Open      struct {
		Nodes []struct {
			ID             string `json:"id"`
			ReviewDecision string `json:"reviewDecision"`
			Mergeable      string `json:"mergeable"`
		} `json:"nodes"`
	} `json:"open"`
}

type checksData struct {
	RateLimit RateLimit `json:"rateLimit"`
	Nodes     []struct {
		ID      string `json:"id"`
		Commits struct {
			Nodes []commitNode `json:"nodes"`
		} `json:"commits"`
	} `json:"nodes"`
}

type mergeStateData struct {
	RateLimit RateLimit `json:"rateLimit"`
	Nodes     []struct {
		ID               string `json:"id"`
		MergeStateStatus string `json:"mergeStateStatus"`
	} `json:"nodes"`
}

// add folds another call into the budget: costs add up, remaining is the latest.
func (r *RateLimit) add(o RateLimit) {
	r.Cost += o.Cost
	if r.ResetAt.IsZero() || o.Remaining < r.Remaining {
		r.Remaining, r.ResetAt = o.Remaining, o.ResetAt
	}
}

// GitHub fetches and classifies the viewer's PRs.
type GitHub struct {
	HTTP         *http.Client
	Token        func() (string, error)
	MergedWindow time.Duration
	ReviewGates  map[string]bool
	// TideRepos are owner/name patterns (path.Match) where Prow's tide merges.
	TideRepos []string
	// Bots are logins (lower case) whose comments never need a reply.
	Bots       map[string]bool
	ReplyEvery time.Duration

	// AckFile keeps acknowledged replies across restarts; empty keeps them in memory.
	AckFile string

	replyMu  sync.Mutex
	replyIDs map[string]time.Time
	replyAt  time.Time

	ackMu sync.Mutex
	acks  map[string]time.Time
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

// errRetry marks a failure worth one more try: a timeout or 502/503/504.
type errRetry struct{ error }

// gql runs one query into out, retrying once after a short wait when GitHub
// times out.
func (g *GitHub) gql(ctx context.Context, query string, vars map[string]any, out any) error {
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(2 * time.Second):
			}
		}
		err = g.gqlOnce(ctx, query, vars, out)
		var retry errRetry
		if !errors.As(err, &retry) {
			return err
		}
	}
	return err
}

func (g *GitHub) gqlOnce(ctx context.Context, query string, vars map[string]any, out any) error {
	body, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return err
	}
	token, err := g.Token()
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, graphqlURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "prwatch")

	resp, err := g.HTTP.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		return errRetry{err}
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return errRetry{fmt.Errorf("github: %s", resp.Status)}
	default:
		return fmt.Errorf("github: %s", resp.Status)
	}
	var r struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return fmt.Errorf("github: decode: %w", err)
	}
	if len(r.Errors) > 0 {
		err := fmt.Errorf("github: %s", r.Errors[0].Message)
		if strings.Contains(strings.ToLower(r.Errors[0].Message), "timeout") ||
			strings.Contains(strings.ToLower(r.Errors[0].Message), "timed out") {
			return errRetry{err}
		}
		return err
	}
	return json.Unmarshal(r.Data, out)
}

// Fetch returns rows sorted green, red, yellow, gray, blue, oldest PR first inside each color.
func (g *GitHub) Fetch(ctx context.Context) ([]Row, RateLimit, error) {
	since := time.Now().UTC().Add(-g.MergedWindow)
	openQ := "is:pr is:open author:@me archived:false"
	mergedQ := "is:pr is:merged author:@me merged:>=" + since.Format("2006-01-02T15:04:05") + "+00:00"

	var details detailData
	var reviews reviewData
	var reviewErr error
	var replyIDs map[string]time.Time
	var replyRL RateLimit
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		reviewErr = g.gql(ctx, reviewQuery, map[string]any{"open": openQ}, &reviews)
	}()
	go func() {
		defer wg.Done()
		replyIDs, replyRL = g.replies(ctx, openQ)
	}()
	detailErr := g.gql(ctx, detailQuery, map[string]any{"open": openQ, "merged": mergedQ}, &details)
	wg.Wait()
	if err := errors.Join(detailErr, reviewErr); err != nil {
		return nil, RateLimit{}, err
	}
	var rl RateLimit
	rl.add(details.RateLimit)
	rl.add(reviews.RateLimit)
	if !replyRL.ResetAt.IsZero() {
		rl.add(replyRL)
	}

	byID := map[string]*openPR{}
	for _, pr := range details.Open.Nodes {
		if pr != nil && pr.ID != "" {
			byID[pr.ID] = pr
		}
	}
	for _, r := range reviews.Open.Nodes {
		if pr := byID[r.ID]; pr != nil {
			pr.ReviewDecision, pr.Mergeable = r.ReviewDecision, r.Mergeable
		}
	}

	markStacked(details.Open.Nodes)

	var checkIDs []string
	for id, pr := range byID {
		if pr.needsChecks() {
			checkIDs = append(checkIDs, id)
		}
	}
	if len(checkIDs) > 0 {
		var checks checksData
		if err := g.gql(ctx, checksQuery, map[string]any{"ids": checkIDs}, &checks); err != nil {
			return nil, rl, err
		}
		rl.add(checks.RateLimit)
		for _, n := range checks.Nodes {
			pr := byID[n.ID]
			if pr == nil || len(n.Commits.Nodes) == 0 || n.Commits.Nodes[0].Commit.StatusCheckRollup == nil {
				continue
			}
			pr.Commits.Nodes[0].Commit.StatusCheckRollup.Contexts = n.Commits.Nodes[0].Commit.StatusCheckRollup.Contexts
		}
	}

	// Only PRs that pass everything else need the slow merge state.
	var ids []string
	for id, pr := range byID {
		if _, s := Classify(*pr, g.ReviewGates); s == statusCheckingMerge {
			ids = append(ids, id)
		}
	}
	if len(ids) > 0 {
		var states mergeStateData
		if err := g.gql(ctx, mergeStateQuery, map[string]any{"ids": ids}, &states); err != nil {
			return nil, rl, err
		}
		rl.add(states.RateLimit)
		for _, n := range states.Nodes {
			if pr := byID[n.ID]; pr != nil {
				pr.MergeStateStatus = n.MergeStateStatus
			}
		}
	}

	var rows []Row
	for _, pr := range details.Open.Nodes {
		if pr == nil || pr.Number == 0 {
			continue
		}
		color, status := Classify(*pr, g.ReviewGates)
		if g.tideMerging(*pr) {
			color, status = Queued, "in merge pool\nwaiting on tide"
		}
		reply := g.waiting(pr.ID, replyIDs[pr.ID])
		row := Row{Repo: pr.Repository.NameWithOwner, Number: pr.Number, Title: pr.Title, URL: pr.URL,
			Opened: pr.CreatedAt, StackedOn: pr.StackedOn, Reply: reply, ID: pr.ID, baseColor: color, baseStatus: status}
		row.Color, row.Status = withReply(color, status, reply)
		rows = append(rows, row)
	}
	for _, pr := range details.Merged.Nodes {
		if pr == nil || pr.MergedAt == nil || pr.MergedAt.Before(since) {
			continue
		}
		rows = append(rows, Row{Color: Blue, Status: "merged", Repo: pr.Repository.NameWithOwner, Number: pr.Number,
			Title: pr.Title, URL: pr.URL, Opened: pr.CreatedAt})
	}
	sortRows(rows)
	return rows, rl, nil
}

// sortRows orders rows by color, oldest PR first inside each color.
func sortRows(rows []Row) {
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Color.rank() != rows[j].Color.rank() {
			return rows[i].Color.rank() < rows[j].Color.rank()
		}
		return rows[i].Opened.Before(rows[j].Opened)
	})
}

// markStacked sets StackedOn for PRs whose base is another open PR's branch.
// Branch rules (required reviews) don't cover those branches, so GitHub calls
// them clean with no review. Release branches are not touched.
func markStacked(prs []*openPR) {
	heads := map[string]int{}
	for _, pr := range prs {
		if pr != nil {
			heads[pr.Repository.NameWithOwner+"\x00"+pr.HeadRefName] = pr.Number
		}
	}
	for _, pr := range prs {
		if pr == nil || pr.BaseRefName == "" {
			continue
		}
		if n := heads[pr.Repository.NameWithOwner+"\x00"+pr.BaseRefName]; n != 0 && n != pr.Number {
			pr.StackedOn = n
		}
	}
}

// tideMerging reports whether tide has the PR in its merge pool: approved,
// checks green, and only waiting for tide to merge it.
func (g *GitHub) tideMerging(pr openPR) bool {
	repo := strings.ToLower(pr.Repository.NameWithOwner)
	match := false
	for _, p := range g.TideRepos {
		if ok, _ := path.Match(p, repo); ok {
			match = true
			break
		}
	}
	if !match {
		return false
	}
	t := pr.tide()
	return t != nil && strings.HasPrefix(t.Description, "In merge pool")
}
