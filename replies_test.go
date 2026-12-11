package main

import (
	"testing"
	"time"
)

func TestNeedsReply(t *testing.T) {
	g := &GitHub{Bots: map[string]bool{"istio-testing": true}}
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	hr := func(n int) time.Time { return t0.Add(time.Duration(n) * time.Hour) }
	me := actor{"User", "me"}
	nik := actor{"User", "nik"}
	text, empty := "looks off", ""

	base := func() replyPR {
		var p replyPR
		p.Author = me
		p.Commits.Nodes = []commitNode{{}}
		p.Commits.Nodes[0].Commit.CommittedDate = hr(1)
		return p
	}
	thread := func(p *replyPR, resolved bool, who actor) {
		p.ReviewThreads.Nodes = append(p.ReviewThreads.Nodes, struct {
			IsResolved bool `json:"isResolved"`
			Comments   struct {
				Nodes []note `json:"nodes"`
			} `json:"comments"`
		}{IsResolved: resolved})
		last := &p.ReviewThreads.Nodes[len(p.ReviewThreads.Nodes)-1]
		last.Comments.Nodes = []note{{CreatedAt: hr(2), Author: who}}
	}

	tests := []struct {
		name string
		edit func(p *replyPR)
		want bool
	}{
		{"nothing", func(p *replyPR) {}, false},
		{"comment after push", func(p *replyPR) {
			p.Comments.Nodes = []note{{CreatedAt: hr(2), Author: nik}}
		}, true},
		{"comment before push", func(p *replyPR) {
			p.Comments.Nodes = []note{{CreatedAt: hr(0), Author: nik}}
		}, false},
		{"I answered", func(p *replyPR) {
			p.Comments.Nodes = []note{{CreatedAt: hr(2), Author: nik}, {CreatedAt: hr(3), Author: me}}
		}, false},
		{"bot app", func(p *replyPR) {
			p.Comments.Nodes = []note{{CreatedAt: hr(2), Author: actor{"Bot", "github-actions"}}}
		}, false},
		{"bot user", func(p *replyPR) {
			p.Comments.Nodes = []note{{CreatedAt: hr(2), Author: actor{"User", "istio-policy-bot"}}, {CreatedAt: hr(2), Author: actor{"User", "istio-testing"}}}
		}, false},
		{"review with text", func(p *replyPR) {
			p.Reviews.Nodes = []note{{SubmittedAt: hr(2), Body: &text, Author: nik}}
		}, true},
		{"approval with no text", func(p *replyPR) {
			p.Reviews.Nodes = []note{{SubmittedAt: hr(2), Body: &empty, Author: nik}}
		}, false},
		{"open thread, reviewer last", func(p *replyPR) { thread(p, false, nik) }, true},
		{"open thread, me last", func(p *replyPR) { thread(p, false, me) }, false},
		{"resolved thread", func(p *replyPR) { thread(p, true, nik) }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := base()
			tt.edit(&p)
			if got := !g.needsReply(p).IsZero(); got != tt.want {
				t.Errorf("needsReply = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestWithReply(t *testing.T) {
	tests := []struct {
		color      Color
		status     string
		reply      bool
		wantColor  Color
		wantStatus string
	}{
		{Yellow, "review needed\nCI running", true, Orange, "reply needed\nreview needed"},
		{Green, "ready to merge", true, Orange, "reply needed\nready to merge"},
		{Red, "CI failed\ne2e", true, Red, "CI failed\ne2e"},
		{Gray, "draft", true, Gray, "draft"},
		{Yellow, "review needed", false, Yellow, "review needed"},
	}
	for _, tt := range tests {
		c, s := withReply(tt.color, tt.status, tt.reply)
		if c != tt.wantColor || s != tt.wantStatus {
			t.Errorf("withReply(%s, %q, %v) = %s, %q; want %s, %q", tt.color, tt.status, tt.reply, c, s, tt.wantColor, tt.wantStatus)
		}
	}
}

func TestTideMerging(t *testing.T) {
	g := &GitHub{TideRepos: []string{"istio/*", "solo-io/istio"}}
	mk := func(repo, desc string) openPR {
		var p openPR
		p.Repository.NameWithOwner = repo
		p.Commits.Nodes = []commitNode{{}}
		p.Commits.Nodes[0].Commit.StatusCheckRollup = &rollup{}
		p.Commits.Nodes[0].Commit.StatusCheckRollup.Contexts.Nodes = []checkContext{
			{Typename: "StatusContext", Context: "tide", State: "PENDING", Description: desc},
		}
		return p
	}
	tests := []struct {
		repo, desc string
		want       bool
	}{
		{"istio/istio", "In merge pool.", true},
		{"solo-io/istio", "In merge pool.", true},
		{"istio/api", "Not mergeable. PullRequest is missing sufficient approving GitHub review(s)", false},
		{"solo-io/solo-tools", "In merge pool.", false},
	}
	for _, tt := range tests {
		if got := g.tideMerging(mk(tt.repo, tt.desc)); got != tt.want {
			t.Errorf("tideMerging(%s, %q) = %v, want %v", tt.repo, tt.desc, got, tt.want)
		}
	}

	// All checks green: no check list, only the tide status from the detail query.
	var p openPR
	p.Repository.NameWithOwner = "istio/istio"
	p.Commits.Nodes = []commitNode{{}}
	p.Commits.Nodes[0].Commit.StatusCheckRollup = &rollup{State: "SUCCESS"}
	p.Commits.Nodes[0].Commit.Status = &struct {
		Tide *checkContext `json:"tide"`
	}{Tide: &checkContext{Typename: "StatusContext", Context: "tide", State: "SUCCESS", Description: "In merge pool."}}
	if p.needsChecks() {
		t.Error("needsChecks on an all-green PR = true, want false")
	}
	if !g.tideMerging(p) {
		t.Error("tideMerging from the tide status = false, want true")
	}
}

func TestAck(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	file := t.TempDir() + "/acks.json"
	g := &GitHub{AckFile: file, replyIDs: map[string]time.Time{"pr": t0}}
	if err := g.LoadAcks(); err != nil {
		t.Fatal(err)
	}
	if !g.waiting("pr", t0) {
		t.Fatal("not waiting before ack")
	}
	if g.Ack("other") {
		t.Error("acked a PR with nothing waiting")
	}
	if !g.Ack("pr") {
		t.Fatal("ack refused")
	}
	if g.waiting("pr", t0) {
		t.Error("still waiting after ack")
	}
	if !g.waiting("pr", t0.Add(time.Minute)) {
		t.Error("a newer comment does not wait")
	}

	g2 := &GitHub{AckFile: file}
	if err := g2.LoadAcks(); err != nil {
		t.Fatal(err)
	}
	if g2.waiting("pr", t0) {
		t.Error("ack not kept across restart")
	}
	g2.pruneAcks(map[string]time.Time{})
	if !g2.waiting("pr", t0) {
		t.Error("prune kept the ack of a PR with nothing waiting")
	}
}

func TestPollerAck(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	g := &GitHub{replyIDs: map[string]time.Time{"pr": t0}}
	_ = g.LoadAcks()
	p := NewPoller(g, 0)
	c, s := withReply(Yellow, "review needed", true)
	p.snap.Rows = []Row{
		{ID: "pr", Color: c, Status: s, Reply: true, baseColor: Yellow, baseStatus: "review needed", Opened: t0},
		{ID: "x", Color: Green, Status: "ready", Opened: t0},
	}
	if !p.Ack("pr") {
		t.Fatal("ack refused")
	}
	rows := p.Snapshot().Rows
	if rows[0].ID != "x" || rows[1].Color != Yellow || rows[1].Status != "review needed" || rows[1].Reply {
		t.Errorf("rows after ack = %+v", rows)
	}
}
