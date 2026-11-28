package reconcile

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/AustinSchuh/github-gerrit-bridge/internal/gerrit"
)

// A stack rebased in Gerrit, every change at once, is pushed so that
// each PR's branch still descends from the branch of the PR below it:
// the upper one's rebase merges in the commit made for the lower one in
// the same push, not the lower one's Gerrit commit. Otherwise the two
// branches meet at two merge bases, GitHub diffs from the older one, and
// the upper PR shows everything merged since (team1868 #203,
// 2026-11-28: MuJoCo). The commits are made alike wherever the branches
// belong (appendCommits).
func TestStackRebasedInGerritStaysAStack(t *testing.T) {
	s, im, _, m1, g, ids := gerritBornWorld(t, true)
	ctx := context.Background()
	c, _ := s.code(ctx)
	c.Mirror, c.Store = im.Mirror, im.Store
	// Both rebased onto main in Gerrit: patch set 2 of each.
	newPS := func(n int, rev string) {
		ci := s.changes[n]
		commit := commitInfo(s.gitOut("work", "log", "-1", "--format="+commitInfoFormat, rev))
		ps := len(ci.Revisions) + 1
		ref := fmt.Sprintf("refs/changes/%02d/%d/%d", n%100, n, ps)
		ci.Revisions[rev] = gerrit.RevisionInfo{Number: ps, Ref: ref, Kind: "TRIVIAL_REBASE", Commit: commit, Uploader: s.accounts["austin"]}
		ci.CurrentRevision = rev
		s.push("gerrit.git", rev, ref)
	}
	r1 := s.rebase(g[0], m1)
	r2 := s.rebase(g[1], r1)
	newPS(1, r1)
	newPS(2, r2)
	if err := c.Reconcile(ctx, Key{Branch: "main"}); err != nil {
		t.Fatal(err)
	}
	lower := s.git("github.git", "rev-parse", "refs/heads/gerrit/"+ids[0])
	upper := s.git("github.git", "rev-parse", "refs/heads/gerrit/"+ids[1])
	if lower == g[0] || upper == g[1] {
		t.Fatalf("not pushed: lower %s, upper %s", short(lower), short(upper))
	}
	if !slices.Contains(strings.Fields(s.git("github.git", "rev-list", upper)), lower) {
		t.Errorf("the upper PR's branch (%s, parents %s) does not descend from the lower's (%s)",
			short(upper), s.git("github.git", "log", "-1", "--format=%P", upper), short(lower))
	}
	if s.git("github.git", "rev-parse", upper+"^{tree}") != s.git("work", "rev-parse", r2+"^{tree}") {
		t.Error("the upper PR's branch does not have its patch set's tree")
	}
}

// So too a new change, first put on GitHub on top of a change whose new
// patch set goes up in the same push: its branch descends from the one
// below's, not from that one's Gerrit commit.
func TestNewChangeOnARebasedOneStaysAStack(t *testing.T) {
	s, im, _, m1, g, ids := gerritBornWorld(t, false)
	ctx := context.Background()
	c, _ := s.code(ctx)
	c.Mirror, c.Store = im.Mirror, im.Store
	r1 := s.rebase(g[0], m1)
	ci := s.changes[1]
	ci.Revisions[r1] = gerrit.RevisionInfo{Number: 2, Ref: "refs/changes/01/1/2", Kind: "TRIVIAL_REBASE", Uploader: s.accounts["austin"],
		Commit: commitInfo(s.gitOut("work", "log", "-1", "--format="+commitInfoFormat, r1))}
	ci.CurrentRevision = r1
	s.push("gerrit.git", r1, "refs/changes/01/1/2")
	msg3 := "Three\n\nChange-Id: " + cid(3) + "\n"
	c3 := s.commit(r1, "three.txt", "3\n", msg3)
	ci3 := s.change(3, cid(3), c3, msg3, "NEW")
	rv := ci3.Revisions[c3]
	rv.Uploader = s.accounts["austin"]
	ci3.Revisions[c3] = rv
	if err := c.Reconcile(ctx, Key{Branch: "main"}); err != nil {
		t.Fatal(err)
	}
	lower := s.git("github.git", "rev-parse", "refs/heads/gerrit/"+ids[0])
	upper := strings.TrimSpace(s.gitOut("github.git", "rev-parse", "--verify", "--quiet", "refs/heads/gerrit/"+cid(3)))
	if lower == g[0] || upper == "" {
		t.Fatalf("not pushed: lower %s, new %s", short(lower), short(upper))
	}
	if !slices.Contains(strings.Fields(s.git("github.git", "rev-list", upper)), lower) {
		t.Errorf("the new change's branch (%s, parents %s) does not descend from the one below's (%s)",
			short(upper), s.git("github.git", "log", "-1", "--format=%P", upper), short(lower))
	}
	if s.git("github.git", "rev-parse", upper+"^{tree}") != s.git("work", "rev-parse", c3+"^{tree}") {
		t.Error("the new change's branch does not have its tree")
	}
}
