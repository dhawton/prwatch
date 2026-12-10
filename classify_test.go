package main

import (
	"testing"
	"time"
)

func pr(decision string, ctxs ...checkContext) openPR {
	var p openPR
	p.ReviewDecision = decision
	p.Mergeable = "MERGEABLE"
	p.MergeStateStatus = "CLEAN"
	p.Repository.ViewerPermission = "WRITE"
	p.Commits.Nodes = []commitNode{{}}
	if len(ctxs) > 0 {
		r := &rollup{}
		r.Contexts.Nodes = ctxs
		p.Commits.Nodes[0].Commit.StatusCheckRollup = r
	}
	return p
}

func run(name, status, conclusion string) checkContext {
	return checkContext{Typename: "CheckRun", Name: name, Status: status, Conclusion: conclusion}
}

func status(name, state string) checkContext {
	return checkContext{Typename: "StatusContext", Context: name, State: state}
}

func TestClassify(t *testing.T) {
	gates := map[string]bool{"tide": true, "policy-bot": true}
	conflict := pr("APPROVED")
	conflict.Mergeable = "CONFLICTING"
	draft := pr("APPROVED")
	draft.IsDraft = true
	queued := pr("APPROVED", run("merge-queue", "IN_PROGRESS", ""))
	queued.MergeQueueEntry = &struct {
		Position int `json:"position"`
	}{Position: 2}
	draftFailed := pr("", run("e2e", "COMPLETED", "FAILURE"))
	draftFailed.IsDraft = true
	behind := pr("APPROVED", run("build", "COMPLETED", "SUCCESS"))
	behind.MergeStateStatus = "BEHIND"
	blocked := pr("APPROVED")
	blocked.MergeStateStatus = "BLOCKED"
	readOnly := pr("")
	readOnly.Repository.ViewerPermission = "READ"
	admin := pr("APPROVED")
	admin.Repository.ViewerPermission = "ADMIN"
	computing := pr("APPROVED")
	computing.MergeStateStatus = "UNKNOWN"
	stacked := pr("")
	stacked.StackedOn = 793
	stackedCI := pr("", run("e2e", "IN_PROGRESS", ""))
	stackedCI.StackedOn = 793

	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	cr := func(login string, at time.Time) review {
		r := review{State: "CHANGES_REQUESTED", SubmittedAt: at}
		r.Author.Login = login
		return r
	}
	withHead := func(p openPR, at time.Time, reviews ...review) openPR {
		p.Commits.Nodes[0].Commit.CommittedDate = at
		p.LatestReviews.Nodes = reviews
		return p
	}
	pushedAfter := withHead(pr("CHANGES_REQUESTED"), t0.Add(time.Hour), cr("nik", t0))
	notPushed := withHead(pr("CHANGES_REQUESTED"), t0.Add(-time.Hour), cr("nik", t0))
	reRequested := withHead(pr("CHANGES_REQUESTED"), t0.Add(-time.Hour), cr("nik", t0))
	reRequested.ReviewRequests.Nodes = make([]struct {
		RequestedReviewer struct {
			Login string `json:"login"`
		} `json:"requestedReviewer"`
	}, 1)
	reRequested.ReviewRequests.Nodes[0].RequestedReviewer.Login = "nik"
	hiddenReRequest := pr("CHANGES_REQUESTED")
	hiddenReRequest.ReviewRequests = reRequested.ReviewRequests
	noRuleAsked := pr("")
	noRuleAsked.ReviewRequests = reRequested.ReviewRequests
	noRuleAskedReadOnly := noRuleAsked
	noRuleAskedReadOnly.Repository.ViewerPermission = "READ"
	noRuleApproved := noRuleAsked
	noRuleApproved.LatestReviews.Nodes = []review{{State: "APPROVED"}}
	oneOfTwo := withHead(pr("CHANGES_REQUESTED"), t0.Add(time.Hour), cr("nik", t0), cr("ravi", t0.Add(2*time.Hour)))

	cases := []struct {
		name   string
		in     openPR
		color  Color
		status string
	}{
		{"failed check run", pr("APPROVED", run("e2e", "COMPLETED", "FAILURE"), run("lint", "COMPLETED", "SUCCESS")), Red, "CI failed\ne2e"},
		{"failed status beats review", pr("REVIEW_REQUIRED", status("ci/prow/unit", "ERROR"), run("x", "COMPLETED", "TIMED_OUT")), Red, "CI failed\nci/prow/unit +1"},
		{"conflict", conflict, Red, "merge conflict"},
		{"in the merge queue", queued, Queued, "in merge queue\n#2 in line"},
		{"draft", draft, Gray, "draft"},
		{"draft stays gray when CI fails", draftFailed, Gray, "draft\nCI failed"},
		{"changes requested", pr("CHANGES_REQUESTED"), Yellow, "changes requested"},
		{"pushed after the change request", pushedAfter, Yellow, "re-review needed"},
		{"no push since the change request", notPushed, Yellow, "changes requested"},
		{"re-requested without a push", reRequested, Yellow, "re-review needed"},
		{"one of two reviewers still waiting on you", oneOfTwo, Yellow, "changes requested"},
		{"re-requested reviewer hidden from latestReviews", hiddenReRequest, Yellow, "re-review needed"},
		{"review needed while CI runs", pr("REVIEW_REQUIRED", run("e2e", "IN_PROGRESS", "")), Yellow, "review needed\nCI running"},
		{"approved, CI running", pr("APPROVED", run("e2e", "QUEUED", "")), Yellow, "CI running"},
		{"tide pending is a review gate, not CI", pr("", status("tide", "PENDING"), run("e2e", "COMPLETED", "SUCCESS")), Yellow, "review needed"},
		{"policy-bot pending with CI running", pr("", status("policy-bot", "PENDING"), run("e2e", "IN_PROGRESS", "")), Yellow, "review needed\nCI running"},
		{"policy-bot failure is changes requested", pr("", status("policy-bot", "FAILURE")), Yellow, "changes requested"},
		{"passed gate is ready", pr("", status("policy-bot", "SUCCESS"), status("tide", "SUCCESS")), Green, "ready to merge"},
		{"skipped and neutral are not failures", pr("", run("a", "COMPLETED", "SKIPPED"), run("b", "COMPLETED", "NEUTRAL")), Green, "ready to merge"},
		{"no checks, no review rule", pr(""), Green, "ready to merge"},
		{"no review rule but a review was asked for", noRuleAsked, Yellow, "review needed"},
		{"no review rule, asked, read-only", noRuleAskedReadOnly, Yellow, "review needed"},
		{"no review rule, asked, and one approval", noRuleApproved, Green, "ready to merge"},
		{"approved but behind", behind, Yellow, "behind base"},
		{"approved but blocked (code owners)", blocked, Yellow, "blocked by branch rules"},
		{"clean but read-only", readOnly, Yellow, "waiting for maintainer to merge"},
		{"admin and clean", admin, Green, "ready to merge"},
		{"mergeability not known yet", computing, Yellow, "checking mergeability"},
		{"stacked PR is never ready, even when clean", stacked, Yellow, "stacked on #793"},
		{"stacked PR with CI running", stackedCI, Yellow, "stacked on #793\nCI running"},
	}
	for _, c := range cases {
		color, s := Classify(c.in, gates)
		if color != c.color || s != c.status {
			t.Errorf("%s: got %s %q, want %s %q", c.name, color, s, c.color, c.status)
		}
	}
}

func TestInterval(t *testing.T) {
	p := NewPoller(nil, 30*time.Second)
	now := time.Now()
	cases := []struct {
		name string
		rl   RateLimit
		want time.Duration
	}{
		{"plenty left uses the floor", RateLimit{Cost: 1, Remaining: 4800, ResetAt: now.Add(time.Hour)}, 30 * time.Second},
		{"spreads what is left", RateLimit{Cost: 1, Remaining: 360, ResetAt: now.Add(time.Hour)}, time.Minute},
		{"below the floor waits for reset", RateLimit{Cost: 1, Remaining: 100, ResetAt: now.Add(10 * time.Minute)}, 10*time.Minute + 5*time.Second},
	}
	for _, c := range cases {
		if got := p.interval(c.rl, now); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
}

func TestRankOrder(t *testing.T) {
	want := []Color{Green, Red, Yellow, Blue}
	for i := 1; i < len(want); i++ {
		if want[i-1].rank() >= want[i].rank() {
			t.Errorf("%s should sort before %s", want[i-1], want[i])
		}
	}
}

func TestMarkStacked(t *testing.T) {
	mk := func(repo string, n int, base, head string) *openPR {
		p := &openPR{Number: n, BaseRefName: base, HeadRefName: head}
		p.Repository.NameWithOwner = repo
		return p
	}
	parent := mk("o/a", 793, "main", "run")
	child := mk("o/a", 800, "run", "scans")
	orphan := mk("o/a", 801, "release-1.2", "fix")
	otherRepo := mk("o/b", 5, "run", "x")
	markStacked([]*openPR{parent, child, orphan, otherRepo, nil})
	for _, c := range []struct {
		p    *openPR
		want int
	}{{parent, 0}, {child, 793}, {orphan, 0}, {otherRepo, 0}} {
		if c.p.StackedOn != c.want {
			t.Errorf("#%d: got %d, want %d", c.p.Number, c.p.StackedOn, c.want)
		}
	}
}
