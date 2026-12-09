package main

import (
	"context"
	"strings"
	"time"
)

// replyQuery costs about 5x the other queries, so Fetch runs it only every
// ReplyEvery and keeps the answer in between.
const replyQuery = `
query($open: String!) {
  rateLimit { cost remaining resetAt }
  open: search(query: $open, type: ISSUE, first: 100) {
    nodes { ... on PullRequest {
      id author { login }
      commits(last: 1) { nodes { commit { committedDate } } }
      comments(last: 5) { nodes { createdAt author { __typename login } } }
      reviews(last: 10) { nodes { submittedAt body author { __typename login } } }
      reviewThreads(last: 20) { nodes { isResolved comments(last: 1) { nodes { createdAt author { __typename login } } } } }
    } }
  }
}`

type actor struct {
	Typename string `json:"__typename"`
	Login    string `json:"login"`
}

type note struct {
	CreatedAt   time.Time `json:"createdAt"`
	SubmittedAt time.Time `json:"submittedAt"`
	Body        *string   `json:"body"`
	Author      actor     `json:"author"`
}

func (n note) at() time.Time {
	if n.SubmittedAt.IsZero() {
		return n.CreatedAt
	}
	return n.SubmittedAt
}

type replyPR struct {
	ID      string `json:"id"`
	Author  actor  `json:"author"`
	Commits struct {
		Nodes []commitNode `json:"nodes"`
	} `json:"commits"`
	Comments struct {
		Nodes []note `json:"nodes"`
	} `json:"comments"`
	Reviews struct {
		Nodes []note `json:"nodes"`
	} `json:"reviews"`
	ReviewThreads struct {
		Nodes []struct {
			IsResolved bool `json:"isResolved"`
			Comments   struct {
				Nodes []note `json:"nodes"`
			} `json:"comments"`
		} `json:"nodes"`
	} `json:"reviewThreads"`
}

type replyData struct {
	RateLimit RateLimit `json:"rateLimit"`
	Open      struct {
		Nodes []replyPR `json:"nodes"`
	} `json:"open"`
}

// person reports whether a comment came from a human, not a bot.
func (g *GitHub) person(a actor) bool {
	l := strings.ToLower(a.Login)
	return a.Typename != "Bot" && l != "" && !strings.HasSuffix(l, "-bot") &&
		!strings.HasSuffix(l, "[bot]") && !g.Bots[l]
}

// needsReply is true when someone else left a comment after your last
// comment or push, or left the last word in a thread that is still open.
// A review with no text is not a comment; its thread comments count instead.
func (g *GitHub) needsReply(p replyPR) bool {
	me := p.Author.Login
	var mine time.Time
	if len(p.Commits.Nodes) > 0 {
		mine = p.Commits.Nodes[0].Commit.CommittedDate
	}
	var notes []note
	notes = append(notes, p.Comments.Nodes...)
	for _, r := range p.Reviews.Nodes {
		if r.Author.Login == me || (r.Body != nil && strings.TrimSpace(*r.Body) != "") {
			notes = append(notes, r)
		}
	}
	for _, n := range notes {
		if n.Author.Login == me && n.at().After(mine) {
			mine = n.at()
		}
	}
	for _, n := range notes {
		if n.Author.Login != me && g.person(n.Author) && n.at().After(mine) {
			return true
		}
	}
	for _, t := range p.ReviewThreads.Nodes {
		if t.IsResolved || len(t.Comments.Nodes) == 0 {
			continue
		}
		if last := t.Comments.Nodes[0].Author; last.Login != me && g.person(last) {
			return true
		}
	}
	return false
}

// replies returns the IDs of open PRs that need a reply, refreshed at most
// every ReplyEvery. A failed refresh keeps the last answer.
func (g *GitHub) replies(ctx context.Context, openQ string) (map[string]bool, RateLimit) {
	g.replyMu.Lock()
	defer g.replyMu.Unlock()
	if g.replyIDs != nil && time.Since(g.replyAt) < g.ReplyEvery {
		return g.replyIDs, RateLimit{}
	}
	var d replyData
	if err := g.gql(ctx, replyQuery, map[string]any{"open": openQ}, &d); err != nil {
		return g.replyIDs, RateLimit{}
	}
	ids := map[string]bool{}
	for _, p := range d.Open.Nodes {
		if p.ID != "" && g.needsReply(p) {
			ids[p.ID] = true
		}
	}
	g.replyIDs, g.replyAt = ids, time.Now()
	return ids, d.RateLimit
}
