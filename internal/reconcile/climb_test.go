package reconcile

import (
	"context"
	"errors"
	"slices"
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

// laggingEnv is climbEnv with #9 merged, and GitHub's PR #1 lagging its
// branch: moved onto main, but showing its old head (sha2), its
// mergeability unknown, while its branch is at GitHub's rebase (x).
func laggingEnv(t *testing.T) (*Commands, *fakeGitHub, *fakeSubmitter, *fakeMerger, *[]Key, string) {
	c, h, sub, m := climbEnv(t)
	if err := c.Run(context.Background(), 5); !isLater(err) || len(m.calls) != 1 {
		t.Fatalf("%v, merges %d", err, len(m.calls))
	}
	merged := time.Date(2026, 1, 1, 23, 30, 0, 0, time.UTC)
	h.pulls[9].State, h.pulls[9].Merged = "closed", true
	h.stackPRs[0].MergedAt, h.stackPRs[0].State = &merged, "closed"
	h.base, h.mergeable = "main", "unknown"
	x := strings.Repeat("e", 40)
	h.checkRuns = map[string][]github.CheckRun{"sha2": {{Name: "build", Status: "completed", Conclusion: "success"}}}
	var kicks []Key
	c.Hints, c.Kick = &HeadHints{}, func(k Key) { kicks = append(kicks, k) }
	return c, h, sub, m, &kicks, x
}

// importRebase is GitHub's rebase x of #1 imported as patch set 3, a pure
// rebase.
func importRebase(c *Commands, sub *fakeSubmitter, x string) {
	ctx := context.Background()
	st, _ := c.Store.Load(ctx, 5)
	st.Revisions = append(st.Revisions, state.Revision{PatchSet: 3, GerritSHA: "g3", GitHubSHA: x, At: time.Date(2026, 1, 1, 23, 31, 0, 0, time.UTC)})
	c.Store.Save(ctx, 5, st, "import")
	sub.patchSets[5] = append(sub.patchSets[5], PatchSet{Number: 3, Rev: "g3", Kind: "TRIVIAL_REBASE", Message: sub.patchSets[5][0].Message})
}

// A PR GitHub's reads lag (its branch moved, the PR not): after
// climbLag the /submit asks the importer to look at its branch, and for
// a sync; once the importer found it moved and imported its head, and
// its checks (the ones the head before had) pass, it merges there,
// without waiting for GitHub's PR.
func TestSubmitClimbLooksPastALaggingPR(t *testing.T) {
	c, h, sub, m, kicks, x := laggingEnv(t)
	ctx := context.Background()
	now := c.Now()
	for _, d := range []time.Duration{0, climbLag - 10*time.Second} {
		c.Now = func() time.Time { return now.Add(d) }
		if err := c.Run(ctx, 5); !isLater(err) || len(*kicks) != 0 {
			t.Fatalf("after %v: %v, kicks %v, want waiting on GitHub", d, err, *kicks)
		}
	}
	c.Now = func() time.Time { return now.Add(climbLag + 10*time.Second) }
	if err := c.Run(ctx, 5); !isLater(err) {
		t.Fatal(err)
	}
	if !c.Hints.Looking(1, "sha2", c.now()) || !slices.Equal(*kicks, []Key{{PR: 1}}) {
		t.Fatalf("kicks %v: want the importer asked to look at #1's branch, and a sync", *kicks)
	}
	c.Now = func() time.Time { return now.Add(climbLag + 40*time.Second) }
	if err := c.Run(ctx, 5); !isLater(err) || len(*kicks) != 1 {
		t.Fatalf("%v, kicks %v: want one sync asked for, not one each try", err, *kicks)
	}
	c.Hints.Set(1, "sha2", x, c.now()) // the importer found it, and imported it
	importRebase(c, sub, x)
	if err := c.Run(ctx, 5); !isLater(err) || len(m.calls) != 1 {
		t.Fatalf("no checks yet on its head: %v, merges %d, want waiting for them", err, len(m.calls))
	}
	h.checkRuns[x] = []github.CheckRun{{Name: "build", Status: "completed", Conclusion: "success"}}
	if err := c.Run(ctx, 5); err != nil {
		t.Fatal(err)
	}
	if len(m.calls) != 2 || m.calls[1].SHA != x {
		t.Errorf("merges %+v, want #1 merged at its branch's head", m.calls)
	}
}

// GitHub may start CI on a lagging PR's real head only as the PR
// catches up (45 minutes in rehearsal #535): ciGrace after the head was
// found with its checks missing, the /submit runs CI on the branch
// (ci.github_workflow), once, and merges once they pass.
func TestSubmitClimbRunsCIOnALaggingHead(t *testing.T) {
	c, h, sub, m, _, x := laggingEnv(t)
	var runs []string
	c.RunCI = func(_ context.Context, branch string) error { runs = append(runs, branch); return nil }
	ctx := context.Background()
	now := c.Now()
	c.Run(ctx, 5)
	c.Now = func() time.Time { return now.Add(climbLag + 10*time.Second) }
	c.Run(ctx, 5)
	found := c.now()
	c.Hints.Set(1, "sha2", x, found)
	importRebase(c, sub, x)
	at := func(d time.Duration) {
		c.Now = func() time.Time { return found.Add(d) }
		if err := c.Run(ctx, 5); !isLater(err) {
			t.Fatalf("after %v: %v, want waiting for its checks", d, err)
		}
	}
	at(ciGrace - 5*time.Second)
	if len(runs) != 0 {
		t.Fatalf("CI run %v before ciGrace: GitHub may yet start it", runs)
	}
	at(ciGrace + 5*time.Second)
	at(ciGrace + 60*time.Second)
	c.Hints.Set(1, "sha2", x, c.now()) // the importer finding it again
	at(ciGrace + 120*time.Second)
	if !slices.Equal(runs, []string{"topic"}) {
		t.Fatalf("CI runs %v, want one, on #1's branch", runs)
	}
	h.checkRuns[x] = []github.CheckRun{{Name: "build", Status: "completed", Conclusion: "success"}}
	if err := c.Run(ctx, 5); err != nil {
		t.Fatal(err)
	}
	if len(m.calls) != 2 || m.calls[1].SHA != x {
		t.Errorf("merges %+v, want #1 merged at its branch's head", m.calls)
	}
}

// CI is run only for a head whose checks are missing on a lagging PR:
// not while they run, nor on a PR GitHub shows the head of.
func TestSubmitClimbRunsCIOnlyWhenGitHubDoesNot(t *testing.T) {
	c, h, sub, _, _, x := laggingEnv(t)
	var runs []string
	c.RunCI = func(_ context.Context, branch string) error { runs = append(runs, branch); return nil }
	ctx := context.Background()
	now := c.Now()
	c.Run(ctx, 5)
	c.Now = func() time.Time { return now.Add(climbLag + 10*time.Second) }
	c.Run(ctx, 5)
	c.Hints.Set(1, "sha2", x, c.now())
	importRebase(c, sub, x)
	h.checkRuns[x] = []github.CheckRun{{Name: "build", Status: "in_progress"}}
	c.Now = func() time.Time { return now.Add(climbLag + 10*time.Second + 2*ciGrace) }
	if err := c.Run(ctx, 5); !isLater(err) || len(runs) != 0 {
		t.Errorf("%v, CI runs %v: its checks running, want it waiting for them", err, runs)
	}

	c2, h2, sub2, _ := climbEnv(t)
	c2.RunCI = c.RunCI
	if err := c2.Run(ctx, 5); !isLater(err) {
		t.Fatal(err)
	}
	restacked(c2, h2, sub2, "TRIVIAL_REBASE")
	h2.checkRuns = map[string][]github.CheckRun{"sha2": {{Name: "build", Status: "completed", Conclusion: "success"}}}
	c2.Now = func() time.Time { return now.Add(time.Hour / 2) }
	if err := c2.Run(ctx, 5); !isLater(err) || len(runs) != 0 {
		t.Errorf("%v, CI runs %v: GitHub's PR shows the head, want GitHub left to run CI", err, runs)
	}
}

// Merging at the branch's head is a try: GitHub refusing it (its PR
// still lagging) has the /submit wait for the PR, saying nothing.
func TestSubmitClimbWaitsWhenALaggingMergeIsRefused(t *testing.T) {
	c, h, sub, m, _, x := laggingEnv(t)
	ctx := context.Background()
	now := c.Now()
	c.Run(ctx, 5)
	c.Now = func() time.Time { return now.Add(climbLag + 10*time.Second) }
	c.Run(ctx, 5)
	c.Hints.Set(1, "sha2", x, c.now())
	importRebase(c, sub, x)
	h.checkRuns[x] = []github.CheckRun{{Name: "build", Status: "completed", Conclusion: "success"}}
	m.err = &github.APIError{Status: 409, Message: "Head branch was modified. Review and try the merge again."}
	before := len(h.ics)
	if err := c.Run(ctx, 5); !isLater(err) || len(h.ics) != before {
		t.Errorf("%v, replies %v: want it waiting, saying nothing", err, h.ics[before:])
	}
}

// A lone /submit GitHub refuses as out of date with the branch (its PR
// lagging GitHub's rebase: rehearsal #516) waits instead of failing,
// looks past the PR, and merges at its branch's head once imported.
func TestSubmitWaitsOnAnOutOfDatePR(t *testing.T) {
	c, h, sub, m := climbEnv(t)
	h.stack, h.stackPRs, h.base = nil, nil, "main"
	x := strings.Repeat("e", 40)
	var kicks []Key
	c.Hints, c.Kick = &HeadHints{}, func(k Key) { kicks = append(kicks, k) }
	m.err = &github.APIError{Status: 409, Message: `{"message":"Head branch is out of date. Review and try the merge again."}`}
	before := len(h.ics)
	ctx := context.Background()
	if err := c.Run(ctx, 5); !isLater(err) || len(h.ics) != before {
		t.Fatalf("%v, replies %v: want it waiting", err, h.ics[before:])
	}
	if !c.Hints.Looking(1, "sha2", c.now()) || !slices.Equal(kicks, []Key{{PR: 1}}) {
		t.Fatalf("kicks %v: want #1's branch looked at", kicks)
	}
	m.err = nil
	c.Hints.Set(1, "sha2", x, c.now())
	importRebase(c, sub, x)
	if err := c.Run(ctx, 5); err != nil {
		t.Fatal(err)
	}
	if len(m.calls) != 2 || m.calls[1].SHA != x {
		t.Errorf("merges %+v, want it merged at its branch's head", m.calls)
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

// noStacksClimbEnv is climbEnv with stacks off (docs/no-stacks.md): #1
// (change 5) is based on #9's branch (change 6), and neither is in a
// stack.
func noStacksClimbEnv(t *testing.T) (*Commands, *fakeGitHub, *fakeSubmitter, *fakeMerger) {
	t.Helper()
	c, h, sub, m := climbEnv(t)
	c.NoStacks, c.Holds = true, &Holds{}
	h.stack, h.stackPRs, h.pulls[9].Stack = nil, nil, nil
	ctx := context.Background()
	st, _ := c.Store.Load(ctx, 6)
	st.State.HeadBranch = "gerrit/" + cid(6)
	c.Store.Save(ctx, 6, st, "head")
	return c, h, sub, m
}

// #9 merged; the bridge rebased change 5 alone (patch set 3 of kind, head
// gh3 pushed) and moved #1 onto main.
func rebasedAlone(c *Commands, h *fakeGitHub, sub *fakeSubmitter, kind string) {
	merged := time.Date(2026, 1, 1, 23, 30, 0, 0, time.UTC)
	h.pulls[9].State, h.pulls[9].Merged = "closed", true
	h.base, h.head = "main", "gh3"
	ctx := context.Background()
	st, _ := c.Store.Load(ctx, 5)
	st.Revisions = append(st.Revisions, state.Revision{PatchSet: 3, GerritSHA: "g3", GitHubSHA: "gh3", At: merged})
	c.Store.Save(ctx, 5, st, "rebased")
	ps := sub.patchSets[5][0]
	sub.patchSets[5] = append(sub.patchSets[5], PatchSet{Number: 3, Rev: "g3", Kind: kind, Message: ps.Message})
}

// With stacks off, /submit on a PR based on another of the bridge's PRs
// climbs the chain its bases make: the bottom first (not as stacked),
// holding the next layer, which the bridge then rebases alone; then the
// next, once rebased and built; then it lets go.
func TestSubmitClimbsWithoutStacks(t *testing.T) {
	c, h, sub, m := noStacksClimbEnv(t)
	ctx := context.Background()
	if err := c.Run(ctx, 5); !isLater(err) {
		t.Fatalf("first run: %v, want it to wait for the next PR up", err)
	}
	if len(m.calls) != 1 || m.calls[0].SHA != "h9" || m.calls[0].Stacked {
		t.Fatalf("merges %+v, want #9 alone, not as stacked", m.calls)
	}
	if !c.Holds.Held(5) || c.Holds.Held(6) {
		t.Errorf("held: 5 %v, 6 %v; want the next layer, 5", c.Holds.Held(5), c.Holds.Held(6))
	}
	// #9 merged, #1 not yet rebased nor moved: it is the bottom now,
	// waiting, on the merged PR's branch.
	h.pulls[9].State, h.pulls[9].Merged = "closed", true
	if err := c.Run(ctx, 5); !isLater(err) || len(m.calls) != 1 {
		t.Fatalf("before the rebase: %v, merges %d, want it to wait", err, len(m.calls))
	}
	// The bridge rebased change 5 alone, onto #9's squash, and moved
	// #1 onto main; its checks pass.
	rebasedAlone(c, h, sub, "TRIVIAL_REBASE")
	h.checkRuns = map[string][]github.CheckRun{"gh3": {{Name: "build", Status: "completed", Conclusion: "success"}}}
	if err := c.Run(ctx, 5); err != nil {
		t.Fatal(err)
	}
	if len(m.calls) != 2 || m.calls[1].SHA != "gh3" {
		t.Fatalf("merges %+v", m.calls)
	}
	if c.Holds.Held(5) {
		t.Error("still held once merged")
	}
}

// A GitHub-born layer above the bottom is not the bridge's to rebase:
// the climb stops before merging anything, and holds nothing.
func TestSubmitClimbWithoutStacksStopsAtGitHubBorn(t *testing.T) {
	c, h, _, m := noStacksClimbEnv(t)
	ctx := context.Background()
	st, _ := c.Store.Load(ctx, 5)
	st.State.Origin = "github"
	c.Store.Save(ctx, 5, st, "github-born")
	if err := c.Run(ctx, 5); err != nil {
		t.Fatal(err)
	}
	last := h.ics[len(h.ics)-1].Body
	if len(m.calls) != 0 || !strings.Contains(last, "came from GitHub") || c.Holds.Held(5) {
		t.Errorf("merges %+v, reply %q, held %v", m.calls, last, c.Holds.Held(5))
	}
}

// A layer on a frozen base stops the climb, saying to rebase it.
func TestSubmitClimbWithoutStacksStopsAtAFrozenBase(t *testing.T) {
	c, h, _, m := noStacksClimbEnv(t)
	h.base = frozenPrefix + cid(5)
	if err := c.Run(context.Background(), 5); err != nil {
		t.Fatal(err)
	}
	if last := h.ics[len(h.ics)-1].Body; len(m.calls) != 0 || strings.Contains(last, "frozen base") == false {
		t.Errorf("merges %+v, reply %q", m.calls, last)
	}
}

// A stop after the bottom merged lets go of what it held: the bridge
// rebases the rest.
func TestSubmitClimbWithoutStacksLetsGoWhenStopped(t *testing.T) {
	c, h, sub, m := noStacksClimbEnv(t)
	ctx := context.Background()
	if err := c.Run(ctx, 5); !isLater(err) || !c.Holds.Held(5) {
		t.Fatalf("first run: %v, held %v", err, c.Holds.Held(5))
	}
	rebasedAlone(c, h, sub, "REWORK") // more than a rebase: the climb stops
	if err := c.Run(ctx, 5); err != nil {
		t.Fatal(err)
	}
	if len(m.calls) != 1 || c.Holds.Held(5) {
		t.Errorf("merges %d, held %v: want stopped, let go", len(m.calls), c.Holds.Held(5))
	}
}

// A merge GitHub refuses stops the climb, which lets go of what it held.
func TestSubmitClimbWithoutStacksLetsGoWhenRefused(t *testing.T) {
	c, h, _, m := noStacksClimbEnv(t)
	m.err = &github.APIError{Status: 405, Message: "At least 1 approving review is required."}
	if err := c.Run(context.Background(), 5); err != nil {
		t.Fatal(err)
	}
	if last := h.ics[len(h.ics)-1].Body; !strings.Contains(last, "did not merge") || c.Holds.Held(5) {
		t.Errorf("reply %q, held %v: want stopped, let go", last, c.Holds.Held(5))
	}
}

// The chain is the bridge's PRs: a base that is no change's PR, or a PR
// below closed unmerged, stops it, merging nothing.
func TestSubmitClimbWithoutStacksOnlyOverOpenChanges(t *testing.T) {
	for name, tc := range map[string]struct {
		set  func(*Commands, *fakeGitHub)
		says string
	}{
		"not a change's": {func(c *Commands, h *fakeGitHub) { h.base = "gerrit/" + cid(77) }, "no open change's PR"},
		"closed below":   {func(c *Commands, h *fakeGitHub) { h.pulls[9].State = "closed" }, "closed without being merged"},
	} {
		c, h, _, m := noStacksClimbEnv(t)
		tc.set(c, h)
		if err := c.Run(context.Background(), 5); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if last := h.ics[len(h.ics)-1].Body; len(m.calls) != 0 || !strings.Contains(last, tc.says) {
			t.Errorf("%s: merges %+v, reply %q", name, m.calls, last)
		}
	}
}

// A GitHub-born layer on a frozen base is its author's to bring up to
// date on GitHub, which the climb's reply says, not to rebase it in
// Gerrit (only its owner may there).
func TestSubmitClimbWithoutStacksFrozenGitHubBornSaysWhatItsAuthorDoes(t *testing.T) {
	c, h, _, m := noStacksClimbEnv(t)
	ctx := context.Background()
	st, _ := c.Store.Load(ctx, 5)
	st.State.Origin = "github"
	c.Store.Save(ctx, 5, st, "github-born")
	h.base = frozenPrefix + cid(5)
	if err := c.Run(ctx, 5); err != nil {
		t.Fatal(err)
	}
	if last := h.ics[len(h.ics)-1].Body; len(m.calls) != 0 || !strings.Contains(last, "Its author can bring it up to date on GitHub") || strings.Contains(last, "Rebase it in Gerrit") {
		t.Errorf("merges %+v, reply %q", m.calls, last)
	}
}
