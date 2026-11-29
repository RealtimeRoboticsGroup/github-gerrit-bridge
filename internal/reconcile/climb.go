package reconcile

import (
	"context"
	"fmt"
	"strings"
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

// climbLag is how long a /submit waits on GitHub for a PR before it
// looks past the PR, at its branch, in git (lookPastPR): GitHub
// moved the branch of every PR above a merge within 6 seconds of it in
// 50 rehearsal merges, and its PR followed within 11 in 47 of them; the
// other 3 took 100 seconds, 36 minutes and over 3 hours.
const climbLag = time.Minute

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
	// Done or stopped, the climb lets go of what it holds (Holds): the
	// bridge rebases the rest.
	stop := func(format string, args ...any) (string, error) {
		c.Holds.ReleaseAll(ic.ID)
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
	var layers []int
	if c.NoStacks {
		// No stacks (docs/no-stacks.md): the chain is the PRs' bases,
		// down to the branch.
		var why string
		if layers, why, err = c.chainBelow(ctx, top, st.State.Branch); err != nil {
			return "", err
		} else if why != "" {
			return stop("%s", why)
		}
	} else {
		stack := &github.Stack{PullRequests: []github.StackPR{{Number: top.Number}}}
		if top.Stack != nil {
			if stack, err = c.GitHub.GetStack(ctx, top.Stack.Number); err != nil {
				return "", err
			}
		}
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
	release := func() { c.Holds.ReleaseAll(ic.ID) }
	if c.NoStacks {
		// The bridge rebases what is above a merge, and only Gerrit-born
		// changes: a GitHub-born layer above the bottom would never move
		// onto the branch (docs/no-stacks.md: Gerrit decides there).
		for _, l := range ls[1:] {
			if l.st.State.Origin == "github" {
				return stop("#%d, below it, came from GitHub, and the bridge does not rebase it after a merge. Merge it first, or rebase it in Gerrit.", l.pr)
			}
		}
		// The next layer is rebased alone after the bottom merges, and
		// what is above it waits for the climb (Holds): each layer is
		// rebased once, not after every merge. Held until the climb is
		// through, merged or stopped.
		if len(ls) > 1 {
			c.Holds.Hold(ls[1].n, ic.ID)
		}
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
	// GitHub's PR may lag its branch: then its head is the one its
	// branch has (HeadHints), once imported, with GitHub's mergeability
	// (which lags with it) left to GitHub's merge to say.
	head, lagging := pr.Head.SHA, false
	if to, ok := c.Hints.For(b.pr, pr.Head.SHA, c.now()); ok {
		head, lagging = to, true
	}
	// waitOn waits for GitHub, or the import, at most climbPatience on
	// each PR; past climbLag, with look, it looks past the PR, at where
	// GitHub has its branch.
	waitOn := func(why string, look bool) (string, error) {
		since := c.now()
		c.withMemo(ic, func(m *memo) {
			if t, ok := m.waiting[b.pr]; ok {
				since = t
			} else {
				m.waiting[b.pr] = since
			}
		})
		if look && !lagging && c.now().Sub(since) > climbLag {
			c.lookPastPR(n, pr)
		}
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
		return waitOn("GitHub to list it merged", false)
	case pr.State != "open":
		return stop("#%d, below it, was closed without being merged.", b.pr)
	case pr.Base.Ref != st.State.Branch:
		return waitOn("GitHub to move it onto `"+st.State.Branch+"`", true)
	case pr.MergeableState == "dirty":
		return stop("GitHub could not rebase #%d onto `%s` (a conflict). Rebase it in Gerrit, then post /submit again.", b.pr, st.State.Branch)
	case !lagging && (pr.MergeableState == "" || pr.MergeableState == "unknown"):
		return waitOn("GitHub to work out whether it can merge", true)
	case b.want == "" || head != b.want:
		// GitHub's PR has a head the bridge has yet to import: the lag is
		// the bridge's, not GitHub's, and nothing to look past.
		return waitOn("its head on GitHub to be imported into Gerrit", false)
	}
	pending, missing, err := c.checksPending(ctx, head, b.seenGH)
	if err != nil {
		return "", err
	}
	if pending {
		if missing {
			c.runCI(ctx, b.n, pr, head)
		}
		return wait("its checks")
	}
	if lagging {
		c.Logger.Info("/submit: merging at the head GitHub has the branch at, which its PR does not show yet", "change", b.n, "pr", b.pr, "shown", short(pr.Head.SHA), "head", short(head))
	}
	merged, method, fail, stale, err := c.mergeLayer(ctx, b.n, ic, b.st, pr, head, b.message, fmt.Sprintf("#%d", b.pr))
	if lagging && fail != "" && err == nil {
		// Merging at the branch's head before GitHub's PR shows it is
		// worth a try, never a reason to stop: whatever GitHub says, the
		// command waits for the PR to catch up, as it would have.
		c.Logger.Warn("/submit: GitHub did not merge at the branch's head its PR does not show yet; waiting for it", "change", b.n, "pr", b.pr, "head", short(head), "github", fail)
		return waitOn("GitHub to catch up with its branch", false)
	}
	if stale && err == nil {
		// GitHub calls it out of date with the branch: its PR lags. Wait
		// for it, looking past it, as for its rebase.
		c.Logger.Info("/submit: GitHub refused the merge as out of date; waiting for it", "change", b.n, "pr", b.pr, "head", short(head))
		c.lookPastPR(n, pr)
		return waitOn("GitHub to catch up with its branch", false)
	}
	if err != nil || fail != "" {
		if fail != "" && b.pr != top.Number {
			fail += fmt.Sprintf("\n\n`/submit` stopped there, below this PR.")
		}
		if fail != "" {
			release()
		}
		return fail, err
	}
	if b.pr != top.Number {
		c.withMemo(ic, func(m *memo) { m.climbed[b.pr], m.climbing = true, true })
		return wait("the next PR up")
	}
	release()
	return fmt.Sprintf("@%s: merged on GitHub as you (%s), as %s, after the PRs below it. Gerrit shows change %d merged once it has the commit.",
		ic.User.Login, map[string]string{"squash": "squashed", "merge": "with a merge commit"}[method], merged, n), nil
}

// chainBelow is the open PRs from the bottom of top's chain up to top, by
// their bases (docs/no-stacks.md): each base the head branch of another
// open change's PR, down to branch. A PR based on a merged one's branch
// (the bridge has yet to move it, after its rebase) is the bottom. why
// says why there is no chain to climb.
func (c *Commands) chainBelow(ctx context.Context, top *github.PullRequest, branch string) (layers []int, why string, err error) {
	layers = []int{top.Number}
	pr := top
	for range maxChain {
		base := pr.Base.Ref
		if base == branch {
			return layers, "", nil
		}
		if strings.HasPrefix(base, frozenPrefix) {
			how := "Rebase it in Gerrit."
			if n := c.Store.ChangeForPR(pr.Number); n != 0 {
				if st, err := c.Store.Load(ctx, n); err != nil {
					return nil, "", err
				} else if st.State.Origin == "github" {
					// Its author's to move: only a change's owner may
					// rebase it in Gerrit where GitHub owns the branches.
					how = fmt.Sprintf("Its author can bring it up to date on GitHub: if the PR below it merged, change its base to `%s` and merge `%s` into its branch; "+
						"otherwise rebase its branch onto the PR below it.", forGitHub(branch), forGitHub(branch))
				}
			}
			return nil, fmt.Sprintf("#%d is on a frozen base (`%s`), the change below it having moved on. %s", pr.Number, forGitHub(base), how), nil
		}
		n, err := c.changeForHead(ctx, branch, base)
		if err != nil {
			return nil, "", err
		}
		if n == 0 {
			return nil, fmt.Sprintf("#%d is based on `%s`, which is no open change's PR. Merge that first.", pr.Number, forGitHub(base)), nil
		}
		st, err := c.Store.Load(ctx, n)
		if err != nil {
			return nil, "", err
		}
		below, err := c.GitHub.GetPull(ctx, st.State.PR)
		if err != nil {
			return nil, "", err
		}
		if below.Merged {
			return layers, "", nil
		}
		// One closed unmerged stops the climb as a layer.
		layers = append([]int{below.Number}, layers...)
		pr = below
	}
	return nil, fmt.Sprintf("its chain is more than %d PRs long.", maxChain), nil
}

// maxChain bounds the chains /submit climbs.
const maxChain = 50

// changeForHead is the change on branch whose PR's head branch is head,
// 0 if none: its PR, whatever its state (merged, say), the change open
// when last recorded.
func (c *Commands) changeForHead(ctx context.Context, branch, head string) (int, error) {
	for _, n := range c.Store.ChangesOnBranch(branch) {
		st, err := c.Store.Load(ctx, n)
		if err != nil {
			return 0, err
		}
		if st.State.HeadBranch == head && st.State.PR != 0 {
			return n, nil
		}
	}
	return 0, nil
}

// isBridgeHead reports whether ref is a branch the bridge pushes a
// change's PR to.
func isBridgeHead(ref string) bool { return strings.HasPrefix(ref, headPrefix) }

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
// or not even there (missing): every check commit before had (the head
// the commenter saw) must have run on sha too. CI starts on a new head
// only as GitHub gets to it, and none yet is not all passed.
func (c *Commands) checksPending(ctx context.Context, sha, before string) (pending, missing bool, err error) {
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
	if err != nil || before == "" || before == sha {
		return pending, false, err
	}
	had, _, err := names(before)
	if err != nil {
		return false, false, err
	}
	for name := range had {
		if !have[name] {
			return true, true, nil
		}
	}
	return pending, false, nil
}

// runCI runs CI (RunCI) on PR pr's branch, at head, which its PR does
// not show yet: GitHub runs it there only as the PR catches up, which
// has taken 45 minutes, and the merge waits for it. Once per head
// (HeadHints.Run), and only if it has not started by itself. A run
// that does not start is logged, and the command waits as before.
func (c *Commands) runCI(ctx context.Context, n int, pr *github.PullRequest, head string) {
	if c.RunCI == nil || !c.Hints.Run(pr.Number, pr.Head.SHA, c.now()) {
		return
	}
	if err := c.RunCI(ctx, pr.Head.Ref); err != nil {
		c.Logger.Warn("/submit: could not run CI on the branch's head its PR does not show yet", "change", n, "pr", pr.Number, "head", short(head), "err", err)
		return
	}
	c.Logger.Info("/submit: GitHub's PR lags; ran CI on its branch's head", "change", n, "pr", pr.Number, "branch", pr.Head.Ref, "head", short(head))
}

// lookPastPR asks for PR pr, whose GitHub reads lag (the PR change n's
// /submit waits on), to be looked past: the importer reads its branch
// from git, and imports the head there if GitHub moved it on from the
// one the PR shows (its rebase of it, as a merge below was), noting it
// for this command to merge at (HeadHints). The PR is synced now.
func (c *Commands) lookPastPR(n int, pr *github.PullRequest) {
	if !c.Hints.Look(pr.Number, pr.Head.SHA, c.now()) {
		return
	}
	c.Logger.Info("/submit: GitHub's PR lags; looking at its branch", "change", n, "pr", pr.Number, "shown", short(pr.Head.SHA))
	if c.Kick != nil {
		c.Kick(Key{PR: pr.Number})
	}
}
