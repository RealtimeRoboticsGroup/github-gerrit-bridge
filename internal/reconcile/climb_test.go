package reconcile

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/AustinSchuh/github-gerrit-bridge/internal/github"
	"github.com/AustinSchuh/github-gerrit-bridge/internal/state"
)

// climbEnv is mergeCommands with change 5's PR #1 second in a native
// stack, above #9, change 6's, at the bottom on main. Both are at the
// patch set they had on GitHub when AustinSchuh's /submit on #1 (comment
// 1) was written.
func climbEnv(t *testing.T) (*Commands, *fakeGitHub, *fakeSubmitter, *fakeMerger) {
	t.Helper()
	c, h, sub, m := mergeCommands(t, "gerrit")
	ctx := context.Background()
	long := time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)
	st, _ := c.Store.Load(ctx, 5)
	st.Revisions = []state.Revision{{PatchSet: 2, GerritSHA: "sha2", GitHubSHA: "sha2", At: long}}
	if err := c.Store.Save(ctx, 5, st, "revisions"); err != nil {
		t.Fatal(err)
	}
	if err := c.Store.Save(ctx, 6, &state.Change{State: state.ChangeState{PR: 9, Branch: "main", Lifecycle: "NEW", ChangeID: cid(6), Origin: "gerrit"},
		Revisions: []state.Revision{{PatchSet: 1, GerritSHA: "g9", GitHubSHA: "h9", At: long}}}, "change 6"); err != nil {
		t.Fatal(err)
	}
	sub.patchSets = map[int][]PatchSet{
		5: {{Number: 2, Rev: "sha2", Kind: "REWORK", Message: "Fix the arm\n\nIt was bent.\n\nChange-Id: " + cid(5) + "\nSigned-off-by: A <a@example.com>\n"}},
		6: {{Number: 1, Rev: "g9", Kind: "REWORK", Message: "Fix the base\n\nChange-Id: " + cid(6) + "\nSigned-off-by: B <b@example.com>\n"}},
	}
	h.base = "gerrit/" + cid(6)
	h.stack = &github.PRStack{ID: 1, Number: 2, Position: 2, Size: 2}
	h.stackPRs = []github.StackPR{{Number: 9, State: "open"}, {Number: 1, State: "open"}}
	h.pulls = map[int]*github.PullRequest{9: {Number: 9, State: "open", Title: "Fix the base", Body: "",
		Head: github.Ref{SHA: "h9"}, Base: github.Ref{Ref: "main"}, MergeableState: "clean",
		Stack: &github.PRStack{ID: 1, Number: 2, Position: 1, Size: 2}}}
	h.ics = append(h.ics, github.IssueComment{ID: 1, Body: "/submit", User: github.User{Login: "AustinSchuh", ID: 3},
		CreatedAt: time.Date(2026, 1, 1, 23, 0, 0, 0, time.UTC)})
	return c, h, sub, m
}

// GitHub has merged #9: it lists it merged, moves #1 onto main, and
// rebases it (head gh3), which the bridge imports as patch set 3 of kind.
func restacked(c *Commands, h *fakeGitHub, sub *fakeSubmitter, kind string) {
	merged := time.Date(2026, 1, 1, 23, 30, 0, 0, time.UTC)
	h.pulls[9].State, h.pulls[9].Merged = "closed", true
	h.stackPRs[0].MergedAt, h.stackPRs[0].State = &merged, "closed"
	h.base, h.head = "main", "gh3"
	ctx := context.Background()
	st, _ := c.Store.Load(ctx, 5)
	st.Revisions = append(st.Revisions, state.Revision{PatchSet: 3, GerritSHA: "g3", GitHubSHA: "gh3", At: merged})
	c.Store.Save(ctx, 5, st, "restack")
	ps := sub.patchSets[5][0]
	sub.patchSets[5] = append(sub.patchSets[5], PatchSet{Number: 3, Rev: "g3", Kind: kind, Message: ps.Message})
}

func isLater(err error) bool { var l *errLater; return errors.As(err, &l) }

// /submit on a PR above the bottom of its stack merges the PRs below it
// first, one at a time from the bottom, each as its own /submit would,
// waiting between them for GitHub to move and rebase the next and for its
// checks; then this one, with one reply (and one thumbs up).
func TestSubmitClimbsTheStack(t *testing.T) {
	c, h, sub, m := climbEnv(t)
	before := len(h.ics)
	ctx := context.Background()
	if err := c.Run(ctx, 5); !isLater(err) {
		t.Fatalf("first run: %v, want it to wait for the next PR up", err)
	}
	want := github.MergeInput{Title: "Fix the base (#9)", Message: "Change-Id: " + cid(6) + "\nSigned-off-by: B <b@example.com>", SHA: "h9", Method: "squash", Stacked: true, Base: "main"}
	if len(m.calls) != 1 || m.calls[0] != want || m.as[0] != "AustinSchuh" {
		t.Fatalf("merges %+v as %v, want %+v", m.calls, m.as, want)
	}
	// Not yet listed merged, moved or rebased: it waits, merging
	// nothing (never #9 again).
	if err := c.Run(ctx, 5); !isLater(err) || len(m.calls) != 1 {
		t.Fatalf("before GitHub restacks: %v, merges %d", err, len(m.calls))
	}
	// Moved and rebased on GitHub, but not imported into Gerrit yet: an
	// unvetted head, not merged.
	merged := time.Date(2026, 1, 1, 23, 30, 0, 0, time.UTC)
	h.stackPRs[0].MergedAt, h.stackPRs[0].State = &merged, "closed"
	h.pulls[9].State, h.pulls[9].Merged = "closed", true
	h.base, h.head = "main", "gh3"
	if err := c.Run(ctx, 5); !isLater(err) || len(m.calls) != 1 {
		t.Fatalf("before the import: %v, merges %d", err, len(m.calls))
	}
	restacked(c, h, sub, "TRIVIAL_REBASE")
	h.checkRuns = map[string][]github.CheckRun{"gh3": {{Name: "build", Status: "in_progress"}}}
	if err := c.Run(ctx, 5); !isLater(err) || len(m.calls) != 1 {
		t.Fatalf("checks running: %v, merges %d", err, len(m.calls))
	}
	h.checkRuns["gh3"][0].Status, h.checkRuns["gh3"][0].Conclusion = "completed", "success"
	// The last of its stack open, GitHub drops it from the stack (seen
	// live, 2026-11-27): it is still merged as climbing, at GitHub's
	// rebase (patch set 3, newer than the comment).
	h.stack = nil
	if err := c.Run(ctx, 5); err != nil {
		t.Fatal(err)
	}
	if len(m.calls) != 2 || m.calls[1].SHA != "gh3" || m.calls[1].Title != "Fix the arm (#1)" ||
		m.calls[1].Message != "It was bent.\n\nChange-Id: "+cid(5)+"\nSigned-off-by: A <a@example.com>" {
		t.Fatalf("merges %+v", m.calls)
	}
	if replies := h.ics[before:]; len(replies) != 1 || !strings.Contains(replies[0].Body, "as merged1, after the PRs below it") {
		t.Errorf("replies %+v", replies)
	}
	if got := h.reactions[1]; len(got) != 1 {
		t.Errorf("reactions %v, want one thumbs up", got)
	}
	// Handled: nothing more.
	if err := c.Run(ctx, 5); err != nil || len(m.calls) != 2 {
		t.Errorf("again: %v, merges %d", err, len(m.calls))
	}
}

// A layer changed since the /submit (a patch set that is more than a
// rebase) stops the climb, before anything more is merged.
func TestSubmitClimbStopsAtAChange(t *testing.T) {
	c, h, sub, m := climbEnv(t)
	ctx := context.Background()
	if err := c.Run(ctx, 5); !isLater(err) {
		t.Fatal(err)
	}
	restacked(c, h, sub, "REWORK")
	if err := c.Run(ctx, 5); err != nil {
		t.Fatal(err)
	}
	if last := h.ics[len(h.ics)-1].Body; len(m.calls) != 1 || !strings.Contains(last, "#1 has a new patch set (3)") {
		t.Errorf("merges %d, reply %q", len(m.calls), last)
	}
}

// A layer below changed before it merged: nothing is merged.
func TestSubmitClimbChecksEveryLayer(t *testing.T) {
	c, h, sub, m := climbEnv(t)
	sub.patchSets[6] = append(sub.patchSets[6], PatchSet{Number: 2, Rev: "g9b", Kind: "REWORK"})
	if err := c.Run(context.Background(), 5); err != nil {
		t.Fatal(err)
	}
	if last := h.ics[len(h.ics)-1].Body; len(m.calls) != 0 || !strings.Contains(last, "#9 has a new patch set (2)") {
		t.Errorf("merges %d, reply %q", len(m.calls), last)
	}
}

// GitHub's rebase of the next PR conflicting stops the climb, for a
// rebase in Gerrit; a refused merge below stops it too, saying where.
func TestSubmitClimbStops(t *testing.T) {
	c, h, sub, m := climbEnv(t)
	ctx := context.Background()
	if err := c.Run(ctx, 5); !isLater(err) {
		t.Fatal(err)
	}
	restacked(c, h, sub, "TRIVIAL_REBASE")
	h.mergeable = "dirty"
	if err := c.Run(ctx, 5); err != nil {
		t.Fatal(err)
	}
	if last := h.ics[len(h.ics)-1].Body; len(m.calls) != 1 || !strings.Contains(last, "could not rebase #1") {
		t.Errorf("merges %d, reply %q", len(m.calls), last)
	}

	c, h, _, m = climbEnv(t)
	m.err = &github.APIError{Status: 405, Message: "At least 1 approving review is required."}
	if err := c.Run(ctx, 5); err != nil {
		t.Fatal(err)
	}
	if last := h.ics[len(h.ics)-1].Body; !strings.Contains(last, "GitHub did not merge #9") || !strings.Contains(last, "approving review") || !strings.Contains(last, "stopped there") {
		t.Errorf("reply %q", last)
	}
}

// A PR in the stack below that is no change's (a GitHub branch someone
// stacked under it) is not merged by /submit.
func TestSubmitClimbOnlyOverChanges(t *testing.T) {
	c, h, _, m := climbEnv(t)
	h.stackPRs = append([]github.StackPR{{Number: 50, State: "open"}}, h.stackPRs...)
	if err := c.Run(context.Background(), 5); err != nil {
		t.Fatal(err)
	}
	if last := h.ics[len(h.ics)-1].Body; len(m.calls) != 0 || !strings.Contains(last, "#50, below it, is not a Gerrit change's PR") {
		t.Errorf("merges %d, reply %q", len(m.calls), last)
	}
}

// A PR below closed without being merged stops the climb.
func TestSubmitClimbStopsAtAClosedPR(t *testing.T) {
	c, h, _, m := climbEnv(t)
	h.pulls[9].State = "closed"
	if err := c.Run(context.Background(), 5); err != nil {
		t.Fatal(err)
	}
	if last := h.ics[len(h.ics)-1].Body; len(m.calls) != 0 || !strings.Contains(last, "#9, below it, was closed without being merged") {
		t.Errorf("merges %d, reply %q", len(m.calls), last)
	}
}

// Waiting on GitHub (or the import) for one PR gives up after
// climbPatience, saying so; the checks are not limited so.
func TestSubmitClimbGivesUpWaiting(t *testing.T) {
	c, h, _, m := climbEnv(t)
	ctx := context.Background()
	if err := c.Run(ctx, 5); !isLater(err) {
		t.Fatal(err)
	}
	now := c.Now()
	if err := c.Run(ctx, 5); !isLater(err) {
		t.Fatalf("waiting: %v", err)
	}
	c.Now = func() time.Time { return now.Add(climbPatience - time.Minute) }
	if err := c.Run(ctx, 5); !isLater(err) {
		t.Fatalf("within the hour: %v", err)
	}
	c.Now = func() time.Time { return now.Add(climbPatience + time.Minute) }
	if err := c.Run(ctx, 5); err != nil {
		t.Fatal(err)
	}
	if last := h.ics[len(h.ics)-1].Body; len(m.calls) != 1 || !strings.Contains(last, "#9 was still waiting for GitHub to list it merged after 1h0m0s") {
		t.Errorf("merges %d, reply %q", len(m.calls), last)
	}

	c, h, sub, _ := climbEnv(t)
	if err := c.Run(ctx, 5); !isLater(err) {
		t.Fatal(err)
	}
	restacked(c, h, sub, "TRIVIAL_REBASE")
	h.checkRuns = map[string][]github.CheckRun{"gh3": {{Name: "build", Status: "in_progress"}}}
	c.Now = func() time.Time { return now.Add(3 * climbPatience) }
	if err := c.Run(ctx, 5); !isLater(err) {
		t.Errorf("checks running for hours: %v, want it still waiting", err)
	}
}

// Commands are remembered for memoAge, then forgotten.
func TestCommandMemosAreForgotten(t *testing.T) {
	c, _, _, _ := climbEnv(t)
	now := c.Now()
	old := github.IssueComment{ID: 1, CreatedAt: now.Add(-memoAge - time.Hour)}
	recent := github.IssueComment{ID: 2, CreatedAt: now.Add(-memoAge + time.Hour)}
	c.withMemo(old, func(m *memo) { m.reacted = true })
	c.withMemo(recent, func(m *memo) { m.reacted = true })
	c.withMemo(github.IssueComment{ID: 3, CreatedAt: now}, func(*memo) {})
	if _, ok := c.memos[1]; ok {
		t.Error("a command older than memoAge is still remembered")
	}
	if m := c.memos[2]; m == nil || !m.reacted {
		t.Error("a recent command is forgotten")
	}
}

// CI starts on GitHub's rebase of the next PR only as GitHub gets to it:
// a head with none of the checks the head the commenter saw had is not
// all passed. The /submit waits for each of them there, then merges.
func TestSubmitClimbWaitsForEveryCheckOnTheNewHead(t *testing.T) {
	c, h, sub, m := climbEnv(t)
	ctx := context.Background()
	h.checkRuns = map[string][]github.CheckRun{"sha2": {{Name: "build", Status: "completed", Conclusion: "success"},
		{Name: "lint", Status: "completed", Conclusion: "success"}}}
	if err := c.Run(ctx, 5); !isLater(err) || len(m.calls) != 1 {
		t.Fatalf("%v, merges %d", err, len(m.calls))
	}
	restacked(c, h, sub, "TRIVIAL_REBASE")
	if err := c.Run(ctx, 5); !isLater(err) || len(m.calls) != 1 {
		t.Fatalf("no checks yet on gh3: %v, merges %d, want waiting", err, len(m.calls))
	}
	h.checkRuns["gh3"] = []github.CheckRun{{Name: "build", Status: "completed", Conclusion: "success"}}
	if err := c.Run(ctx, 5); !isLater(err) || len(m.calls) != 1 {
		t.Fatalf("lint not yet on gh3: %v, merges %d, want waiting", err, len(m.calls))
	}
	h.checkRuns["gh3"] = append(h.checkRuns["gh3"], github.CheckRun{Name: "lint", Status: "completed", Conclusion: "success"})
	if err := c.Run(ctx, 5); err != nil || len(m.calls) != 2 || m.calls[1].SHA != "gh3" {
		t.Errorf("%v, merges %+v, want #1 merged at gh3", err, m.calls)
	}
}
