package reconcile

import (
	"context"
	"fmt"
	"time"

	"github.com/AustinSchuh/github-gerrit-bridge/internal/github"
	"github.com/AustinSchuh/github-gerrit-bridge/internal/state"
)

// climbRetry is how soon a /submit climbing a stack looks again: GitHub
// moves and rebases the next PR within seconds of a merge, and its checks
// then run again.
const climbRetry = 30 * time.Second

// climbPatience is how long a /submit climbing a stack waits for GitHub
// to move, rebase or work out a PR, or for its rebase to be imported,
// before it gives up saying so. Its checks may take longer (to
// maxCommandAge).
const climbPatience = time.Hour

// unchangedKinds are the patch set kinds that change no code: GitHub's
// rebase of a PR onto the squash of the one below it is imported as one.
var unchangedKinds = map[string]bool{"TRIVIAL_REBASE": true, "NO_CHANGE": true}

// climb is /submit on a PR above the bottom of its native stack, where
// GitHub owns the branches: the PRs below it are merged first, from the
// bottom up, one at a time, each as the commenter and each squashed as a
// /submit of it alone would be, as a Gerrit submit takes the changes
// below along. Each attempt merges at most one: after it, GitHub moves
// the next onto the branch and rebases it, and its checks run again, so
// the command waits (errLater) and is run again, until this PR is merged
// or something stops it.
//
// Each layer is merged only at code its commenter saw: the patch set it
// had on GitHub a minute (minSeen) before the comment, or one Gerrit
// says changes no code since (a pure rebase: GitHub's own, imported).
// Every layer is checked so on every attempt, so a change pushed to any
// of them stops the climb before anything more is merged.
func (c *Commands) climb(ctx context.Context, n int, ic github.IssueComment, top *github.PullRequest) (string, error) {
	stop := func(format string, args ...any) (string, error) {
		return fmt.Sprintf("@%s: `/submit` stopped before merging this PR: ", ic.User.Login) + fmt.Sprintf(format, args...), nil
	}
	if age := c.now().Sub(ic.CreatedAt); age > maxCommandAge {
		return stop("it is more than %v old. Post it again to merge the rest.", maxCommandAge)
	}
	st, err := c.Store.Load(ctx, n)
	if err != nil {
		return "", err
	}
	if !changeIDPattern.MatchString(st.State.ChangeID) {
		c.Logger.Warn("/submit: Change-Id unknown", "change", n, "pr", top.Number)
		return stop("the bridge could not tell which change this is (see its log). Use the merge button.")
	}
	// The layers to merge: the stack's open PRs, from its bottom up to
	// this one (GitHub keeps the merged ones in it, at the bottom). With
	// those below merged, GitHub may drop this one from the stack: it is
	// then the only layer left.
	stack := &github.Stack{PullRequests: []github.StackPR{{Number: top.Number}}}
	if top.Stack != nil {
		if stack, err = c.GitHub.GetStack(ctx, top.Stack.Number); err != nil {
			return "", err
		}
	}
	var layers []int
	for _, p := range stack.PullRequests {
		if p.MergedAt != nil {
			continue
		}
		layers = append(layers, p.Number)
		if p.Number == top.Number {
			break
		}
	}
	if len(layers) == 0 || layers[len(layers)-1] != top.Number {
		return stop("it is no longer in its stack. Look again, then post /submit again.")
	}
	type layer struct {
		pr, n   int
		st      *state.Change
		want    string // the PR head that is its change's current patch set
		message string // that patch set's commit message
		seenGH  string // the PR head the commenter saw
	}
	var ls []layer
	for _, num := range layers {
		ln := n
		if num != top.Number {
			ln = c.Store.ChangeForPR(num)
		}
		if ln == 0 {
			return stop("#%d, below it, is not a Gerrit change's PR. Merge it first.", num)
		}
		lst := st
		if ln != n {
			if lst, err = c.Store.Load(ctx, ln); err != nil {
				return "", err
			}
		}
		if lst.State.Branch != st.State.Branch || !changeIDPattern.MatchString(lst.State.ChangeID) {
			return stop("#%d, below it, is not a change for `%s` the bridge knows. Merge it first.", num, st.State.Branch)
		}
		want, message, seenGH, why, err := c.layerSeen(ctx, ln, lst, ic.CreatedAt)
		if err != nil {
			return "", err
		}
		if why != "" {
			return stop("#%d %s", num, why)
		}
		ls = append(ls, layer{pr: num, n: ln, st: lst, want: want, message: message, seenGH: seenGH})
	}

	// The bottom, once GitHub has it on the branch, at the head that is
	// its current patch set, with its checks done.
	b := ls[0]
	pr := top
	if b.pr != top.Number {
		if pr, err = c.GitHub.GetPull(ctx, b.pr); err != nil {
			return "", err
		}
	}
	wait := func(why string) (string, error) {
		c.Logger.Info("/submit climbing its stack: waiting", "change", n, "pr", top.Number, "bottom", b.pr, "for", why)
		return "", waitFor(climbRetry)
	}
	// waitOn waits for GitHub, or the import, at most climbPatience on
	// each PR.
	waitOn := func(why string) (string, error) {
		since := c.now()
		c.withMemo(ic, func(m *memo) {
			if t, ok := m.waiting[b.pr]; ok {
				since = t
			} else {
				m.waiting[b.pr] = since
			}
		})
		if c.now().Sub(since) > climbPatience {
			c.Logger.Warn("/submit climbing its stack: gave up waiting", "change", n, "pr", top.Number, "bottom", b.pr, "for", why)
			return stop("#%d was still waiting for %s after %v (see the bridge's log). Post /submit again once it is ready.", b.pr, why, climbPatience)
		}
		return wait(why)
	}
	done := false
	c.withMemo(ic, func(m *memo) { done = m.climbed[b.pr] })
	switch {
	case done || pr.Merged:
		// Merged by this command already, if GitHub's reads do not say
		// so yet: never merged twice.
		return waitOn("GitHub to list it merged")
	case pr.State != "open":
		return stop("#%d, below it, was closed without being merged.", b.pr)
	case pr.Base.Ref != st.State.Branch:
		return waitOn("GitHub to move it onto `" + st.State.Branch + "`")
	case pr.MergeableState == "dirty":
		return stop("GitHub could not rebase #%d onto `%s` (a conflict). Rebase it in Gerrit, then post /submit again.", b.pr, st.State.Branch)
	case pr.MergeableState == "" || pr.MergeableState == "unknown":
		return waitOn("GitHub to work out whether it can merge")
	case b.want == "" || pr.Head.SHA != b.want:
		return waitOn("its head on GitHub to be imported into Gerrit")
	}
	pending, err := c.checksPending(ctx, pr.Head.SHA, b.seenGH)
	if err != nil {
		return "", err
	}
	if pending {
		return wait("its checks")
	}
	merged, method, fail, err := c.mergeLayer(ctx, b.n, ic, b.st, pr, pr.Head.SHA, b.message, fmt.Sprintf("#%d", b.pr))
	if err != nil || fail != "" {
		if fail != "" && b.pr != top.Number {
			fail += fmt.Sprintf("\n\n`/submit` stopped there, below this PR.")
		}
		return fail, err
	}
	if b.pr != top.Number {
		c.withMemo(ic, func(m *memo) { m.climbed[b.pr], m.climbing = true, true })
		return wait("the next PR up")
	}
	return fmt.Sprintf("@%s: merged on GitHub as you (%s), as %s, after the PRs below it. Gerrit shows change %d merged once it has the commit.",
		ic.User.Login, map[string]string{"squash": "squashed", "merge": "with a merge commit"}[method], merged, n), nil
}

// layerSeen checks that change n (state st) is still at code a /submit
// written at at saw: why says what changed if not. want is the PR head
// that is its current patch set ("" until GitHub's has been imported),
// message that patch set's commit message, and seenGH the PR head that
// was the patch set the commenter saw.
func (c *Commands) layerSeen(ctx context.Context, n int, st *state.Change, at time.Time) (want, message, seenGH, why string, err error) {
	pss, err := c.Submitter.PatchSets(ctx, n)
	if err != nil {
		return "", "", "", "", err
	}
	// The newest patch set on GitHub a minute before the comment.
	cutoff, seen := at.Add(-minSeen), 0
	for _, r := range st.Revisions {
		if !r.Found && !r.At.After(cutoff) && r.PatchSet > seen {
			seen, seenGH = r.PatchSet, r.GitHubSHA
		}
	}
	if seen == 0 {
		return "", "", "", "was not on GitHub when you wrote it. Post /submit again.", nil
	}
	var cur PatchSet
	for _, ps := range pss {
		if ps.Number > seen && !unchangedKinds[ps.Kind] && why == "" {
			why = fmt.Sprintf("has a new patch set (%d) since you wrote it. Look again, then post /submit again.", ps.Number)
		}
		if ps.Number > cur.Number {
			cur = ps
		}
	}
	if cur.Number < seen {
		return "", "", "", "has fewer patch sets in Gerrit than the bridge has seen (see its log).", nil
	}
	for _, r := range st.Revisions {
		if r.GerritSHA == cur.Rev && !r.Found {
			want = r.GitHubSHA
		}
	}
	return want, cur.Message, seenGH, why, nil
}

// checksPending reports whether any check on commit sha is not done yet,
// or not even there: every check commit before had (the head the
// commenter saw) must have run on sha too. CI starts on a new head
// only as GitHub gets to it, and none yet is not all passed.
func (c *Commands) checksPending(ctx context.Context, sha, before string) (bool, error) {
	names := func(sha string) (map[string]bool, bool, error) {
		runs, err := c.GitHub.CheckRuns(ctx, sha)
		if err != nil {
			return nil, false, err
		}
		statuses, err := c.GitHub.Statuses(ctx, sha)
		if err != nil {
			return nil, false, err
		}
		have, pending := map[string]bool{}, false
		for _, r := range runs {
			have["check "+r.Name] = true
			pending = pending || r.Status != "completed"
		}
		for _, s := range statuses {
			have["status "+s.Context] = true
			pending = pending || s.State == "pending"
		}
		return have, pending, nil
	}
	have, pending, err := names(sha)
	if err != nil || pending || before == "" || before == sha {
		return pending, err
	}
	had, _, err := names(before)
	if err != nil {
		return false, err
	}
	for name := range had {
		if !have[name] {
			return true, nil
		}
	}
	return false, nil
}
