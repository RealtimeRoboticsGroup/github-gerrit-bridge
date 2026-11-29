package reconcile

import (
	"context"
	"testing"
	"time"
)

// GitHub's PR can lag its branch for 20 minutes or more after a restack:
// with a hint (left by a waiting /submit) the importer imports the head
// the branch has, as it would once the PR showed it; without, nothing.
func TestImporterImportsTheHintedHead(t *testing.T) {
	for _, hinted := range []bool{false, true} {
		s, im, up, m1, g, _ := gerritBornWorld(t, false)
		ctx := context.Background()
		st, _ := im.Store.Load(ctx, 1)
		st.State.Origin, st.State.HeadBranch = "github", "feature"
		if err := im.Store.Save(ctx, 1, st, "GitHub-born"); err != nil {
			t.Fatal(err)
		}
		s.changes[1].Owner = s.accounts["austin"]
		s.pulls[10].Head.Ref, s.pulls[10].User.Login, s.pulls[10].Head.SHA = "feature", "austin", g[0]
		h2 := s.commit(s.rebase(g[0], m1), "one.txt", "new code\n", "More")
		s.push("github.git", h2, "refs/heads/feature") // the PR still shows g[0]
		// No push webhook: GitHub sends it as late as the PR catches up.
		im.Hints = &HeadHints{}
		if hinted {
			im.Hints.Look(10, g[0], time.Now()) // a waiting /submit asks
		}
		if err := im.Import(ctx, "main"); err != nil {
			t.Fatal(err)
		}
		if got := len(up.uploads); got != map[bool]int{false: 0, true: 1}[hinted] {
			t.Errorf("hinted %v: uploads %v", hinted, up.uploads)
		}
		st, _ = im.Store.Load(ctx, 1)
		if hinted && (len(st.Revisions) == 0 || st.Revisions[len(st.Revisions)-1].GitHubSHA != h2) {
			t.Errorf("revisions %+v, want the branch's head imported", st.Revisions)
		}
	}
}

// A look is asked for once, then again only after lookAgain while
// nothing was found; a hint holds only while the PR shows the head it was
// left at, and for headHintAge: a PR that caught up, or moved on, drops
// it.
func TestHeadHintsHoldWhileThePRLags(t *testing.T) {
	now := time.Now()
	h := &HeadHints{}
	if !h.Look(1, "a", now) || h.Look(1, "a", now.Add(time.Minute)) || !h.Looking(1, "a", now) {
		t.Fatal("a look is not asked for once")
	}
	if _, ok := h.For(1, "a", now); ok {
		t.Error("a hint before anything was found")
	}
	if !h.Look(1, "a", now.Add(lookAgain+time.Second)) {
		t.Error("a look that found nothing is not asked for again")
	}
	h.Set(1, "a", "b", now)
	if to, ok := h.For(1, "a", now.Add(time.Minute)); !ok || to != "b" {
		t.Errorf("For = %q, %v; want b", to, ok)
	}
	if h.Look(1, "a", now.Add(time.Hour)) {
		t.Error("asked to look again once found")
	}
	if _, ok := h.For(1, "b", now); ok || h.Looking(1, "a", now) {
		t.Error("a PR that caught up still has its hint")
	}
	h.Set(2, "a", "b", now)
	if _, ok := h.For(2, "a", now.Add(headHintAge+time.Minute)); ok {
		t.Error("a hint older than headHintAge holds")
	}
	var none *HeadHints
	if _, ok := none.For(1, "a", now); ok || none.Look(1, "a", now) {
		t.Error("no hints hint")
	}
}

// Synced after importing a lagging PR's branch head, the bridge leaves
// the branch as GitHub has it: the PR still shows the head before, which
// is no reason to push the imported patch set back over it.
func TestSyncLeavesALaggingPRsBranch(t *testing.T) {
	s, im, up, m1, g, _ := gerritBornWorld(t, false)
	ctx := context.Background()
	st, _ := im.Store.Load(ctx, 1)
	st.State.Origin, st.State.HeadBranch = "github", "feature"
	if err := im.Store.Save(ctx, 1, st, "GitHub-born"); err != nil {
		t.Fatal(err)
	}
	s.changes[1].Owner = s.accounts["austin"]
	s.pulls[10].Head.Ref, s.pulls[10].User.Login, s.pulls[10].Head.SHA = "feature", "austin", g[0]
	s.push("github.git", g[0], "refs/heads/feature")
	h2 := s.commit(s.rebase(g[0], m1), "one.txt", "new code\n", "More")
	s.push("github.git", h2, "refs/heads/feature") // the PR still shows g[0]
	im.Hints = &HeadHints{}
	im.Hints.Look(10, g[0], time.Now())
	c, _ := s.code(ctx)
	c.Mirror, c.Store, c.Importer = im.Mirror, im.Store, im
	if err := c.Reconcile(ctx, Key{Branch: "main"}); err != nil {
		t.Fatal(err)
	}
	if len(up.uploads) != 1 {
		t.Fatalf("uploads %v, want the branch's head imported", up.uploads)
	}
	if got := s.git("github.git", "rev-parse", "refs/heads/feature"); got != h2 {
		t.Errorf("GitHub's branch is at %s, want %s: left as GitHub has it", short(got), short(h2))
	}
}
