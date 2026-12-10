package main

import (
	"fmt"
	"strings"
)

// Color is the status bucket of a PR.
type Color string

const (
	Queued Color = "queued" // in the merge queue
	Red    Color = "red"    // CI failed or merge conflict
	Orange Color = "orange" // someone commented and waits on your reply
	Yellow Color = "yellow" // waiting on review or CI
	Green  Color = "green"  // ready to merge
	Gray   Color = "gray"   // draft
	Blue   Color = "blue"   // merged recently
)

// rank is the page order: merging, ready to merge, failures, replies, waiting, drafts, merged.
func (c Color) rank() int {
	switch c {
	case Queued:
		return 0
	case Green:
		return 1
	case Red:
		return 2
	case Orange:
		return 3
	case Yellow:
		return 4
	case Gray:
		return 5
	}
	return 6
}

// withReply turns a green or yellow PR orange when someone waits on your
// reply; what it was waiting on moves to the detail line. Red and gray stay,
// and the page marks them with a reply line instead.
func withReply(c Color, status string, reply bool) (Color, string) {
	if !reply || (c != Green && c != Yellow) {
		return c, status
	}
	what, _, _ := strings.Cut(status, "\n")
	return Orange, "reply needed\n" + what
}

// mergers are repo permissions that can press the merge button.
var mergers = map[string]bool{"ADMIN": true, "MAINTAIN": true, "WRITE": true}

// statusCheckingMerge means the PR passes everything but its merge state is
// not known yet.
const statusCheckingMerge = "checking mergeability"

var failConclusions = map[string]bool{
	"FAILURE": true, "TIMED_OUT": true, "STARTUP_FAILURE": true, "ACTION_REQUIRED": true,
}

// Classify buckets an open PR. The status is one or two lines: what it is,
// then the detail (the failed check, or CI still running).
//
// reviewGates holds status contexts (lower case) that report approval, not
// CI, such as Prow's "tide" or "policy-bot": pending means review needed and
// failure means changes requested.
func Classify(pr openPR, reviewGates map[string]bool) (Color, string) {
	var failed, pending []string
	var gatePending, gateFailed bool
	for _, c := range pr.contexts() {
		switch c.Typename {
		case "CheckRun":
			if c.Status != "COMPLETED" {
				pending = append(pending, c.Name)
			} else if failConclusions[c.Conclusion] {
				failed = append(failed, c.Name)
			}
		case "StatusContext":
			if reviewGates[strings.ToLower(c.Context)] {
				switch c.State {
				case "FAILURE", "ERROR":
					gateFailed = true
				case "PENDING", "EXPECTED":
					gatePending = true
				}
				continue
			}
			switch c.State {
			case "FAILURE", "ERROR":
				failed = append(failed, c.Context)
			case "PENDING", "EXPECTED":
				pending = append(pending, c.Context)
			}
		}
	}

	if q := pr.MergeQueueEntry; q != nil {
		return Queued, fmt.Sprintf("in merge queue\n#%d in line", q.Position)
	}
	// A draft stays gray whatever its state; the detail says what's wrong.
	if pr.IsDraft {
		switch {
		case len(failed) > 0:
			return Gray, "draft\nCI failed"
		case pr.Mergeable == "CONFLICTING":
			return Gray, "draft\nmerge conflict"
		}
		return Gray, "draft"
	}
	if len(failed) > 0 {
		s := "CI failed\n" + failed[0]
		if len(failed) > 1 {
			s += fmt.Sprintf(" +%d", len(failed)-1)
		}
		return Red, s
	}
	if pr.Mergeable == "CONFLICTING" {
		return Red, "merge conflict"
	}
	ci := ""
	if len(pending) > 0 {
		ci = "\nCI running"
	}
	if pr.ReviewDecision == "CHANGES_REQUESTED" && pr.awaitingReReview() {
		return Yellow, "re-review needed" + ci
	}
	if pr.ReviewDecision == "CHANGES_REQUESTED" || gateFailed {
		return Yellow, "changes requested" + ci
	}
	if pr.ReviewDecision == "REVIEW_REQUIRED" || gatePending || pr.reviewAsked() {
		return Yellow, "review needed" + ci
	}
	if pr.StackedOn != 0 {
		return Yellow, fmt.Sprintf("stacked on #%d", pr.StackedOn) + ci
	}
	if len(pending) > 0 {
		return Yellow, "CI running"
	}
	// Green only when you could press merge right now.
	if !mergers[pr.Repository.ViewerPermission] {
		return Yellow, "waiting for maintainer to merge"
	}
	switch pr.MergeStateStatus {
	case "CLEAN", "HAS_HOOKS", "UNSTABLE":
		return Green, "ready to merge"
	case "BEHIND":
		return Yellow, "behind base"
	case "BLOCKED":
		return Yellow, "blocked by branch rules"
	}
	return Yellow, statusCheckingMerge
}

// reviewAsked is for repos with no review rule, where GitHub reports no
// review decision: an open review request and no approval yet still means
// the PR waits on a review.
func (p openPR) reviewAsked() bool {
	if p.ReviewDecision != "" || len(p.ReviewRequests.Nodes) == 0 {
		return false
	}
	for _, r := range p.LatestReviews.Nodes {
		if r.State == "APPROVED" {
			return false
		}
	}
	return true
}
