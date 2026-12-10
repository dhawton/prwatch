package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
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

// needsReply returns when someone else last left a comment after your last
// comment or push, or the last word in a thread that is still open. Zero
// means nothing waits on you. A review with no text is not a comment; its
// thread comments count instead.
func (g *GitHub) needsReply(p replyPR) time.Time {
	me := p.Author.Login
	var mine, last time.Time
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
		if n.Author.Login != me && g.person(n.Author) && n.at().After(mine) && n.at().After(last) {
			last = n.at()
		}
	}
	for _, t := range p.ReviewThreads.Nodes {
		if t.IsResolved || len(t.Comments.Nodes) == 0 {
			continue
		}
		if n := t.Comments.Nodes[0]; n.Author.Login != me && g.person(n.Author) && n.at().After(last) {
			last = n.at()
		}
	}
	return last
}

// replies returns, by PR ID, when the open PRs that need a reply got the
// comment that needs it, refreshed at most every ReplyEvery. A failed refresh
// keeps the last answer.
func (g *GitHub) replies(ctx context.Context, openQ string) (map[string]time.Time, RateLimit) {
	g.replyMu.Lock()
	defer g.replyMu.Unlock()
	if g.replyIDs != nil && time.Since(g.replyAt) < g.ReplyEvery {
		return g.replyIDs, RateLimit{}
	}
	var d replyData
	if err := g.gql(ctx, replyQuery, map[string]any{"open": openQ}, &d); err != nil {
		return g.replyIDs, RateLimit{}
	}
	ids := map[string]time.Time{}
	for _, p := range d.Open.Nodes {
		if t := g.needsReply(p); p.ID != "" && !t.IsZero() {
			ids[p.ID] = t
		}
	}
	g.replyIDs, g.replyAt = ids, time.Now()
	g.pruneAcks(ids)
	return ids, d.RateLimit
}

// Acknowledged replies. An ack holds the time of the comment you saw, so a
// newer comment on the same PR needs a reply again.

// LoadAcks reads AckFile. A missing file is no acks.
func (g *GitHub) LoadAcks() error {
	g.ackMu.Lock()
	defer g.ackMu.Unlock()
	g.acks = map[string]time.Time{}
	if g.AckFile == "" {
		return nil
	}
	b, err := os.ReadFile(g.AckFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(b, &g.acks)
}

// Ack hides PR id's reply-needed until someone comments again. It is false
// when the PR has nothing waiting on you.
func (g *GitHub) Ack(id string) bool {
	g.replyMu.Lock()
	t, ok := g.replyIDs[id]
	g.replyMu.Unlock()
	if !ok {
		return false
	}
	g.ackMu.Lock()
	defer g.ackMu.Unlock()
	if g.acks == nil {
		g.acks = map[string]time.Time{}
	}
	g.acks[id] = t
	g.saveAcks()
	return true
}

// waiting reports whether a reply from t still waits on you: t is set and
// newer than the comment you acknowledged.
func (g *GitHub) waiting(id string, t time.Time) bool {
	if t.IsZero() {
		return false
	}
	g.ackMu.Lock()
	defer g.ackMu.Unlock()
	return t.After(g.acks[id])
}

// pruneAcks drops acks of PRs that no longer need a reply (closed, or you
// answered), so the file does not grow.
func (g *GitHub) pruneAcks(ids map[string]time.Time) {
	g.ackMu.Lock()
	defer g.ackMu.Unlock()
	n := len(g.acks)
	for id := range g.acks {
		if _, ok := ids[id]; !ok {
			delete(g.acks, id)
		}
	}
	if len(g.acks) != n {
		g.saveAcks()
	}
}

// saveAcks writes AckFile. Callers hold ackMu.
func (g *GitHub) saveAcks() {
	if g.AckFile == "" {
		return
	}
	b, _ := json.Marshal(g.acks)
	tmp := g.AckFile + ".tmp"
	err := os.MkdirAll(filepath.Dir(g.AckFile), 0o755)
	if err == nil {
		err = os.WriteFile(tmp, b, 0o644)
	}
	if err == nil {
		err = os.Rename(tmp, g.AckFile)
	}
	if err != nil {
		log.Printf("acks: %v", err)
	}
}
