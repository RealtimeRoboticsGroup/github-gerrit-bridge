package reconcile

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/AustinSchuh/github-gerrit-bridge/internal/gerrit"
	"github.com/AustinSchuh/github-gerrit-bridge/internal/state"
)

// restackSites is followSites with stacks off: Gerrit-born change 1,
// merged on GitHub (its squash on both mains), and Gerrit-born changes 2
// and 3 above it, still on its patch set.
func restackSites(t *testing.T) (*sites, *Code, map[int]string) {
	t.Helper()
	ctx := context.Background()
	s, c, base := followSites(t)
	c.NoStacks, c.Holds, c.BridgeAccount = true, &Holds{}, 99
	s.accounts["bridge"] = gerrit.AccountInfo{AccountID: 99, Username: "bridge"}
	revs := map[int]string{}
	parent := base
	for n := 1; n <= 3; n++ {
		msg := "Change " + string(rune('0'+n)) + "\n\nChange-Id: " + cid(n) + "\n"
		revs[n] = s.commit(parent, string(rune('a'+n)), "x\n", msg)
		ci := s.change(n, cid(n), revs[n], msg, "NEW")
		r := ci.Revisions[revs[n]]
		r.Uploader = gerrit.AccountInfo{AccountID: 7, Username: "austin"}
		ci.Revisions[revs[n]] = r
		s.save(ctx, c.Store, n, &state.Change{State: state.ChangeState{Change: n, ChangeID: cid(n), PR: 10 * n, Branch: "main",
			Origin: "gerrit", HeadBranch: "gerrit/" + cid(n), Lifecycle: "NEW"},
			Revisions: []state.Revision{{PatchSet: 1, GerritSHA: revs[n], GitHubSHA: revs[n]}}})
		parent = revs[n]
	}
	// Change 1 merges on GitHub, squashed; Gerrit follows.
	squash := s.commit(base, "b", "x\n", "Change 1 (#10)\n\nChange-Id: "+cid(1)+"\n")
	s.push("github.git", squash, "refs/heads/main")
	s.push("gerrit.git", squash, "refs/heads/main")
	// Marked merged at it, its last patch set (Gerrit's check-and-fix).
	c1 := s.changes[1]
	c1.Status, c1.CurrentRevision = "MERGED", squash
	c1.Revisions[squash] = gerrit.RevisionInfo{Number: 2, Ref: "refs/changes/01/1/2", Kind: "REWORK",
		Commit: commitInfo(s.gitOut("work", "log", "-1", "--format="+commitInfoFormat, squash))}
	s.push("gerrit.git", squash, "refs/changes/01/1/2")
	st, _ := c.Store.Load(ctx, 1)
	st.State.Lifecycle = "MERGED"
	s.save(ctx, c.Store, 1, st)
	return s, c, revs
}

func restackOnce(t *testing.T, c *Code) bool {
	t.Helper()
	ctx := context.Background()
	snap, err := c.observe(ctx, "main", nil)
	if err != nil {
		t.Fatal(err)
	}
	did, err := c.restack(ctx, snap)
	if err != nil {
		t.Fatal(err)
	}
	return did
}

// docs/no-stacks.md: once a change merges on GitHub, the bridge rebases
// in Gerrit the chain of Gerrit-born changes standing on it, in one
// rebase:chain on its top, on the uploaders' behalf; then nothing more.
func TestRestackRebasesTheChainOnAMergedChange(t *testing.T) {
	s, c, revs := restackSites(t)
	if !restackOnce(t, c) {
		t.Fatal("nothing rebased")
	}
	if !slices.Equal(s.rebases, []string{"rebase:chain 3 as bridge"}) {
		t.Errorf("rebases = %v, want one rebase:chain on the top", s.rebases)
	}
	main := s.ref("gerrit.git", "refs/heads/main")
	c2, c3 := s.changes[2], s.changes[3]
	if p := c2.Revisions[c2.CurrentRevision].Commit.Parents[0].Commit; p != main {
		t.Errorf("change 2 on %s, want main's %s", short(p), short(main))
	}
	if p := c3.Revisions[c3.CurrentRevision].Commit.Parents[0].Commit; p != c2.CurrentRevision || c3.CurrentRevision == revs[3] {
		t.Errorf("change 3 on %s, want change 2's new %s", short(p), short(c2.CurrentRevision))
	}
	if r := c2.Revisions[c2.CurrentRevision]; r.Uploader.AccountID != 7 || r.RealUploader == nil || r.RealUploader.AccountID != 99 {
		t.Errorf("change 2's new patch set: uploader %d, real %v", r.Uploader.AccountID, r.RealUploader)
	}
	if restackOnce(t, c) || len(s.rebases) != 1 {
		t.Errorf("rebased again: %v", s.rebases)
	}
}

// A /submit climbing the chain holds the next layer: that one is rebased
// alone, and the one above it left on its older patch set while it is
// held (no rebase after every merge: O(n²)). Let go, the bridge finishes
// its own restack: the layer above an older patch set of a change it
// rebased is rebased then, once.
func TestRestackHeldLayerAloneThenTheRest(t *testing.T) {
	s, c, revs := restackSites(t)
	c.Holds.Hold(2, 1)
	restackOnce(t, c)
	if !slices.Equal(s.rebases, []string{"rebase 2 as bridge"}) || s.changes[3].CurrentRevision != revs[3] {
		t.Fatalf("held: rebases %v, change 3 at %s: want change 2 alone, 3 left", s.rebases, short(s.changes[3].CurrentRevision))
	}
	if restackOnce(t, c) || len(s.rebases) != 1 {
		t.Errorf("still held: rebased %v", s.rebases)
	}
	c.Holds.Release(2)
	if !restackOnce(t, c) || !slices.Equal(s.rebases, []string{"rebase 2 as bridge", "rebase:chain 3 as bridge"}) {
		t.Errorf("let go: rebases %v, want the rest rebased once", s.rebases)
	}
	if p := s.changes[3].Revisions[s.changes[3].CurrentRevision].Commit.Parents[0].Commit; p != s.changes[2].CurrentRevision {
		t.Errorf("change 3 on %s, want change 2's %s", short(p), short(s.changes[2].CurrentRevision))
	}
}

// Only the patch set the bridge rebased away from is its restack: a
// change on an older patch set of one rebased otherwise (its owner's own
// rebase, or the bridge's import of a pure rebase pushed to GitHub) stays
// as Gerrit has it (rule 2 freezes it).
func TestRestackLeavesAnOutdatedParentItDidNotRebase(t *testing.T) {
	s, c, _ := restackSites(t)
	ctx := context.Background()
	c.Holds.Hold(2, 1)
	restackOnce(t, c)
	c.Holds.Release(2)
	st, _ := c.Store.Load(ctx, 2)
	st.State.RestackedFrom = ""
	s.save(ctx, c.Store, 2, st)
	if restackOnce(t, c) || len(s.rebases) != 1 {
		t.Errorf("rebased %v, want only the climb's", s.rebases)
	}
}

// What the bridge rebased alone is recorded: after a restart (nothing
// held), what stood on it is rebased all the same.
func TestRestackFinishesAfterARestart(t *testing.T) {
	s, c, _ := restackSites(t)
	ctx := context.Background()
	c.Holds.Hold(2, 1)
	restackOnce(t, c)
	if st, _ := c.Store.Load(ctx, 2); st.State.RestackedFrom == "" {
		t.Fatal("the rebase alone was not recorded")
	}
	c.Holds = &Holds{} // a restart
	if !restackOnce(t, c) || !slices.Equal(s.rebases, []string{"rebase 2 as bridge", "rebase:chain 3 as bridge"}) {
		t.Errorf("after a restart: rebases %v", s.rebases)
	}
}

// GitHub-born changes are their authors': neither one standing on a
// merged change, nor the changes above it, are rebased.
func TestRestackLeavesGitHubBorn(t *testing.T) {
	s, c, _ := restackSites(t)
	ctx := context.Background()
	st, _ := c.Store.Load(ctx, 2)
	st.State.Origin = "github"
	s.save(ctx, c.Store, 2, st)
	if restackOnce(t, c) || len(s.rebases) != 0 {
		t.Errorf("rebased %v", s.rebases)
	}
}

// The chain above a Gerrit-born change stops at a GitHub-born one: the
// rebase:chain is on the last Gerrit-born change below it.
func TestRestackStopsBelowGitHubBorn(t *testing.T) {
	s, c, _ := restackSites(t)
	ctx := context.Background()
	st, _ := c.Store.Load(ctx, 3)
	st.State.Origin = "github"
	s.save(ctx, c.Store, 3, st)
	restackOnce(t, c)
	if !slices.Equal(s.rebases, []string{"rebase:chain 2 as bridge"}) {
		t.Errorf("rebases = %v, want only change 2's", s.rebases)
	}
}

// With stacks, or where Gerrit owns the branch, GitHub's restack (or
// nobody) moves them: the bridge rebases nothing.
func TestRestackOnlyWithoutStacksWhereGitHubOwns(t *testing.T) {
	for _, tc := range []struct{ owned, noStacks bool }{{true, false}, {false, true}} {
		s, c, _ := restackSites(t)
		c.GitHubOwned, c.NoStacks = tc.owned, tc.noStacks
		if restackOnce(t, c) || len(s.rebases) != 0 {
			t.Errorf("%+v: rebased %v", tc, s.rebases)
		}
	}
}

// A rebase Gerrit refuses (no Rebase permission, or a conflict) leaves
// the chain as it is, with one notice per patch set to rebase it in
// Gerrit.
func TestRestackRefusedSaysSoOnce(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		s, c, _ := restackSites(t)
		if conflict {
			s.conflicts = map[int]bool{2: true}
		} else {
			s.refuseRebase = true
		}
		for range 2 {
			if restackOnce(t, c) {
				t.Errorf("conflict %v: said it rebased", conflict)
			}
		}
		n := 0
		for _, m := range s.reviewMsgs[2] {
			if strings.Contains(m, "rebase it in Gerrit") {
				n++
			}
		}
		if n != 1 {
			t.Errorf("conflict %v: %d notices, want 1: %q", conflict, n, s.reviewMsgs[2])
		}
		if want := map[bool]string{true: "conflicts", false: "would not rebase"}[conflict]; !slices.ContainsFunc(s.reviewMsgs[2], func(m string) bool { return strings.Contains(m, want) }) {
			t.Errorf("conflict %v: notice %q, want it to say %q", conflict, s.reviewMsgs[2], want)
		}
	}
}

// Just merged, before the bridge records it, the merged change is still
// in the look, its last patch set the commit on the branch: a change
// rebased onto that is where it belongs, and is not rebased again.
func TestRestackNotAgainOnTheBranch(t *testing.T) {
	s, c, _ := restackSites(t)
	ctx := context.Background()
	st, _ := c.Store.Load(ctx, 1)
	st.State.Lifecycle = "NEW" // not recorded yet
	s.save(ctx, c.Store, 1, st)
	if !restackOnce(t, c) {
		t.Fatal("nothing rebased")
	}
	if restackOnce(t, c) || len(s.rebases) != 1 {
		t.Errorf("rebased again: %v", s.rebases)
	}
}

// Rebased meanwhile (Gerrit's Rebase button, between the look and the
// call): Gerrit says it is up to date, which is done, not a refusal.
func TestRestackUpToDateIsDone(t *testing.T) {
	s, c, _ := restackSites(t)
	ctx := context.Background()
	snap, err := c.observe(ctx, "main", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Gerrit.Do(ctx, "POST", "changes/3/rebase:chain", map[string]any{"on_behalf_of_uploader": true}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.restack(ctx, snap); err != nil {
		t.Fatal(err)
	}
	said := slices.ContainsFunc(s.reviewMsgs[2], func(m string) bool { return strings.Contains(m, "rebase it in Gerrit") })
	if said || len(s.rebases) != 2 {
		t.Errorf("rebases %v, notices %q: want the second answered up to date, unsaid", s.rebases, s.reviewMsgs[2])
	}
}

// A branch's reconcile rebases before it plans, and plans from what
// Gerrit has then, so what it pushes is the rebased chain, never the
// patch sets it rebased away from.
func TestReconcileRestacksFirst(t *testing.T) {
	s, c, revs := restackSites(t)
	c.Publishable = func(context.Context, int) (bool, bool) { return true, true }
	if err := c.Reconcile(context.Background(), Key{Branch: "main"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(s.rebases, "rebase:chain 3 as bridge") {
		t.Errorf("rebases = %v", s.rebases)
	}
	for _, n := range []int{2, 3} {
		head := s.git("github.git", "for-each-ref", "--format=%(objectname)", "refs/heads/gerrit/"+cid(n))
		if head == "" {
			t.Errorf("change %d not pushed", n)
			continue
		}
		if s.git("github.git", "rev-list", head) == "" || strings.Contains(s.git("github.git", "rev-list", head), revs[n]) {
			t.Errorf("change %d's branch has the patch set it was rebased away from (%s)", n, short(revs[n]))
		}
	}
}
