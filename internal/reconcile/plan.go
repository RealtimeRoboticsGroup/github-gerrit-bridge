package reconcile

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/AustinSchuh/github-gerrit-bridge/internal/github"
	"github.com/AustinSchuh/github-gerrit-bridge/internal/state"
)

// GerritChange is a change as the code reconciler sees it.
type GerritChange struct {
	Number   int
	ChangeID string
	Status   string // NEW, MERGED, ABANDONED
	WIP      bool
	Private  bool
	Subject  string
	Message  string
	PatchSet int
	Revision string // current patch set
	Parent   string // its first parent
	URL      string
	// Owner and Uploader (of the current patch set) are Gerrit usernames.
	Owner, Uploader string
	// OwnerID, UploaderID and RealUploaderID (0 unless the patch set was
	// uploaded on the uploader's behalf) are their accounts.
	OwnerID, UploaderID, RealUploaderID int
	// RealUploaderUnknown: uploaded on the uploader's behalf by someone
	// Gerrit did not name.
	RealUploaderUnknown bool
	// Kind is the current patch set's (gerrit.RevisionInfo.Kind).
	Kind string
}

// changeIDPattern is a Change-Id as Gerrit makes them.
var changeIDPattern = regexp.MustCompile(`^I[0-9a-f]{40}$`)

// Snapshot is everything the planner needs about one target branch.
type Snapshot struct {
	// Branch is the Gerrit target branch; the GitHub branch has the same
	// name (Gerrit replicates it). DefaultBranch is GitHub's.
	Branch, DefaultBranch string
	// Changes holds the branch's open changes, plus closed ones the bridge
	// has state for.
	Changes map[int]*GerritChange
	// OnBranch is true for parent SHAs in the target branch's history.
	OnBranch map[string]bool
	// GitHubBranches maps bridge-owned GitHub branches to their SHAs.
	GitHubBranches map[string]string
	// PRs are the pull requests the bridge manages or may adopt.
	PRs map[int]*github.PullRequest
	// Stacks are the stacks that contain any of PRs.
	Stacks []*github.Stack
	// State is the bridge's stored state per change.
	State map[int]*state.Change
	// OnGitHubBranch is true for merged revisions already on GitHub's copy
	// of the target branch (replication has pushed them).
	OnGitHubBranch map[string]bool
	// GitHubOwned says GitHub owns the target branch (design §3.1): a
	// change merges in Gerrit only when GitHub's branch brings in a commit
	// with its Change-Id, and nothing makes its PR show merged.
	GitHubOwned bool
	// NoStacks: Gerrit-born chains are in no GitHub stack (docs/no-stacks.md,
	// github.stacks false). The bridge's own stacks are dissolved; those
	// with a GitHub-born PR in them are left as they are.
	NoStacks bool
	// Held are the changes a /submit climb rebased alone (Holds): rule 2
	// leaves the PRs on their older patch sets where they are.
	Held map[int]bool
	// below is parentsTrusted's reader for this look (Code.snapReader).
	below belowReader
	// SameTree maps a change to its GitHub head when that head has the
	// current patch set's tree and stands on the same parent: rule 1 says
	// they are the same revision (e.g. a commit-message edit in Gerrit), so
	// nothing is pushed.
	SameTree map[int]string
	// HasParent marks changes whose GitHub head already contains the
	// GitHub commit of the current patch set's parent, so a new patch set
	// goes on top as a plain commit; otherwise (rebased in Gerrit) it is a
	// merge of the new parent.
	HasParent map[int]bool
	// Repo is the GitHub repository, owner/name.
	Repo string
	// NoPush marks GitHub-born changes from forks whose authors do not
	// allow maintainers to push: Gerrit edits stay in Gerrit.
	NoPush map[int]bool
	// Withheld marks changes whose code differs from the target branch
	// under .github/ (design §7.1): GitHub runs workflows from any branch
	// pushed to the repository, with its secrets, so nothing is pushed for
	// them, and a change without a PR yet gets none.
	Withheld map[int]bool
	// Foreign marks GitHub-born changes whose current patch set was
	// uploaded in Gerrit by someone who may not push to the PR author's
	// branch (design §7.1): Gerrit lets anyone registered add a patch set
	// to any change, but on GitHub only the author and maintainers may
	// push to it. Nothing of it reaches the PR: not its code, nor its
	// commit message.
	Foreign map[int]bool
	// Unlinked marks changes no PR is linked to that the importer made for
	// one: the GitHub-PR trailer, which anyone adding a patch set can
	// write (fourth audit), names a PR, and the change's owner, whom no
	// patch set changes, is the bridge or that PR's author.
	Unlinked map[int]bool
	// Deferred marks changes without a PR yet whose owner has used up
	// their budget of new PRs (Code.PRBudget): not mirrored for now.
	Deferred map[int]bool
	// Hold marks changes whose PR's edits, draft toggles, closes or
	// reopens were mirrored to Gerrit once in this reconcile already:
	// newer ones wait for the next, so someone editing their PR over and
	// over cannot keep the branch from converging, and the plan leaves
	// the PR's text, draft and open state as they are, not undoing them.
	Hold map[int]bool
}

// hold sets Hold for the changes of PRs in handled.
func (s *Snapshot) hold(handled map[int]bool) {
	s.Hold = map[int]bool{}
	for n, st := range s.State {
		if st != nil && st.State.PR != 0 && handled[st.State.PR] {
			s.Hold[n] = true
		}
	}
}

// githubBorn reports whether change n came from a GitHub PR.
func (s *Snapshot) githubBorn(n int) bool {
	st := s.State[n]
	return st != nil && st.State.Origin == "github"
}

// head is the GitHub branch holding change n: the user's own branch for a
// GitHub-born change, else the bridge's gerrit/<Change-Id>.
func (s *Snapshot) head(n int, changeID string) string {
	if st := s.State[n]; st != nil && st.State.Origin == "github" && st.State.HeadBranch != "" {
		return st.State.HeadBranch
	}
	return HeadBranch(s.Branch, s.DefaultBranch, changeID)
}

// movedByGitHub reports whether pr, of a change on parent, is GitHub's to
// move onto the branch: parent is a patch set of a change merged into it,
// and pr is based on that change's branch or already on the branch.
func (s *Snapshot) movedByGitHub(pr *github.PullRequest, parent string) bool {
	if pr == nil {
		return false
	}
	for n, st := range s.State {
		ch := s.Changes[n]
		if st.State.Lifecycle != "MERGED" && (ch == nil || ch.Status != "MERGED") {
			continue
		}
		if pr.Base.Ref != s.Branch && pr.Base.Ref != s.head(n, st.State.ChangeID) {
			continue
		}
		for _, r := range st.Revisions {
			if r.GerritSHA == parent {
				return true
			}
		}
	}
	return false
}

// restackingOnto reports whether pr, whose change's parent is parent, is
// in a stack on the branch of an open change whose older patch set parent
// is, and whose current patch set is an import from GitHub (its restack
// of that change's PR, after a merge below).
func (s *Snapshot) restackingOnto(pr *github.PullRequest, parent string, mirrored map[int]*GerritChange) bool {
	if pr == nil || pr.State != "open" || !slices.ContainsFunc(s.Stacks, func(st *github.Stack) bool { return slices.Contains(st.Numbers(), pr.Number) }) {
		return false
	}
	for m, c := range mirrored {
		st := s.State[m]
		if st == nil || c.Revision == parent || pr.Base.Ref != s.head(m, c.ChangeID) {
			continue
		}
		older, imported := false, false
		for _, r := range st.Revisions {
			older = older || r.GerritSHA == parent
			imported = imported || (r.GerritSHA == c.Revision && r.Imported)
		}
		if older && imported {
			return true
		}
	}
	return false
}

// frozenNote is the note on a frozen PR (rule 2): what it is, and how its
// change gets up to date, which for a GitHub-born one, without stacks, is
// its author's to do on GitHub (only a change's owner may rebase it in
// Gerrit where GitHub owns the branches, and nothing restacks it).
func frozenNote(s *Snapshot, born bool, parent string) string {
	switch {
	case !s.NoStacks:
		return "⚠️ This change is based on an outdated or unmerged parent, so this PR is diffed against that exact commit and is not in the stack. Rebase it in Gerrit to rejoin the stack."
	case born && s.onMerged(parent):
		return fmt.Sprintf("⚠️ The PR below this one merged, so this PR is diffed against the exact commit it was based on. To bring it up to date, "+
			"change this PR's base to `%s` and merge `%s` into its branch (GitHub's Update branch).", forGitHub(s.Branch), forGitHub(s.Branch))
	case born:
		return "⚠️ The change below this one has moved on, so this PR is diffed against the exact commit it was based on. To bring it up to date, " +
			"rebase its branch onto the PR below it, or rebase its change in Gerrit."
	default:
		return "⚠️ This change is based on an outdated or unmerged parent, so this PR is diffed against that exact commit. Rebase it in Gerrit to bring it up to date."
	}
}

// onMerged reports whether parent is a patch set of a merged change.
func (s *Snapshot) onMerged(parent string) bool {
	for m, st := range s.State {
		if ch := s.Changes[m]; st.State.Lifecycle != "MERGED" && (ch == nil || ch.Status != "MERGED") {
			continue
		}
		if slices.ContainsFunc(st.Revisions, func(r state.Revision) bool { return r.GerritSHA == parent }) {
			return true
		}
	}
	return false
}

// isForkHead reports whether head is a branch in a fork. No PR can be
// based on one, so a change above it gets a frozen base.
func isForkHead(head string) bool {
	_, _, fork := github.SplitHeadKey(head)
	return fork
}

// ghCommit is the GitHub commit standing for Gerrit commit sha: the one
// recorded for it, else sha itself. A commit on the target branch is
// itself on both sides (replication puts it there), whatever a merged
// change's record says it stood for while it was open.
func (s *Snapshot) ghCommit(sha string) string {
	if s.OnBranch[sha] {
		return sha
	}
	for _, st := range s.State {
		for i := len(st.Revisions) - 1; i >= 0; i-- {
			if r := st.Revisions[i]; r.GerritSHA == sha && r.GitHubSHA != "" {
				return r.GitHubSHA
			}
		}
	}
	return sha
}

// githubFor maps a GitHub commit of change n to the Gerrit commit it was
// synced with. Gerrit's own commits of the change stand for themselves.
func (s *Snapshot) githubFor(n int) map[string]string {
	m := map[string]string{}
	if st := s.State[n]; st != nil {
		for _, r := range st.Revisions {
			if _, ok := m[r.GerritSHA]; !ok {
				m[r.GerritSHA] = r.GerritSHA
			}
		}
		for _, r := range st.Revisions {
			m[r.GitHubSHA] = r.GerritSHA
		}
	}
	return m
}

// bridgeHead is the GitHub head of change n, on branch head, if it stands
// for the current patch set: Gerrit's commit itself (a first
// export) or one with its tree and parent (rule 1). Any other head the
// bridge did not record is someone's push, which only the importer may
// map to a patch set (design §5.2.2).
func (s *Snapshot) bridgeHead(n int, head string) string {
	gh, c := s.GitHubBranches[head], s.Changes[n]
	if c == nil || gh == "" || (gh != c.Revision && s.SameTree[n] != gh) {
		return ""
	}
	return gh
}

// ActionKind orders actions: a plan is applied in this order.
type ActionKind int

const (
	PushBranches ActionKind = iota
	Unstack
	CreatePR
	UpdatePR
	SetDraft
	CreateStack
	AddToStack
	ClosePR
	DeleteBranches
)

var kindNames = [...]string{"push", "unstack", "create-pr", "update-pr", "set-draft", "create-stack", "add-to-stack", "close-pr", "delete-branches"}

func (k ActionKind) String() string { return kindNames[k] }

// Action is one step toward the desired state.
type Action struct {
	Kind   ActionKind
	Change int
	PR     int
	NodeID string
	// Refs maps branch -> new SHA ("" deletes), and Leases branch ->
	// SHA it must currently have ("" means it must not exist).
	Refs, Leases map[string]string
	// Appends are pushes that add a commit with the patch set's tree on
	// top of the user's branch instead of replacing it.
	Appends map[string]Append
	New     *github.NewPull
	Update  *github.PullUpdate
	Draft   bool
	Stack   int
	PRs     []int
	Comment string
	// Early runs it before the branch pushes (parkBeforePush): a PR moved
	// off a branch the push moves. Holds is that branch, for the push to
	// leave if it fails.
	Early bool
	Holds string
}

func (a Action) String() string {
	var b strings.Builder
	b.WriteString(a.Kind.String())
	if a.Early {
		b.WriteString(" early")
	}
	if a.Change != 0 {
		fmt.Fprintf(&b, " change=%d", a.Change)
	}
	if a.PR != 0 {
		fmt.Fprintf(&b, " pr=#%d", a.PR)
	}
	switch a.Kind {
	case PushBranches, DeleteBranches:
		names := make([]string, 0, len(a.Refs))
		for n, sha := range a.Refs {
			if sha == "" {
				names = append(names, n+"=delete")
			} else {
				names = append(names, n+"="+short(sha))
			}
		}
		for n, a := range a.Appends {
			names = append(names, n+"+=ps"+fmt.Sprint(a.PatchSet))
		}
		sort.Strings(names)
		b.WriteString(" " + strings.Join(names, " "))
	case CreatePR:
		fmt.Fprintf(&b, " head=%s base=%s draft=%v title=%q", a.New.Head, a.New.Base, a.New.Draft, a.New.Title)
	case UpdatePR:
		if a.Update.Base != nil {
			fmt.Fprintf(&b, " base=%s", *a.Update.Base)
		}
		if a.Update.Title != nil {
			fmt.Fprintf(&b, " title=%q", *a.Update.Title)
		}
		if a.Update.Body != nil {
			b.WriteString(" body")
		}
		if a.Update.State != nil {
			fmt.Fprintf(&b, " state=%s", *a.Update.State)
		}
	case SetDraft:
		fmt.Fprintf(&b, " draft=%v", a.Draft)
	case Unstack:
		fmt.Fprintf(&b, " stack=#%d", a.Stack)
	case CreateStack, AddToStack:
		if a.Stack != 0 {
			fmt.Fprintf(&b, " stack=#%d", a.Stack)
		}
		fmt.Fprintf(&b, " prs=%v", a.PRs)
	}
	return b.String()
}

func short(sha string) string { return sha[:min(len(sha), 8)] }

// Append exports a patch set as a commit the bridge builds: the patch
// set's tree on a GitHub-side parent. Used when GitHub's history differs
// from Gerrit's (design §2, "same trees"):
//   - a Gerrit edit to a GitHub-born change goes on top of the user's
//     branch (a fast-forward, so `git pull` works);
//   - a change whose parent is GitHub-born sits on the parent's GitHub
//     commit rather than on Gerrit's squash of it;
//   - a new patch set of a Gerrit-born change goes on top of its PR's
//     history (design §5.2.1).
type Append struct {
	Change   int
	PatchSet int
	Revision string // Gerrit commit whose tree to use
	Onto     string // parent of the new commit
	Lease    string // what the branch must hold now ("" = absent)
	// KeepMessage reuses the patch set's message (a re-parented change)
	// instead of "Patchset N" (an edit appended to a branch).
	KeepMessage bool
	// Merge, if set, is a second parent: the new base of a patch set that
	// was rebased in Gerrit.
	Merge string
	// Force pushes Revision itself instead: the merged commit swapped onto
	// a GitHub-born PR's branch at submit (design §6.7).
	Force bool
}

// Desired is what one mirrored change should look like on GitHub.
type Desired struct {
	Change   int
	Head     string
	Base     string
	Frozen   string // frozen base branch, if any
	FrozenAt string
	PR       int // existing PR, 0 if none yet
	Title    string
	Body     string // as the plan writes it
	BodyHash string
	Draft    bool
}

// drop removes the actions on the changes in skip.
func (p *Plan) drop(skip *skips) {
	p.Actions = slices.DeleteFunc(p.Actions, func(a Action) bool {
		return (a.Change != 0 && skip.changes[a.Change]) || (isStackAction(a.Kind) && skip.stacks[a.String()]) ||
			(a.Kind == UpdatePR && a.Update.State == nil && a.Update.Base == nil && skip.texts[a.PR])
	})
}

// skips are what one reconcile leaves out: changes whose PR GitHub
// refused an action on (refusedByGitHub), stack actions GitHub refused,
// which are no one change's, and PRs whose text updates wait for a budget.
type skips struct {
	changes map[int]bool
	stacks  map[string]bool // Action.String()
	texts   map[int]bool    // PR
}

func newSkips() *skips {
	return &skips{changes: map[int]bool{}, stacks: map[string]bool{}, texts: map[int]bool{}}
}

func isStackAction(k ActionKind) bool { return k == CreateStack || k == AddToStack || k == Unstack }

// Plan is the planner's output.
type Plan struct {
	Actions []Action
	Desired map[int]*Desired
	// Paths are the linear chains, bottom first; those of length >= 2 are
	// GitHub stacks.
	Paths [][]int
}

// MakePlan computes the actions that bring GitHub in line with Gerrit for
// one target branch. It is pure: same snapshot, same plan.
func MakePlan(s *Snapshot) *Plan {
	p := &Plan{Desired: map[int]*Desired{}}

	// Mirrored changes and their current revisions.
	mirrored := map[int]*GerritChange{}
	byRev := map[string]int{}
	for n, c := range s.Changes {
		if _, onGitHub := s.GitHubBranches[s.head(n, c.ChangeID)]; (s.Withheld[n] || s.Deferred[n]) && !onGitHub {
			continue // never exported (or not yet): no branch, no PR
		}
		if s.Unlinked[n] {
			// A PR's import whose link is not saved yet: the importer
			// links it (Importer.ownUpload), not a Gerrit-born change to
			// open a second PR for.
			continue
		}
		if c.Status == "NEW" && !c.Private {
			mirrored[n] = c
			byRev[c.Revision] = n
		}
	}

	// Parent edges: a change stacks on another only if its parent is that
	// change's *current* patch set (rule 2).
	parentOf := map[int]int{}
	for n, c := range mirrored {
		// No PR can be based on a fork's branch, so a change above a
		// fork PR's change is not stacked on it (it gets a frozen base).
		if pn, ok := byRev[c.Parent]; ok && pn != n && !isForkHead(s.head(pn, mirrored[pn].ChangeID)) {
			parentOf[n] = pn
		}
	}
	p.Paths = linearPaths(mirrored, parentOf)
	pathOf := map[int][]int{}
	for _, path := range p.Paths {
		for _, n := range path {
			pathOf[n] = path
		}
	}

	// Existing PRs: the linked one, else adopt an open PR on the head
	// branch (state lost or not yet saved).
	prFor := map[int]*github.PullRequest{}
	byHead := map[string]*github.PullRequest{}
	for _, pr := range s.PRs {
		if pr.State == "open" {
			byHead[pr.HeadKey(s.Repo)] = pr
		}
	}
	for n, c := range s.Changes {
		if st := s.State[n]; st != nil && st.State.PR != 0 && s.PRs[st.State.PR] != nil {
			prFor[n] = s.PRs[st.State.PR]
		} else if pr := byHead[s.head(n, c.ChangeID)]; pr != nil {
			prFor[n] = pr
		}
	}

	// The current patch sets kept off their own authors' branches.
	foreignRev := map[string]bool{}
	for m := range s.Foreign {
		if c := s.Changes[m]; c != nil {
			foreignRev[c.Revision] = true
		}
	}

	// Desired branches and PR shape.
	refs := map[string]string{}
	appends := map[string]Append{}
	firstExports := map[string]int{} // Gerrit's commit pushed as is, by branch
	finalBase := map[int]string{}    // PR -> base after this plan
	// PRs with a push not yet imported, where GitHub owns the branches:
	// their base and stack wait for it.
	pendingPush := map[int]bool{}
	// reopening are PRs reopened on their old base this pass, moved (and
	// stacked) next pass.
	reopening := map[int]bool{}
	for _, n := range sortedKeys(mirrored) {
		c := mirrored[n]
		born := s.githubBorn(n)
		d := &Desired{Change: n, Head: s.head(n, c.ChangeID), Title: c.Subject, Draft: c.WIP}
		ghParent := s.ghCommit(c.Parent)
		gh, onGitHub := s.GitHubBranches[d.Head]
		synced := s.githubFor(n)
		// One rule wherever the change started (design §5.2.1, §5.2.2);
		// only whose branch it is differs: the bridge's gerrit/<Change-Id>,
		// which it creates, or the author's, which it may only add to.
		switch ge, known := synced[gh]; {
		case onGitHub && known && ge == c.Revision:
			// Rule 1: GitHub already has this revision.
		case onGitHub && known && s.SameTree[n] == gh:
			// Rule 1: same tree and parent; record, don't push.
		case onGitHub && !known:
			// Someone pushed to the PR's branch: the importer turns that
			// into a patch set, or says on gerrit/sync why it cannot.
			// Never overwrite their work.
		case s.Withheld[n]:
			// Changes .github/: the PR keeps what it has.
		case s.Foreign[n]:
			// Not the author's, nor a maintainer's: the PR keeps what it has.
		case born && foreignRev[c.Parent]:
			// Rebased onto a patch set kept off its own author's branch:
			// not merged into this author's either (ninth audit). By
			// revision: parentOf skips fork heads.
		case !onGitHub && born:
			// The author's branch is gone (or not listed): nothing to add to.
		case !onGitHub && ghParent == c.Parent:
			// First export: Gerrit's commit itself.
			refs[d.Head], firstExports[d.Head] = c.Revision, n
		case !onGitHub:
			// First export onto a GitHub-born parent's GitHub commit.
			appends[d.Head] = Append{Change: n, PatchSet: c.PatchSet, Revision: c.Revision, Onto: ghParent,
				Lease: gh, KeepMessage: true}
		case s.NoPush[n]:
			// A fork that does not allow maintainer edits.
		default:
			// A new patch set goes on top of the PR's history, so GitHub
			// keeps every patch set: reviewers see what changed since they
			// last looked, comments stay on the commits they were written
			// against, and the author's `git pull` fast-forwards. A rebase
			// is a merge of the new parent.
			ap := Append{Change: n, PatchSet: c.PatchSet, Revision: c.Revision, Onto: gh, Lease: gh}
			if !s.HasParent[n] {
				ap.Merge = ghParent
			}
			appends[d.Head] = ap
		}
		var note string
		switch {
		case parentOf[n] != 0:
			d.Base = s.head(parentOf[n], mirrored[parentOf[n]].ChangeID)
		case s.OnBranch[c.Parent]:
			d.Base = s.Branch
		case s.NoStacks && prFor[n] != nil && s.heldBelow(c.Parent):
			// On an older patch set of a change a /submit climb rebased
			// alone: the climb rebases this one once it is through
			// (docs/no-stacks.md), and its diff stays its own meanwhile.
			d.Base = prFor[n].Base.Ref
		case s.NoStacks && born && prFor[n] != nil && prFor[n].Base.Ref == s.Branch && s.onMerged(c.Parent):
			// GitHub-born, on a patch set of a change since merged, and
			// moved onto the branch by its author: nobody rebases it but
			// them (their branch), who merge the branch in next, which the
			// importer waits for (mergedBelowMissing). Left where they put
			// it, not frozen back (docs/no-stacks.md).
			d.Base = s.Branch
		case s.GitHubOwned && !s.NoStacks && s.movedByGitHub(prFor[n], c.Parent):
			// On a patch set of a change merged on GitHub (squashed, say),
			// and its PR on that change's branch or moved by GitHub onto
			// the branch: GitHub does that, and in a stack rebases it onto
			// the merge itself, which is imported. A frozen base would undo
			// it, its base changes dismissing approvals and its old commit
			// conflicting with the squash.
			d.Base = s.Branch
		case s.GitHubOwned && !s.NoStacks && s.restackingOnto(prFor[n], c.Parent, mirrored):
			// On an older patch set of the change below, whose newer one
			// is GitHub's restack of its PR, imported, while this PR is
			// still in the stack on that change's branch: GitHub restacks
			// it next. A frozen base would take it out of the stack, so
			// GitHub never did (team1868 #209, frozen between the import
			// of #206's restack and its own, then merged into the frozen
			// base). Its base and stack wait, as for a push not yet
			// imported.
			d.Base = prFor[n].Base.Ref
			pendingPush[prFor[n].Number] = true
		default:
			// Outdated patch set of another change, an abandoned or
			// private parent: pin the exact parent so the diff matches
			// Gerrit's.
			d.Frozen = FrozenBranch(s.Branch, s.DefaultBranch, c.ChangeID)
			d.FrozenAt = ghParent
			d.Base = d.Frozen
			refs[d.Frozen] = ghParent
			note = frozenNote(s, born, c.Parent)
		}
		pr := prFor[n]
		if pr != nil {
			d.PR = pr.Number
		}
		if _, known := synced[gh]; s.GitHubOwned && onGitHub && !known && pr != nil && pr.State == "open" {
			pendingPush[pr.Number] = true
		}
		if pendingPush[d.PR] && pr.Base.Ref != d.Base {
			// A push to the PR not yet imported (GitHub's restack of the
			// layers above a merged one, which are imported one at a
			// time): its base stays as GitHub has it until it is, as the
			// push decides what it stands on (seen on the test instance:
			// frozen on the old patch set below, then moved back).
			delete(refs, d.Frozen)
			d.Frozen, d.FrozenAt, note = "", "", ""
			d.Base = pr.Base.Ref
			if _, ok := frozenFor(d.Base, s.Branch, s.DefaultBranch); ok {
				d.Frozen, d.FrozenAt = d.Base, s.GitHubBranches[d.Base]
				refs[d.Frozen] = d.FrozenAt // kept: deleting it would close the PR
			}
		}
		if s.Withheld[n] || s.Foreign[n] {
			// Nothing pushed for it, frozen bases included; the PR keeps
			// its base, so it points at nothing that was not pushed.
			delete(refs, d.Frozen)
			d.Frozen, d.FrozenAt = "", ""
			if pr != nil {
				d.Base = pr.Base.Ref
			}
		}
		var chain []chainEntry
		if path := pathOf[n]; len(path) > 0 {
			for _, m := range path {
				e := chainEntry{Change: m, PatchSet: mirrored[m].PatchSet, URL: mirrored[m].URL, Subject: mirrored[m].Subject, This: m == n}
				if prFor[m] != nil {
					e.PR = prFor[m].Number
				}
				chain = append(chain, e)
			}
		}
		block := linksBlock(s.Repo, c.URL, n, c.PatchSet, chain, note)
		if s.GitHubOwned && changeIDPattern.MatchString(c.ChangeID) {
			// Last, as the commit message's trailer: GitHub's squash and
			// merge commits take the PR's description (the repository's
			// default commit message setting), and with this Gerrit
			// closes the change when that commit reaches its branch
			// (design §3.1). The bridge's part, as the block is.
			block += "\n\nChange-Id: " + c.ChangeID
		}
		// The PR shows the commit message, wherever the change started:
		// edits made on GitHub reach Gerrit first (Code.mirrorPREdits), so
		// what is here is the newer of the two.
		body, hash := composeBody(c.Message, block)
		if pr != nil {
			if user, _ := splitBody(pr.Body); keepsAttachments(user, c.Message) {
				body = fitForGitHub(user, maxPRBody-len(block)-2) + "\n\n" + block
			}
		}
		d.Body, d.BodyHash = body, hash
		p.Desired[n] = d

		// Where GitHub owns the branches, a withheld patch set's text is
		// as withheld as its code: the PR's title and description are the
		// merge commit's message, and whoever uploaded it may not write
		// that on GitHub (twentieth review).
		textHeld := s.GitHubOwned && s.Withheld[n]
		if pr == nil && textHeld {
			continue
		}
		if pr == nil {
			p.Actions = append(p.Actions, Action{Kind: CreatePR, Change: n, New: &github.NewPull{
				Title: c.Subject, Head: d.Head, Base: d.Base, Body: body, Draft: c.WIP,
			}})
			continue
		}
		finalBase[pr.Number] = d.Base
		if pr.Merged && (s.GitHubOwned || c.Status == "NEW") {
			// Merged on GitHub (while its change is open here, where
			// Gerrit owns the branch): nothing reopens or edits a merged
			// PR (Code.mergedOnGitHub closes the change).
			continue
		}
		u := &github.PullUpdate{}
		changed := false
		if pr.State != "open" && !s.Hold[n] {
			u.State = ptr("open")
			changed = true
		}
		switch {
		case pr.Base.Ref == d.Base:
		case u.State != nil:
			// GitHub moves no closed PR's base, nor reopens one whose base
			// is gone: reopened first, on its base as it was (a frozen
			// one recreated where it was, if the bridge deleted it under
			// it: team1868 #239), and moved next pass.
			finalBase[pr.Number] = pr.Base.Ref
			reopening[pr.Number] = true
			if _, frozen := frozenFor(pr.Base.Ref, s.Branch, s.DefaultBranch); frozen && pr.Base.SHA != "" {
				if _, ok := s.GitHubBranches[pr.Base.Ref]; !ok {
					refs[pr.Base.Ref] = pr.Base.SHA
				}
			}
		default:
			u.Base = ptr(d.Base)
			changed = true
		}
		if strings.TrimSpace(pr.Title) != c.Subject && !s.Foreign[n] && !s.Hold[n] && !textHeld {
			u.Title = ptr(c.Subject)
			changed = true
		}
		if pr.Body != body && !s.Foreign[n] && !s.Hold[n] && !textHeld {
			u.Body = ptr(body)
			changed = true
		}
		if changed {
			p.Actions = append(p.Actions, Action{Kind: UpdatePR, Change: n, PR: pr.Number, Update: u})
		}
		if pr.Draft != c.WIP && pr.State == "open" && !s.Hold[n] {
			p.Actions = append(p.Actions, Action{Kind: SetDraft, Change: n, PR: pr.Number, NodeID: pr.NodeID, Draft: c.WIP})
		}
	}

	// Close PRs of changes that are no longer mirrored.
	for _, n := range sortedKeys(s.Changes) {
		c := s.Changes[n]
		if mirrored[n] != nil {
			continue
		}
		pr := prFor[n]
		if pr == nil {
			continue
		}
		finalBase[pr.Number] = pr.Base.Ref
		if pr.State != "open" || pr.Merged {
			continue
		}
		// A PR's head is not the merged commit when Gerrit's history
		// differs from GitHub's: a Gerrit-born PR's head is the history of
		// its patch sets, a GitHub-born one's the commits Gerrit squashed,
		// and a submit may rebase. Swap the merged commit in (same files),
		// unless it is a fork that does not allow maintainer edits, or the
		// head is a push Gerrit never had (it merged first): never
		// overwrite that, as PrepareSubmit doesn't (ninth audit).
		_, knownHead := s.githubFor(n)[pr.Head.SHA]
		swap := c.Status == "MERGED" && pr.Head.SHA != c.Revision && !s.NoPush[n] && knownHead
		if !s.GitHubOwned && c.Status == "MERGED" && (pr.Head.SHA == c.Revision || swap) && !s.OnGitHubBranch[c.Revision] {
			// The PR's head is (now) exactly the merged commit, and
			// replication has not brought it to GitHub yet. GitHub marks a
			// PR merged when its commits land on its *base* branch, so
			// point the PR at the target branch now (leaving its stack);
			// when they land, GitHub shows it merged. (Measured
			// 2026-10-11: a PR still based on the layer below stays open,
			// and once the commits are in, it can no longer be retargeted.)
			if swap && s.githubBorn(n) {
				// The author's branch, which may be in a fork.
				appends[s.head(n, c.ChangeID)] = Append{Change: n, PatchSet: c.PatchSet, Revision: c.Revision,
					Lease: pr.Head.SHA, Force: true}
			} else if swap {
				refs[s.head(n, c.ChangeID)] = c.Revision
			}
			if pr.Base.Ref != s.Branch {
				p.Actions = append(p.Actions, Action{Kind: UpdatePR, Change: n, PR: pr.Number,
					Update: &github.PullUpdate{Base: ptr(s.Branch)}})
				finalBase[pr.Number] = s.Branch
			}
			continue
		}
		var msg string
		switch {
		case c.Status == "MERGED" && s.GitHubOwned:
			// Not this PR's merge (that closed it already): a commit with
			// its Change-Id came to GitHub's branch some other way.
			msg = fmt.Sprintf("[Change %d](%s) merged: GitHub's %s has a commit with its Change-Id. Closing this PR.", n, c.URL, s.Branch)
		case c.Status == "MERGED" && !knownHead && pr.Head.SHA != c.Revision:
			msg = fmt.Sprintf("Merged in Gerrit as [change %d](%s), without this PR's last push (%s), which came after: "+
				"it is left on the branch, and a new PR can bring it in.", n, c.URL, short(pr.Head.SHA))
		case c.Status == "MERGED":
			msg = fmt.Sprintf("Merged in Gerrit as [change %d](%s).", n, c.URL)
		case c.Status == "ABANDONED":
			msg = fmt.Sprintf("Abandoned in Gerrit: [change %d](%s). Restoring it there reopens this PR.", n, c.URL)
		default:
			msg = fmt.Sprintf("[Change %d](%s) is no longer mirrored (made private). Closing this PR.", n, c.URL)
		}
		if st := s.State[n]; st != nil && st.State.ClosedNoticePosted {
			msg = ""
		}
		if s.Hold[n] {
			continue // reopened on GitHub again: the next reconcile restores or closes it
		}
		p.Actions = append(p.Actions, Action{Kind: ClosePR, Change: n, PR: pr.Number, Comment: msg})
	}

	// A first export onto a patch set this push appends goes onto the
	// commit made for that one (appendCommits), not on its Gerrit commit,
	// which is not on GitHub: else its branch does not descend from the
	// one below's, which GitHub then diffs it from an older merge base
	// of (team1868 #203). Up a chain of them, each in turn.
	for moved := true; moved; {
		moved = false
		appended := map[string]bool{}
		for _, a := range appends {
			appended[a.Revision] = true
		}
		for _, name := range sortedStringKeys(firstExports) {
			n := firstExports[name]
			c := mirrored[n]
			if refs[name] != c.Revision || !appended[c.Parent] {
				continue
			}
			delete(refs, name)
			delete(firstExports, name)
			appends[name] = Append{Change: n, PatchSet: c.PatchSet, Revision: c.Revision, Onto: c.Parent,
				Lease: s.GitHubBranches[name], KeepMessage: true}
			moved = true
		}
	}

	// Branch pushes, leased on what we observed.
	push := Action{Kind: PushBranches, Refs: map[string]string{}, Leases: map[string]string{}, Appends: appends}
	for name, sha := range refs {
		if s.GitHubBranches[name] != sha {
			push.Refs[name] = sha
			push.Leases[name] = s.GitHubBranches[name]
		}
	}
	for name, a := range appends {
		push.Leases[name] = a.Lease
	}
	if len(push.Refs) > 0 || len(appends) > 0 {
		p.Actions = append(p.Actions, push)
	}
	parked := p.parkBeforePush(s, push)

	// Stacks. Each path of 2+ changes is a desired stack; a PR that does
	// not exist yet is 0 and holds back stack edits that need it.
	var paths [][]int
	for _, path := range p.Paths {
		// GitHub keeps a fork's PR out of stacks (fourth audit: asked, it
		// refused, every time). Nothing stacks on a fork's branch, so one
		// can only be on top.
		if len(path) > 0 && isForkHead(s.head(path[len(path)-1], mirrored[path[len(path)-1]].ChangeID)) {
			path = path[:len(path)-1]
		}
		// Where GitHub owns the branch, nor a path on a frozen base (only
		// its bottom can be): a stack's bottom is the PR GitHub offers to
		// merge, and merged it lands on its base, not the branch: the
		// frozen base (team1868 #209, in a stack the bridge made at
		// 00:22:16), or without it, the branch of the frozen change.
		// Where Gerrit owns it, nothing merges on GitHub (design §5.4).
		if s.GitHubOwned && len(path) > 0 && p.Desired[path[0]] != nil && p.Desired[path[0]].Frozen != "" {
			continue
		}
		if len(path) < 2 {
			continue
		}
		prs := make([]int, len(path))
		for i, n := range path {
			if prFor[n] != nil {
				prs[i] = prFor[n].Number
			}
		}
		paths = append(paths, prs)
	}
	if s.NoStacks {
		paths = nil
	}
	changeOfPR := map[int]int{}
	for n, pr := range prFor {
		changeOfPR[pr.Number] = n
	}
	// GitHub refuses to change the base of a stacked PR, so a stack whose
	// members get a new base must be dissolved and rebuilt.
	retarget := map[int]bool{}
	for _, a := range p.Actions {
		if a.Kind == UpdatePR && a.Update.Base != nil {
			retarget[a.PR] = true
		}
	}
	claimed := map[int]bool{} // index into paths
	inKept := map[int]bool{}
	for _, st := range s.Stacks {
		nums := st.Numbers()
		if s.GitHubOwned {
			// GitHub keeps a merged bottom in the stack it lists: the
			// stack is the layers above it (seen on the test instance:
			// dissolved and made again after every merge of a bottom).
			for len(nums) > 0 && st.PullRequests[len(st.PullRequests)-len(nums)].MergedAt != nil {
				nums = nums[1:]
			}
		}
		if s.NoStacks {
			// The bridge's own (every PR a Gerrit-born change's) is
			// dissolved; one with someone's GitHub-born PR is theirs.
			ours := len(nums) > 0 && !slices.ContainsFunc(nums, func(pr int) bool {
				n, ok := changeOfPR[pr]
				return !ok || s.githubBorn(n)
			})
			if ours {
				early := slices.ContainsFunc(nums, func(n int) bool { return parked[n] })
				p.Actions = append(p.Actions, Action{Kind: Unstack, Stack: st.Number, Early: early})
			}
			continue
		}
		i := slices.IndexFunc(paths, func(w []int) bool {
			return len(w) >= len(nums) && slices.Equal(w[:len(nums)], nums)
		})
		if slices.ContainsFunc(nums, func(n int) bool { return pendingPush[n] }) && !slices.ContainsFunc(nums, func(n int) bool { return retarget[n] }) {
			// GitHub's restack, imported one layer at a time: until all
			// are, the chain in Gerrit is broken where one waits, and the
			// stack is left as GitHub has it (seen on the test instance:
			// dissolved and made again, and making it again fails for a PR
			// with auto-merge on, which GitHub then no longer restacks).
			for _, n := range nums {
				inKept[n] = true
			}
			continue
		}
		if i < 0 || claimed[i] || slices.ContainsFunc(nums, func(n int) bool { return retarget[n] }) {
			// Before the push if a PR in it is parked then: GitHub
			// refuses to change a stacked PR's base.
			early := slices.ContainsFunc(nums, func(n int) bool { return parked[n] })
			p.Actions = append(p.Actions, Action{Kind: Unstack, Stack: st.Number, Early: early})
			continue
		}
		claimed[i] = true
		for _, n := range nums {
			inKept[n] = true
		}
		// Growing on top keeps the stack (and its number). Wait until all
		// the new PRs exist.
		if rest := paths[i][len(nums):]; len(rest) > 0 && !slices.Contains(rest, 0) && !slices.ContainsFunc(rest, func(n int) bool { return reopening[n] }) {
			p.Actions = append(p.Actions, Action{Kind: AddToStack, Stack: st.Number, PRs: rest})
		}
	}
	for i, prs := range paths {
		if claimed[i] || slices.Contains(prs, 0) || slices.ContainsFunc(prs, func(n int) bool { return inKept[n] || pendingPush[n] || reopening[n] }) {
			continue
		}
		p.Actions = append(p.Actions, Action{Kind: CreateStack, PRs: prs})
	}

	// Frozen bases nothing needs any more, and the bridge's branches of
	// merged changes (design §6.7). Abandoned changes keep theirs, so a
	// restore can reopen the PR.
	merged := map[string]bool{}
	for n, c := range s.Changes {
		if c.Status == "MERGED" && !s.githubBorn(n) {
			merged[HeadBranch(s.Branch, s.DefaultBranch, c.ChangeID)] = true
		}
	}
	for _, st := range s.State { // merged earlier, branch maybe left over
		if st.State.Lifecycle == "MERGED" && st.State.Origin == "gerrit" && st.State.HeadBranch != "" {
			merged[st.State.HeadBranch] = true
		}
	}
	closing := map[int]bool{}
	for _, a := range p.Actions {
		if a.Kind == ClosePR {
			closing[a.PR] = true
		}
	}
	del := Action{Kind: DeleteBranches, Refs: map[string]string{}, Leases: map[string]string{}}
	openHead := map[string]bool{} // deleting an open PR's head closes it unmerged
	for _, pr := range s.PRs {
		if pr.State == "open" && !closing[pr.Number] {
			openHead[pr.HeadKey(s.Repo)] = true
		}
	}
	for name, sha := range s.GitHubBranches {
		if openHead[name] {
			continue
		}
		if _, ok := frozenFor(name, s.Branch, s.DefaultBranch); (!ok && !merged[name]) || refs[name] != "" {
			continue
		}
		used := false
		for _, pr := range s.PRs {
			base, ok := finalBase[pr.Number]
			if !ok {
				base = pr.Base.Ref
			}
			used = used || (pr.State == "open" && !closing[pr.Number] && base == name)
		}
		if !used {
			del.Refs[name] = ""
			del.Leases[name] = sha
		}
	}
	if len(del.Refs) > 0 {
		p.Actions = append(p.Actions, del)
	}

	// A new PR changes the relation chain in its neighbours' bodies; hold
	// back body-only edits until the next pass, when its number is known,
	// rather than editing every body twice.
	if slices.ContainsFunc(p.Actions, func(a Action) bool { return a.Kind == CreatePR }) {
		p.Actions = slices.DeleteFunc(p.Actions, func(a Action) bool {
			u := a.Update
			return a.Kind == UpdatePR && u.Body != nil && u.Base == nil && u.Title == nil && u.State == nil
		})
	}

	slices.SortStableFunc(p.Actions, func(a, b Action) int {
		if a.Early != b.Early {
			return map[bool]int{true: -1, false: 1}[a.Early]
		}
		return int(a.Kind) - int(b.Kind)
	})
	return p
}

// below reports whether change n is now below the change whose branch is
// branch, in the chain the plan makes: that branch, pushed, holds n's head.
func (p *Plan) below(n int, branch string) bool {
	d := p.Desired[n]
	if d == nil {
		return false
	}
	owner := map[string]int{}
	for m, dm := range p.Desired {
		owner[dm.Head] = m
	}
	seen := map[int]bool{}
	for m, ok := owner[branch]; ok && !seen[m]; m, ok = owner[p.Desired[m].Base] {
		if m == n {
			return true
		}
		seen[m] = true
	}
	return false
}

// parkBeforePush moves each PR whose base changes off a branch push moves,
// and which is now below that branch's change, onto the target branch
// first: in a reordered chain, the branch below a
// PR comes to hold its head, and GitHub then shows it merged there, for
// good (team1868 #238: the bridge pushed change 38's branch, now above
// change 62, while #238 was still based on it). The target branch holds
// no open change's head. The PR's own base change, after the push, then
// puts it where it goes; one going to the target branch just goes first.
// It reports the PRs parked.
func (p *Plan) parkBeforePush(s *Snapshot, push Action) map[int]bool {
	parked := map[int]bool{}
	var parks []Action
	for i := range p.Actions {
		a := &p.Actions[i]
		pr := s.PRs[a.PR]
		if a.Kind != UpdatePR || a.Update.Base == nil || pr == nil || pr.Base.Ref == s.Branch || pr.Base.Ref == *a.Update.Base {
			continue
		}
		_, moved := push.Refs[pr.Base.Ref]
		if _, appended := push.Appends[pr.Base.Ref]; !moved && !appended || !p.below(a.Change, pr.Base.Ref) {
			continue
		}
		parked[a.PR] = true
		if *a.Update.Base == s.Branch {
			a.Early, a.Holds = true, pr.Base.Ref
			continue
		}
		parks = append(parks, Action{Kind: UpdatePR, Change: a.Change, PR: a.PR, Update: &github.PullUpdate{Base: ptr(s.Branch)},
			Early: true, Holds: pr.Base.Ref})
	}
	p.Actions = append(p.Actions, parks...)
	return parked
}

// linearPaths splits the forest of changes (edges child -> parent) into
// linear paths, bottom first: from each root, the longest path down is one
// path (ties go to the lower change number), and every subtree hanging off
// it is split the same way.
func linearPaths(nodes map[int]*GerritChange, parentOf map[int]int) [][]int {
	children := map[int][]int{}
	for c, p := range parentOf {
		children[p] = append(children[p], c)
	}
	for _, cs := range children {
		sort.Ints(cs)
	}
	depth := map[int]int{}
	var height func(n int) int
	height = func(n int) int {
		if d, ok := depth[n]; ok {
			return d
		}
		depth[n] = 1 // guards against cycles, which Gerrit cannot have
		h := 1
		for _, c := range children[n] {
			h = max(h, 1+height(c))
		}
		depth[n] = h
		return h
	}
	var paths [][]int
	var walk func(root int)
	walk = func(root int) {
		path := []int{root}
		for n := root; ; {
			best := 0
			for _, c := range children[n] {
				if best == 0 || height(c) > height(best) {
					best = c
				}
			}
			for _, c := range children[n] {
				if c != best {
					walk(c)
				}
			}
			if best == 0 {
				break
			}
			path = append(path, best)
			n = best
		}
		paths = append(paths, path)
	}
	for _, n := range sortedKeys(nodes) {
		if _, ok := parentOf[n]; !ok {
			walk(n)
		}
	}
	sort.Slice(paths, func(i, j int) bool { return paths[i][0] < paths[j][0] })
	return paths
}

func ptr[T any](v T) *T { return &v }

func sortedKeys[V any](m map[int]V) []int {
	ks := make([]int, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Ints(ks)
	return ks
}

// bridgeTrailers are the trailers the bridge adds to imported commits.
// Signed-off-by is a trailer too: the importer carries sign-offs from the
// commits, so they are not part of the PR text.
// prFooter is the PR a commit message's GitHub-PR trailer names, as the
// importer writes it: one line of the last paragraph. "" if none.
func prFooter(message string) string {
	msg := strings.TrimSpace(strings.ReplaceAll(message, "\r\n", "\n"))
	if i := strings.LastIndex(msg, "\n\n"); i >= 0 {
		msg = msg[i+2:]
	}
	url := ""
	for _, l := range strings.Split(msg, "\n") {
		if v, ok := strings.CutPrefix(l, "GitHub-PR: "); ok {
			if url != "" {
				return ""
			}
			url = strings.TrimSpace(v)
		}
	}
	return url
}

// importedFrom is the number of the PR of repo's whose GitHub-PR trailer
// a commit message has, if any.
func importedFrom(message, repo string) (int, bool) {
	sm := regexp.MustCompile(`^https://github\.com/` + regexp.QuoteMeta(repo) + `/pull/(\d+)$`).FindStringSubmatch(prFooter(message))
	if sm == nil {
		return 0, false
	}
	n, err := strconv.Atoi(sm[1])
	return n, err == nil
}

var bridgeTrailers = regexp.MustCompile(`(?m)^(Change-Id|GitHub-PR|Signed-off-by): .*$`)

// prTextFromMessage is the PR title and body a commit message stands for:
// the subject, and the rest without the bridge's trailers.
func prTextFromMessage(msg string) (title, body string) {
	msg = strings.ReplaceAll(msg, "\r\n", "\n")
	title, body, _ = strings.Cut(strings.TrimSpace(msg), "\n")
	body = strings.TrimSpace(bridgeTrailers.ReplaceAllString(body, ""))
	return strings.TrimSpace(title), body
}
