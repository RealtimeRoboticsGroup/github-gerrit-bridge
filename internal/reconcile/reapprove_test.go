package reconcile

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/AustinSchuh/github-gerrit-bridge/internal/gerrit"
	"github.com/AustinSchuh/github-gerrit-bridge/internal/github"
	"github.com/AustinSchuh/github-gerrit-bridge/internal/state"
)

// reapproveEnv: alice's Gerrit +2 on patch set 2 mirrored as her GitHub
// approval, where GitHub owns the branches; then patch set 3 (a rebase,
// Gerrit copying her vote) pushed, and GitHub dismissing the approval
// on that push as dismissal (by, commit).
func reapproveEnv(t *testing.T, by, commit string, vote int) (*commentsEnv, int64) {
	e, _ := linkedEnv(t)
	e.runAs()
	e.c.GitHubOwned = true
	e.c.Users = &Users{Overrides: map[string]string{"alice-gh": "alice"}}
	alice := gerrit.AccountInfo{AccountID: 1, Name: "Alice Trusted", Username: "alice"}
	e.g.messages = []gerrit.ChangeMessage{{ID: "m1", Author: alice, Message: "Patch Set 2: Code-Review+2", RevisionNumber: 2}}
	e.g.vote("alice", "Code-Review", 2)
	e.sync(t)
	if len(e.h.reviews) != 1 || e.h.reviews[0].State != "APPROVED" {
		t.Fatalf("setup: %+v", e.h.reviews)
	}
	first := e.h.reviews[0].ID
	early := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := updateStateFn(context.Background(), e.st, 5, "ps3", func(s *state.Change) {
		s.Revisions = append(s.Revisions, state.Revision{PatchSet: 3, GerritSHA: "sha3", GitHubSHA: "sha3", At: early})
		s.Heads = append(s.Heads, state.Head{SHA: "sha3", At: early})
	}); err != nil {
		t.Fatal(err)
	}
	e.g.revs["sha3"], e.g.current, e.h.head = 3, "sha3", "sha3"
	e.g.vote("alice", "Code-Review", vote)
	e.h.dismiss(first, by, e.g.now())
	d := e.h.dismissals[first]
	d.Commit = commit
	e.h.dismissals[first] = d
	return e, first
}

func approvals(e *commentsEnv, commit string) int {
	n := 0
	for _, rv := range e.h.reviews {
		if rv.State == "APPROVED" && rv.User == aliceGH && rv.CommitID == commit {
			n++
		}
	}
	return n
}

// GitHub dismissed alice's approval on the push of a patch set Gerrit
// copied her +2 to: approved again, as her, on its commit, once.
func TestGitHubOwnedKeptVoteIsApprovedAgain(t *testing.T) {
	e, _ := reapproveEnv(t, "pusher", "sha3", 2)
	e.sync(t)
	if got := approvals(e, "sha3"); got != 1 {
		t.Fatalf("approvals of sha3 = %d; reviews %+v", got, e.h.reviews)
	}
	e.settled(t)
	if got := approvals(e, "sha3"); got != 1 {
		t.Errorf("approved again twice: %+v", e.h.reviews)
	}
}

// Not when a person dismissed it, nor when Gerrit did not keep the vote.
func TestGitHubOwnedReapprovalOnlyForAKeptVoteAndAPush(t *testing.T) {
	for _, tc := range []struct {
		name, by, commit string
		vote             int
	}{
		{"a person's dismissal", "mallory", "", 2},
		{"a vote not kept", "pusher", "sha3", 0},
		{"a vote lowered", "pusher", "sha3", 1},
	} {
		e, _ := reapproveEnv(t, tc.by, tc.commit, tc.vote)
		e.sync(t)
		if got := approvals(e, "sha3"); got != 0 {
			t.Errorf("%s: approved again (%+v)", tc.name, e.h.reviews)
		}
	}
}

// GitHub dismisses approvals on a change of the PR's base too, as
// whoever changed it, naming no commit: the bridge, moving the PR onto
// the branch once the PR below it merged (team1868 #204). alice's vote
// kept, she is approved again, once, saying why.
func TestGitHubOwnedKeptVoteIsApprovedAgainAfterABaseChange(t *testing.T) {
	e, first := reapproveEnv(t, "bridge", "", 2)
	d := e.h.dismissals[first]
	d.Message = github.BaseChanged
	e.h.dismissals[first] = d
	e.sync(t)
	if got := approvals(e, "sha3"); got != 1 {
		t.Fatalf("approvals of sha3 = %d; reviews %+v", got, e.h.reviews)
	}
	for _, rv := range e.h.reviews {
		if rv.State == "APPROVED" && rv.CommitID == "sha3" && !strings.Contains(rv.Body, "the change of the PR's base") {
			t.Errorf("approval says %q, want the base change named", rv.Body)
		}
	}
	e.settled(t)
	if got := approvals(e, "sha3"); got != 1 {
		t.Errorf("approved again twice: %+v", e.h.reviews)
	}
}

// GitHub moves a PR's base itself when the branch below is deleted on its
// merge, dismissing approvals as whoever merged it (team1868 #210: the
// /submit that merged #251, as its commenter). alice's vote kept, she is
// approved again.
func TestGitHubOwnedKeptVoteIsApprovedAgainAfterGitHubsRetarget(t *testing.T) {
	e, first := reapproveEnv(t, "merger", "", 2)
	d := e.h.dismissals[first]
	d.Message, d.Retarget = github.BaseChanged, true
	e.h.dismissals[first] = d
	e.sync(t)
	if got := approvals(e, "sha3"); got != 1 {
		t.Fatalf("approvals of sha3 = %d; reviews %+v", got, e.h.reviews)
	}
}

// Only GitHub's own base-change dismissal, as the bridge: not one the
// bridge made itself (its own message), nor GitHub's message given by a
// person dismissing it.
func TestGitHubOwnedReapprovalOnlyForTheBridgesBaseChange(t *testing.T) {
	for _, tc := range []struct{ name, by, message string }{
		{"the bridge's own dismissal", "bridge", "Gerrit disagrees."},
		{"a person, with GitHub's words", "mallory", github.BaseChanged},
	} {
		e, first := reapproveEnv(t, tc.by, "", 2)
		d := e.h.dismissals[first]
		d.Message = tc.message
		e.h.dismissals[first] = d
		e.sync(t)
		if got := approvals(e, "sha3"); got != 0 {
			t.Errorf("%s: approved again (%+v)", tc.name, e.h.reviews)
		}
	}
}

// Asked to review again since, alice is not approved again: a review as
// her would end that request.
func TestGitHubOwnedReapprovalLeavesAPendingRequest(t *testing.T) {
	e, _ := reapproveEnv(t, "pusher", "sha3", 2)
	e.h.requested = append(e.h.requested, aliceGH)
	e.sync(t)
	if got := approvals(e, "sha3"); got != 0 {
		t.Errorf("approved again over a pending request: %+v", e.h.reviews)
	}
}

// The approval given again is the bridge's post, not alice answering.
func TestGitHubOwnedReapprovalIsTheBridgesPost(t *testing.T) {
	e, _ := reapproveEnv(t, "pusher", "sha3", 2)
	e.sync(t)
	m := &commentMap{byGerrit: map[string]*state.Comment{}, byGitHub: map[string]*state.Comment{}}
	st, err := e.st.Load(context.Background(), 5)
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	for _, c := range st.Comments {
		if strings.HasPrefix(c.GerritID, "reapproved:") {
			c.Origin = "github" // as for an approval first given on GitHub
			id = c.GitHubID
		}
		m.add(c)
	}
	if id == 0 || !m.reviewsFromGerrit(&commentSnapshot{})[id] {
		t.Errorf("the approval given again (%d) reads as alice's own review", id)
	}
}

// carriedEnv: alice's Gerrit +2 on patch set 1, which Gerrit carried to
// patch set 2, the PR's head: cast on a commit that was never the PR's
// head (the PR made at patch set 2), it was never her GitHub approval
// (team1868 #251), where GitHub owns the branches.
func carriedEnv(t *testing.T) *commentsEnv {
	e, _ := linkedEnv(t)
	e.c.GitHubOwned = true
	e.g.owner = gerrit.AccountInfo{AccountID: 9, Username: "olive"}
	alice := gerrit.AccountInfo{AccountID: 1, Name: "Alice Trusted", Username: "alice"}
	e.g.messages = []gerrit.ChangeMessage{{ID: "m1", Author: alice, Message: "Patch Set 1: Code-Review+2", RevisionNumber: 1}}
	e.g.vote("alice", "Code-Review", 2)
	return e
}

// A +2 Gerrit carried over is approved on GitHub, as its reviewer, on the
// PR's head, once.
func TestGitHubOwnedCarriedVoteIsApproved(t *testing.T) {
	e := carriedEnv(t)
	e.sync(t)
	if got := approvals(e, "sha2"); got != 1 {
		t.Fatalf("approvals of sha2 = %d; reviews %+v", got, e.h.reviews)
	}
	for _, rv := range e.h.reviews {
		if rv.State == "APPROVED" && !strings.Contains(rv.Body, "patch set 1 carried over to patch set 2") {
			t.Errorf("approval says %q, want the carry-over named", rv.Body)
		}
	}
	e.settled(t)
	if got := approvals(e, "sha2"); got != 1 {
		t.Errorf("approved twice: %+v", e.h.reviews)
	}
}

// Not a vote that is not the reviewer's own, nor theirs any more, nor of
// their own change; not over a review of theirs or a pending request; not
// on a commit that is not the PR's head.
func TestGitHubOwnedCarriedVoteOnlyWhenTheirs(t *testing.T) {
	for name, tweak := range map[string]func(e *commentsEnv){
		"on their behalf": func(e *commentsEnv) {
			e.g.messages[0].RealAuthor = &gerrit.AccountInfo{AccountID: 9, Username: "olive"}
		},
		// A vote cast from GitHub (Run-As, tagged) is the GitHub review's:
		// reapprove's to give back, never carried from Gerrit.
		"cast from GitHub": func(e *commentsEnv) {
			e.g.messages[0].RealAuthor = &gerrit.AccountInfo{AccountID: bridgeID, Username: "bridge"}
			e.g.messages[0].Tag = mirrorTag
		},
		// As postVote reads votes: not one in Gerrit's own messages.
		"Gerrit's message": func(e *commentsEnv) { e.g.messages[0].Tag = "autogenerated:gerrit:newPatchSet" },
		"their own change": func(e *commentsEnv) { e.g.owner = gerrit.AccountInfo{AccountID: 1, Username: "alice"} },
		"lowered":          func(e *commentsEnv) { e.g.vote("alice", "Code-Review", 1) },
		"withdrawn": func(e *commentsEnv) {
			e.g.messages = append(e.g.messages, gerrit.ChangeMessage{ID: "m2", Author: e.g.messages[0].Author,
				Message: "Patch Set 2: -Code-Review", RevisionNumber: 2})
		},
		"not linked": func(e *commentsEnv) { e.c.Authors.(*fakeAuthors).linked = map[int]github.User{} },
		"a review of theirs": func(e *commentsEnv) {
			e.h.reviews = append(e.h.reviews, github.Review{ID: 77, User: aliceGH, State: "DISMISSED", CommitID: "sha1"})
		},
		"a pending request": func(e *commentsEnv) { e.h.requested = append(e.h.requested, aliceGH) },
		"not the head":      func(e *commentsEnv) { e.h.head = "sha9" }, // pushed since
		"Gerrit owns":       func(e *commentsEnv) { e.c.GitHubOwned = false },
	} {
		e := carriedEnv(t)
		tweak(e)
		e.sync(t)
		for _, rv := range e.h.reviews {
			if rv.State == "APPROVED" && rv.User == aliceGH {
				t.Errorf("%s: approved (%+v)", name, rv)
			}
		}
	}
}

// GitHub refusing the approval for good is asked once, not on every sync.
func TestGitHubOwnedCarriedVoteRefusedIsAskedOnce(t *testing.T) {
	e := carriedEnv(t)
	e.h.refuseVote = &github.APIError{Status: 422, Message: "Can not approve your own pull request"}
	e.sync(t)
	e.sync(t)
	if e.h.voteTries != 1 {
		t.Errorf("asked GitHub %d times, want once", e.h.voteTries)
	}
}
