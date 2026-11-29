package reconcile

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/AustinSchuh/github-gerrit-bridge/internal/anchor"
	"github.com/AustinSchuh/github-gerrit-bridge/internal/gerrit"
	"github.com/AustinSchuh/github-gerrit-bridge/internal/github"
	"github.com/AustinSchuh/github-gerrit-bridge/internal/state"
	"github.com/AustinSchuh/github-gerrit-bridge/internal/trace"
)

// GerritAPI is what comment sync needs from Gerrit.
type GerritAPI interface {
	ListComments(ctx context.Context, change int) ([]gerrit.CommentInfo, error)
	SetReview(ctx context.Context, change int, revision string, in gerrit.ReviewInput) error
	DeleteVote(ctx context.Context, change int, account, label string) error
	GetChange(ctx context.Context, change int, opts ...string) (*gerrit.ChangeInfo, error)
	FileContent(ctx context.Context, change int, revision, path string) ([]byte, error)
	AddToAttentionSet(ctx context.Context, change int, user, reason string) error
	RemoveFromAttentionSet(ctx context.Context, change, account int, reason string) error
	CommentURL(project string, change int, id string) string
	ChangeURL(project string, number int) string
}

// GitHubAPI is what comment sync needs from GitHub.
type GitHubAPI interface {
	ListReviewComments(ctx context.Context, n int) ([]github.ReviewComment, error)
	ListReviews(ctx context.Context, n int) ([]github.Review, error)
	ListIssueComments(ctx context.Context, n int) ([]github.IssueComment, error)
	ReviewThreads(ctx context.Context, n int) ([]github.ReviewThread, error)
	Edits(ctx context.Context, n int) (map[int64]string, error)
	ReviewEdits(ctx context.Context, n int) (map[int64]string, error)
	CreateReview(ctx context.Context, n int, r github.NewReview) (*github.Review, error)
	ListReviewCommentsOf(ctx context.Context, n int, review int64) ([]github.ReviewComment, error)
	CreateReviewComment(ctx context.Context, n int, rc github.NewReviewComment) (*github.ReviewComment, error)
	ReplyToReviewComment(ctx context.Context, n int, id int64, body string) (*github.ReviewComment, error)
	CreateIssueComment(ctx context.Context, n int, body string) (*github.IssueComment, error)
	SetThreadResolved(ctx context.Context, threadID string, resolved bool) error
	UpdateReviewComment(ctx context.Context, id int64, body string) error
	UpdateIssueComment(ctx context.Context, id int64, body string) error
	UpdateReview(ctx context.Context, pr int, id int64, body string) error
	DismissReview(ctx context.Context, n int, id int64, message string) error
	Dismissals(ctx context.Context, n int) (map[int64]github.Dismissal, error)
	FileAt(ctx context.Context, ref, path string) ([]byte, error)
	IsAncestor(ctx context.Context, a, b string) (bool, error)
	GetPull(ctx context.Context, n int) (*github.PullRequest, error)
	RequestReviewers(ctx context.Context, n int, logins []string) error
	RemoveRequestedReviewers(ctx context.Context, n int, logins []string) error
	Pushes(ctx context.Context, repo, ref string) ([]github.Push, error)
}

// UserGitHub is what posting as a linked user needs from GitHub: a
// client with their own token (design §7.2).
type UserGitHub interface {
	CreateReview(ctx context.Context, n int, r github.NewReview) (*github.Review, error)
	CreateReviewComment(ctx context.Context, n int, rc github.NewReviewComment) (*github.ReviewComment, error)
	ReplyToReviewComment(ctx context.Context, n int, id int64, body string) (*github.ReviewComment, error)
	CreateIssueComment(ctx context.Context, n int, body string) (*github.IssueComment, error)
	SetThreadResolved(ctx context.Context, threadID string, resolved bool) error
}

// Authors gives the GitHub accounts Gerrit users linked at /github/link
// (design §7.2), to post their content on GitHub as them.
type Authors interface {
	// Linked is the GitHub account Gerrit account posts as, if linked.
	// err: the mapping that decides it is unknown for now.
	Linked(ctx context.Context, account int) (github.User, bool, error)
	// Client returns a client posting as it (ok false: as the bridge);
	// err is a failure to renew its token that may pass.
	Client(ctx context.Context, account int) (api UserGitHub, gh github.User, ok bool, err error)
}

// Comments mirrors review comments, replies and thread resolution between
// a Gerrit change and its PR (design §6.1-6.3).
//
// Identity: on GitHub the bridge posts as its own account, naming the
// real author at the top of each comment (design §7, v1), or as the
// author's own GitHub account if they linked it (Authors, §7.2). Every mirrored
// comment is recognisable without state: GitHub bodies carry a hidden
// <!-- bridge:gerrit/<change>/<id> --> marker, and Gerrit comments are
// authored by the bridge account and link the GitHub original. So the
// bridge never mirrors its own posts back, and can rebuild the mapping if
// refs/bridge is lost or a crash interrupts a sync.
type Comments struct {
	// Now is the clock (time.Now if nil).
	Now func() time.Time
	// GitHubOwned is Code's: GitHub owns the branches (design §3.1), and
	// its required reviews are the review gate.
	GitHubOwned bool
	Project     string
	Gerrit      GerritAPI
	GitHub      GitHubAPI
	Store       *state.Store
	// BridgeAccount is the bridge's Gerrit account id.
	BridgeAccount int
	// BridgeLogin is the bridge's GitHub login: only its comments' markers
	// are trusted (anyone can write <!-- bridge:... --> in a comment).
	BridgeLogin string
	// Users maps GitHub logins to Gerrit accounts. With GerritAs, content
	// from mapped GitHub users is posted in Gerrit as them (Run-As), so
	// Gerrit and its CI see the real author; otherwise as the bridge.
	Users    Identity
	GerritAs func(user string) GerritAPI
	// Reviewers, if set, carries reviewers over (syncReviewers), finding
	// Gerrit reviewers' GitHub accounts. Only what Trusted people do in
	// Gerrit is carried to GitHub (known false: the group could not be
	// read, and it waits for the next sync); PRs created before Since are
	// taken as they are the first time.
	Reviewers GitHubAccounts
	Trusted   func(ctx context.Context, account int) (trusted, known bool)
	Since     time.Time
	// CIAccount is CI's Gerrit username: what it does is never a
	// person's, trusted or not (its vote on an import hands the turn to
	// whoever pushed it, unless it is a service user).
	CIAccount string
	// Authors, if set, posts the Gerrit content of users who linked their
	// GitHub account as them, without the attribution header; the rest,
	// and theirs when GitHub refuses their token, as the bridge.
	Authors Authors
	// PostBudget, if set, bounds the Gerrit comments and messages of each
	// author the bridge posts on GitHub; the rest wait for a later sync.
	PostBudget *Budget
	// CIMessage matches CI messages, which are mirrored as statuses
	// (Checks), not as comments.
	CIMessage *regexp.Regexp
	DryRun    bool
	Logger    *slog.Logger

	mu sync.Mutex
	// firstSeen is when each review body was first seen (bodyTooFresh).
	firstSeen map[string]time.Time
}

// Comment kinds in comments.json.
const (
	kindReviewComment = "review_comment"
	kindIssueComment  = "issue_comment"
	kindReviewBody    = "review_body"
	// kindRefused maps a Gerrit comment GitHub would not take: no GitHub
	// comment has it, and it is not retried.
	kindRefused = "refused"
)

// Tags on what the bridge posts in Gerrit. Bridge notices are
// autogenerated; content mirrored from a GitHub user (often posted as that
// user) is not, so Gerrit shows it like any reply. Either tag marks a post
// as the bridge's, which is how it is never mirrored back, whoever the
// author is.
const (
	commentTag = "autogenerated:github-bridge"
	mirrorTag  = "github-bridge:mirror"
	// withdrawTag tags cannotWithdraw's notice: nothing mirrored has it.
	withdrawTag = commentTag + ":withdraw"
	// conflictTag is restoreGerrit's note.
	conflictTag = commentTag + ":conflict"
)

// isBridgeTag reports whether a Gerrit tag marks a bridge post.
func isBridgeTag(tag string) bool {
	return strings.HasPrefix(tag, commentTag) || strings.HasPrefix(tag, mirrorTag)
}

var (
	// The bridge's mirrors end with it; one anywhere else is not the
	// bridge's.
	gerritMarker = regexp.MustCompile(`<!-- bridge:gerrit/(\d+)/([^ ]+) -->\s*\z`)
	// The GitHub link in the attribution of a comment the bridge posted
	// under its own account identifies the original. (Only the header's:
	// the text after it is the GitHub user's, and may link anything.)
	githubRef = regexp.MustCompile(`^\*\*@[^*]+\*\* \(\[GitHub\]\([^)\s]*#(discussion_r|issuecomment-|pullrequestreview-)(\d+)\)\):`)
)

func githubKind(frag string) string {
	switch frag {
	case "discussion_r":
		return kindReviewComment
	case "issuecomment-":
		return kindIssueComment
	}
	return kindReviewBody
}

// snapshot is one change's comments on both sides.
type commentSnapshot struct {
	messages []gerrit.ChangeMessage
	// status is the change's (NEW, MERGED, ABANDONED), and reviewers its
	// reviewers by state (REVIEWER, CC). For the reviewer sync: its
	// attention set, who left it, its reviewer updates and revisions, and
	// its messages and the PR's reviews as read (settle leaves no others).
	status                      string
	reviewers                   map[string][]gerrit.AccountInfo
	attention, removedAttention []gerrit.AttentionSetInfo
	reviewerUpdates             []gerrit.ReviewerUpdate
	revInfos                    map[string]gerrit.RevisionInfo
	allMessages                 []gerrit.ChangeMessage
	allReviews                  []github.Review
	// psGitHub is the GitHub commit for each patch set, where it differs
	// from Gerrit's (GitHub-born and re-parented revisions).
	psGitHub map[int]string
	// revisions are the change's recorded revisions, oldest first.
	revisions []state.Revision
	gerrit    []gerrit.CommentInfo
	byID      map[string]*gerrit.CommentInfo
	rcs       []github.ReviewComment
	// edits maps edited GitHub comments to their last editor, and
	// reviewEdits edited review bodies.
	edits, reviewEdits map[int64]string
	rcByID             map[int64]*github.ReviewComment
	ics                []github.IssueComment
	reviews            []github.Review
	threads            []github.ReviewThread
	psToSHA            map[int]string
	shaToPS            map[string]int
	// parents counts each patch set's commit's parents.
	parents  map[int]int
	current  int
	revision string
	// labels are the current patch set's votes.
	labels map[string]gerrit.LabelInfo
	// owner is the change's owner, and revs its patch sets (who
	// uploaded each, and its kind).
	owner gerrit.AccountInfo
	revs  map[int]gerrit.RevisionInfo
	// wait is how long what was left out for now waits (tooFresh).
	wait time.Duration
	// heads are the commits the PR's branch was seen at (state.Head), up
	// to at, when it was read last, after everything listed here.
	heads []state.Head
	at    time.Time
	// pull is the PR, read after everything above.
	pull *github.PullRequest
	// rcReview is each review comment's review, as read: not settled
	// (eleventh review: a linked user's, new since the first pass, was
	// dropped from rcByID, and its review taken for their answer).
	rcReview map[int64]int64
	// mirrored are the GitHub reviews the bridge posted for Gerrit
	// replies: not anyone answering on GitHub (tenth review).
	mirrored map[int64]bool
	// posters are how each Gerrit account's content is posted this sync.
	posters map[int]*poster
}

// poster posts one Gerrit account's content on GitHub: as their linked
// GitHub account, or (api nil) as the bridge.
type poster struct {
	api UserGitHub
	as  github.User
}

// posterFor is how Gerrit account's content is posted this sync.
func (c *Comments) posterFor(ctx context.Context, s *commentSnapshot, account int) (*poster, error) {
	if p := s.posters[account]; p != nil {
		return p, nil
	}
	p := &poster{}
	if c.Authors != nil && account != 0 && account != c.BridgeAccount {
		api, gh, ok, err := c.Authors.Client(ctx, account)
		if err != nil {
			return nil, err
		}
		if ok && !c.mine(gh.Login) {
			p.api, p.as = api, gh
		}
	}
	if s.posters == nil {
		s.posters = map[int]*poster{}
	}
	s.posters[account] = p
	return p, nil
}

// post makes one post with f as p, or as the bridge if p has no link or
// GitHub refuses its token (the App not installed, revoked, a repository
// the user cannot see), which leaves p as the bridge for the rest of the
// sync. It returns the GitHub account it posted as, 0 for the bridge; f
// gets it too, to write the body for.
func (c *Comments) post(n int, p *poster, f func(api UserGitHub, as int64) error) (int64, error) {
	if p != nil && p.api != nil {
		err := f(p.api, p.as.ID)
		var ae *github.APIError
		if !errors.As(err, &ae) || (ae.Status != http.StatusUnauthorized && ae.Status != http.StatusForbidden && ae.Status != http.StatusNotFound) {
			return p.as.ID, err
		}
		c.Logger.Warn("GitHub refused a linked user's token; posting as the bridge", "change", n, "github_login", p.as.Login, "err", err)
		p.api = nil
	}
	return 0, f(c.GitHub, 0)
}

// seen is the patch set whose commit GitHub had from minSeen before t
// until now, so the one someone commenting then could have seen; 0 if
// none. A comment that names no commit (an issue comment, a review of a
// commit Gerrit never had) goes on it, not on whatever is current when
// the bridge gets to it: a trusted reviewer's "retest" must not start CI
// on a patch set uploaded after it, or pushed moments before it (fourth
// audit), which they could not have read; nor on the newest patch set if
// the branch went back to an older one's commit, or on to one the bridge
// does not import (seventh audit). Until now: a head is seen once it is
// there, so one first seen after t may have been there at t.
func (s *commentSnapshot) seen(t time.Time) int {
	sha := headThroughout(s.heads, t.Add(-minSeen), s.at)
	if _, ok := s.psToSHA[s.shaToPS[sha]]; sha == "" || !ok {
		return 0
	}
	return s.shaToPS[sha]
}

// shown reports whether commit had been the PR's head for minSeen at t,
// and still was: a review then, which names it, is of it.
func (s *commentSnapshot) shown(commit string, t time.Time) bool {
	return commit != "" && headThroughout(s.heads, t.Add(-minSeen), t) == commit
}

// minSeen is how long a patch set must have been on GitHub before a
// comment counts as being about it (seen); it also covers the clocks of
// the bridge, which records when, and GitHub, which dates comments.
const minSeen = time.Minute

// ghSHA is the GitHub commit standing for patch set ps.
func (s *commentSnapshot) ghSHA(ps int) string {
	if sha, ok := s.psGitHub[ps]; ok {
		return sha
	}
	return s.psToSHA[ps]
}

// onGitHub is the GitHub commit of patch set ps, or, if ps never reached
// GitHub (Gerrit is ahead of a fork's branch), of the latest one before
// it that did: GitHub takes reviews only of the PR's commits.
func (s *commentSnapshot) onGitHub(ps int) string {
	_, sha := s.latestOnGitHub(ps)
	return sha
}

// latestOnGitHub is the latest patch set up to ps that GitHub has, and
// its GitHub commit; 0 and "" if none.
func (s *commentSnapshot) latestOnGitHub(ps int) (int, string) {
	n, sha := 0, ""
	for _, r := range s.revisions {
		if r.PatchSet <= ps && r.GitHubSHA != "" {
			n, sha = r.PatchSet, r.GitHubSHA
		}
	}
	return n, sha
}

type commentMap struct {
	byGerrit map[string]*state.Comment
	byGitHub map[string]*state.Comment // kind/id
}

// reviewsFromGerrit are the GitHub reviews the bridge posted for Gerrit
// replies, by id.
func (m *commentMap) reviewsFromGerrit(s *commentSnapshot) map[int64]bool {
	out := map[int64]bool{}
	for _, mc := range m.byGitHub {
		if mc.Origin != "gerrit" && !strings.HasPrefix(mc.GerritID, "reapproved:") {
			continue // an approval the bridge gave again is its post too
		}
		switch mc.Kind {
		case kindReviewBody:
			out[mc.GitHubID] = true
		case kindReviewComment:
			// A Gerrit comment, posted in a review of its own (tenth
			// review).
			if rid := s.rcReview[mc.GitHubID]; rid != 0 {
				out[rid] = true
			}
		}
	}
	return out
}

func ghKey(kind string, id int64) string { return kind + "/" + strconv.FormatInt(id, 10) }

func newCommentMap(cs []state.Comment) *commentMap {
	m := &commentMap{byGerrit: map[string]*state.Comment{}, byGitHub: map[string]*state.Comment{}}
	for i := range cs {
		m.add(cs[i])
	}
	return m
}

func (m *commentMap) add(c state.Comment) {
	if m.byGerrit[c.GerritID] != nil {
		return
	}
	p := &c
	m.byGerrit[c.GerritID] = p
	m.byGitHub[ghKey(c.Kind, c.GitHubID)] = p
}

func (m *commentMap) list() []state.Comment {
	out := make([]state.Comment, 0, len(m.byGerrit))
	for _, c := range m.byGerrit {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GerritID < out[j].GerritID })
	return out
}

// Sync mirrors change n's comments. It does nothing for unlinked changes.
//
// It repeats until a pass posts nothing: a reply can only be mirrored once
// its thread's root has been, and ids of posted comments are learned by
// reading them back.
func (c *Comments) Sync(ctx context.Context, n int) error {
	_, err := c.sync(ctx, n)
	return err
}

// prRead is what a comment sync's first read of the PR saw, in the order
// it read it: the issue comments, who edited them, then the PR (and so
// its heads). Commands run on it rather than reading it all again.
type prRead struct {
	ics   []github.IssueComment
	edits map[int64]string
	pull  *github.PullRequest
	heads []state.Head
	at    time.Time
}

// sync is Sync, returning its first read of the PR (nil if none).
func (c *Comments) sync(ctx context.Context, n int) (*prRead, error) {
	var read *prRead
	err := c.syncInto(ctx, n, &read)
	return read, err
}

func (c *Comments) syncInto(ctx context.Context, n int, read **prRead) (err error) {
	st, err := c.Store.Load(ctx, n)
	if err != nil {
		return err
	}
	pr := st.State.PR
	if pr == 0 {
		return nil
	}
	m := newCommentMap(st.Comments)
	reviewers := st.State.Reviewers
	threads := map[string]*state.Thread{}
	for i := range st.Threads {
		t := st.Threads[i]
		threads[t.GerritRoot] = &t
	}
	save := func() error {
		var ts []state.Thread
		for _, t := range threads {
			ts = append(ts, *t)
		}
		sort.Slice(ts, func(i, j int) bool { return ts[i].GerritRoot < ts[j].GerritRoot })
		return updateStateFn(ctx, c.Store, n, "Sync comments", func(s *state.Change) {
			s.Comments = m.list()
			s.Threads = ts
			s.State.Reviewers = reviewers
		})
	}
	var first, latest *commentSnapshot
	var wait time.Duration
	posters := map[int]*poster{}
	// Comments that fail (or do not settle) do not hold up reviewers: they
	// are carried from what was last read, and saved alone (fourth review:
	// a comment GitHub kept refusing left a GitHub request out of Gerrit).
	defer func() {
		if err == nil || latest == nil || c.DryRun || c.Reviewers == nil || ctx.Err() != nil {
			return
		}
		latest.mirrored = m.reviewsFromGerrit(latest)
		r := c.syncReviewers(ctx, n, pr, latest, reviewers)
		if serr := updateStateFn(ctx, c.Store, n, "Sync reviewers", func(s *state.Change) { s.State.Reviewers = r }); serr != nil {
			c.Logger.Warn("saving what the reviewer sync saw", "change", n, "err", serr)
		}
	}()
	for pass := 0; ; pass++ {
		if pass == 4 {
			return fmt.Errorf("comments on change %d did not settle", n)
		}
		end := trace.Region(ctx, fmt.Sprintf("read (pass %d)", pass+1))
		snap, err := c.observe(ctx, n, pr, st)
		end()
		if err != nil {
			return err
		}
		latest = snap
		if first == nil {
			first = snap
			*read = &prRead{ics: slices.Clone(snap.ics), edits: maps.Clone(snap.edits), pull: snap.pull,
				heads: slices.Clone(snap.heads), at: snap.at}
		} else {
			c.settle(snap, first)
		}
		snap.posters = posters
		if err := c.recover(ctx, n, snap, m); err != nil {
			return err
		}
		c.recoverThreads(snap, m, threads)
		p1, err := c.gerritToGitHub(ctx, n, pr, snap, m, threads)
		if err != nil {
			return err
		}
		p2, err := c.githubToGerrit(ctx, n, pr, snap, m, threads)
		if err != nil {
			return err
		}
		wait = max(wait, snap.wait)
		p3, err := c.mirrorEdits(ctx, n, pr, snap, m)
		if err != nil {
			return err
		}
		p2 = p2 || p3
		if c.DryRun {
			return nil
		}
		if p1 || p2 {
			continue
		}
		resolved, err := c.syncResolution(ctx, n, pr, snap, threads)
		if resolved {
			// Kept at once, even if a later one failed: a resolution
			// made as someone and not recorded would read next time as
			// their own on GitHub (tenth audit).
			if serr := save(); err == nil {
				err = serr
			}
		}
		if err != nil {
			return err
		}
		if err := c.dismissStale(ctx, n, pr, snap, m); err != nil {
			return err
		}
		if err := c.carryApprovals(ctx, n, pr, snap, m); err != nil {
			return err
		}
		snap.mirrored = m.reviewsFromGerrit(snap)
		reviewers = c.syncReviewers(ctx, n, pr, snap, reviewers)
		latest = nil // done
		break
	}
	if err := save(); err != nil {
		return err
	}
	return waitFor(wait)
}

// settle leaves out of a later pass's snapshot s what someone other than
// the bridge posted or edited since the first pass, first: the passes
// after it only finish what that one started (replies whose roots are
// mirrored now, ids learned by reading back). Anything newer waits for
// the next sync (fourth audit: a comment posted during each pass kept the
// sync, and the /submit and checks after it, from ever finishing).
func (c *Comments) settle(s, first *commentSnapshot) {
	ics := map[int64]string{}
	for _, ic := range first.ics {
		ics[ic.ID] = ic.Body
	}
	s.ics = slices.DeleteFunc(s.ics, func(ic github.IssueComment) bool {
		body, ok := ics[ic.ID]
		return !c.byBridge(ic.User.Login) && (!ok || body != ic.Body)
	})
	rcs := map[int64]string{}
	for _, rc := range first.rcs {
		rcs[rc.ID] = rc.Body
	}
	s.rcs = slices.DeleteFunc(s.rcs, func(rc github.ReviewComment) bool {
		body, ok := rcs[rc.ID]
		return !c.byBridge(rc.User.Login) && (!ok || body != rc.Body)
	})
	s.rcByID = map[int64]*github.ReviewComment{}
	for i := range s.rcs {
		s.rcByID[s.rcs[i].ID] = &s.rcs[i]
	}
	reviews := map[int64]github.Review{}
	for _, r := range first.reviews {
		reviews[r.ID] = r
	}
	s.reviews = slices.DeleteFunc(s.reviews, func(r github.Review) bool {
		was, ok := reviews[r.ID]
		return !c.byBridge(r.User.Login) && (!ok || was.Body != r.Body || was.State != r.State)
	})
	ours := func(a gerrit.AccountInfo, tag string) bool {
		return isBridgeTag(tag) || (a.AccountID != 0 && a.AccountID == c.BridgeAccount)
	}
	gerritIDs := map[string]bool{}
	for _, gc := range first.gerrit {
		gerritIDs[gc.ID] = true
	}
	s.gerrit = slices.DeleteFunc(s.gerrit, func(gc gerrit.CommentInfo) bool { return !ours(gc.Author, gc.Tag) && !gerritIDs[gc.ID] })
	s.byID = map[string]*gerrit.CommentInfo{}
	for i := range s.gerrit {
		s.byID[s.gerrit[i].ID] = &s.gerrit[i]
	}
	messageIDs := map[string]bool{}
	for _, m := range first.messages {
		messageIDs[m.ID] = true
	}
	s.messages = slices.DeleteFunc(s.messages, func(m gerrit.ChangeMessage) bool { return !ours(m.Author, m.Tag) && !messageIDs[m.ID] })
}

func (c *Comments) observe(ctx context.Context, n, pr int, st *state.Change) (*commentSnapshot, error) {
	// Its lists vouch for the GraphQL answers read after them.
	ctx = github.WithReads(ctx)
	s := &commentSnapshot{byID: map[string]*gerrit.CommentInfo{}, rcByID: map[int64]*github.ReviewComment{},
		psToSHA: map[int]string{}, shaToPS: map[string]int{}}
	opts := []string{"ALL_REVISIONS", "ALL_COMMITS", "MESSAGES", "DETAILED_ACCOUNTS", "DETAILED_LABELS"}
	if c.Reviewers != nil {
		opts = append(opts, "REVIEWER_UPDATES")
	}
	// Gerrit first, comments then the change: a reply's comments and its
	// message are written together, so every comment's message is in the
	// change read after (sixth review: read alongside, a reply posted
	// between the two was taken for someone's not named).
	var err error
	if s.gerrit, err = c.Gerrit.ListComments(ctx, n); err != nil {
		return nil, err
	}
	ch, err := c.Gerrit.GetChange(ctx, n, opts...)
	if err != nil {
		return nil, err
	}
	// GitHub's reads go in stages, each read in a stage alongside the
	// others: each stage needs only what those before it read. Each read
	// writes its own field; what is built from them is built after.
	err = together(ctx,
		func(ctx context.Context) (err error) { s.rcs, err = c.GitHub.ListReviewComments(ctx, pr); return },
		func(ctx context.Context) (err error) { s.ics, err = c.GitHub.ListIssueComments(ctx, pr); return },
		func(ctx context.Context) (err error) { s.reviews, err = c.GitHub.ListReviews(ctx, pr); return })
	if err != nil {
		return nil, err
	}
	sort.SliceStable(s.gerrit, func(i, j int) bool {
		if s.gerrit[i].Updated != s.gerrit[j].Updated {
			return s.gerrit[i].Updated < s.gerrit[j].Updated
		}
		return s.gerrit[i].ID < s.gerrit[j].ID
	})
	for i := range s.gerrit {
		s.byID[s.gerrit[i].ID] = &s.gerrit[i]
	}
	s.parents = map[int]int{}
	for sha, r := range ch.Revisions {
		s.psToSHA[r.Number] = sha
		s.shaToPS[sha] = r.Number
		s.parents[r.Number] = len(r.Commit.Parents)
	}
	s.revision = ch.CurrentRevision
	s.owner, s.revs = ch.Owner, revisionsByNumber(ch)
	s.messages = ch.Messages
	s.labels = ch.Labels
	s.status, s.reviewers = ch.Status, ch.Reviewers
	s.attention, s.removedAttention = slices.Collect(maps.Values(ch.AttentionSet)), slices.Collect(maps.Values(ch.RemovedFromAttentionSet))
	s.reviewerUpdates, s.revInfos, s.allMessages = ch.ReviewerUpdates, ch.Revisions, slices.Clone(ch.Messages)
	s.current = s.shaToPS[ch.CurrentRevision]
	// GitHub-born revisions have their own SHAs (design §5.2).
	s.psGitHub = map[int]string{}
	s.revisions = st.Revisions
	for _, r := range st.Revisions {
		if r.GitHubSHA != "" && r.GitHubSHA != r.GerritSHA {
			s.shaToPS[r.GitHubSHA] = r.PatchSet
			s.psGitHub[r.PatchSet] = r.GitHubSHA
		}
	}
	s.rcReview = map[int64]int64{}
	for i := range s.rcs {
		s.rcByID[s.rcs[i].ID] = &s.rcs[i]
		s.rcReview[s.rcs[i].ID] = s.rcs[i].ReviewID
	}
	s.allReviews = slices.Clone(s.reviews)
	// The GraphQL answers, vouched for by the lists just read (ctx's
	// reads), and what GitHub has now: read after every list, so its head
	// covers every commit they name.
	var p *github.PullRequest
	err = together(ctx,
		func(ctx context.Context) (err error) { s.threads, err = c.GitHub.ReviewThreads(ctx, pr); return },
		func(ctx context.Context) (err error) { s.edits, err = c.GitHub.Edits(ctx, pr); return },
		func(ctx context.Context) (err error) { s.reviewEdits, err = c.GitHub.ReviewEdits(ctx, pr); return },
		func(ctx context.Context) (err error) { p, err = c.GitHub.GetPull(ctx, pr); return })
	if err != nil {
		return nil, err
	}
	s.at = c.now()
	if !slices.Equal(withHead(st.Heads, p.Head.SHA, s.at), st.Heads) && !c.DryRun {
		if err := noteHead(ctx, c.Store, n, p.Head.SHA, s.at); err != nil {
			return nil, err
		}
	}
	// The branch's pushes, read after the PR: a push between the two is
	// in the pushes, so the heads never miss one the PR's head is after.
	heads, err := withPushes(ctx, c.GitHub, p, st.Heads)
	if err != nil {
		return nil, err
	}
	s.heads = withHead(heads, p.Head.SHA, s.at)
	s.pull = p
	return s, nil
}

// together runs reads alongside each other and returns the first error,
// once all have returned. The first error cancels the rest: their answers
// would not be used. A read that panics panics the caller, once all have
// returned, as made one after another (the reconcile recovers it; in its
// own goroutine it would end the bridge: seventh review).
func together(ctx context.Context, reads ...func(context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	var mu sync.Mutex
	var first error
	var panicked any
	for _, read := range reads {
		wg.Go(func() {
			defer func() {
				if p := recover(); p != nil {
					mu.Lock()
					if panicked == nil {
						panicked = p
					}
					mu.Unlock()
					cancel()
				}
			}()
			if err := read(ctx); err != nil {
				mu.Lock()
				if first == nil {
					first = err
					cancel()
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if panicked != nil {
		panic(panicked)
	}
	return first
}

// recover adds mappings that the markers prove but state lacks. err: a
// link it needed is unknown for now (a copy taken for a new comment
// would be mirrored back).
func (c *Comments) recover(ctx context.Context, n int, s *commentSnapshot, m *commentMap) error {
	var unknown error
	mark := func(body string, kind string, id int64) {
		for _, sm := range gerritMarker.FindAllStringSubmatch(body, -1) {
			if sm[1] == strconv.Itoa(n) {
				mc := state.Comment{GerritID: sm[2], GitHubID: id, Kind: kind, Origin: "gerrit"}
				if gc := s.byID[sm[2]]; gc != nil {
					mc.BodyHash = hashString(gc.Message)
				}
				m.add(mc)
			}
		}
	}
	// A marker counts only in the bridge's own comment, as it wrote it:
	// anyone with write access can edit the bridge's comments too.
	untouched := func(id int64) bool {
		editor, ok := s.edits[id]
		return !ok || c.byBridge(editor)
	}
	for _, rc := range s.rcs {
		if c.byBridge(rc.User.Login) && untouched(rc.ID) {
			mark(rc.Body, kindReviewComment, rc.ID)
		}
	}
	for _, ic := range s.ics {
		if c.byBridge(ic.User.Login) && untouched(ic.ID) {
			mark(ic.Body, kindIssueComment, ic.ID)
		}
	}
	// Or in a linked user's comment, as they wrote it, naming their own
	// Gerrit comment or message: posted as them, and not yet mapped (the
	// sync stopped before saving). Anyone may write a marker in their own
	// comment; this one names only their own words.
	if c.Authors != nil {
		authorOf := func(id string) int {
			if gc := s.byID[id]; gc != nil {
				return gc.Author.AccountID
			}
			for _, msg := range s.messages {
				if msg.ID == id {
					return msg.Author.AccountID
				}
			}
			return 0
		}
		theirs := func(u github.User, body, kind string, id int64, edits map[int64]string) {
			if c.byBridge(u.Login) || editedByOther(edits, id, u.Login) {
				return
			}
			for _, sm := range gerritMarker.FindAllStringSubmatch(body, -1) {
				if sm[1] != strconv.Itoa(n) {
					continue
				}
				gh, ok, err := c.Authors.Linked(ctx, authorOf(sm[2]))
				if err != nil {
					unknown = cmp.Or(unknown, err)
					return
				}
				if ok && gh.ID == u.ID && u.ID != 0 {
					mc := state.Comment{GerritID: sm[2], GitHubID: id, Kind: kind, Origin: "gerrit", As: u.ID}
					if gc := s.byID[sm[2]]; gc != nil {
						mc.BodyHash = hashString(gc.Message)
					}
					m.add(mc)
				}
			}
		}
		for _, rc := range s.rcs {
			theirs(rc.User, rc.Body, kindReviewComment, rc.ID, s.edits)
		}
		for _, ic := range s.ics {
			theirs(ic.User, ic.Body, kindIssueComment, ic.ID, s.edits)
		}
		for _, rv := range s.reviews {
			theirs(rv.User, rv.Body, kindReviewBody, rv.ID, s.reviewEdits)
		}
	}
	for _, gc := range s.gerrit {
		// Only the bridge's own posts carry an attribution header; one
		// posted as a user starts with their own words, which may imitate
		// it (claim maps those).
		if gc.Author.AccountID != c.BridgeAccount || !c.bridgePost(&gc) {
			continue
		}
		if sm := githubRef.FindStringSubmatch(gc.Message); sm != nil {
			id, _ := strconv.ParseInt(sm[2], 10, 64)
			mc := state.Comment{GerritID: gc.ID, GitHubID: id, Kind: githubKind(sm[1]), Origin: "github"}
			if body, _, _, ok := s.githubBody(mc.Kind, id); ok {
				mc.BodyHash = hashString(body)
			}
			m.add(mc)
		}
	}
	return unknown
}

// recoverThreads links every mapped Gerrit thread root to its GitHub
// review thread.
func (c *Comments) recoverThreads(s *commentSnapshot, m *commentMap, threads map[string]*state.Thread) {
	byRoot := map[int64]github.ReviewThread{}
	for _, t := range s.threads {
		byRoot[t.RootID] = t
	}
	for gid, mc := range m.byGerrit {
		gc := s.byID[gid]
		if gc == nil || gc.InReplyTo != "" || mc.Kind != kindReviewComment {
			continue
		}
		t := threads[gid]
		th, onGitHub := byRoot[mc.GitHubID]
		if t == nil {
			// A new thread starts unresolved on GitHub, so whichever side
			// resolved it since is the change. (Its record may be made
			// a sync after its comment was mirrored, once someone
			// resolved it: telling a lost record from that is not
			// possible here.)
			t = &state.Thread{GerritRoot: gid, GitHubRootID: mc.GitHubID}
			threads[gid] = t
		}
		if onGitHub {
			t.GitHubThread = th.ID
		}
	}
}

// --- Gerrit -> GitHub ---

// gerritHeader says whose a Gerrit comment is, and where; posted as its
// author (as, their GitHub account), nothing: GitHub has no patch sets
// to speak of, and Gerrit is a click away.
func (c *Comments) gerritHeader(n int, gc *gerrit.CommentInfo, s *commentSnapshot, as int64) string {
	if as != 0 {
		return ""
	}
	ps := ""
	if gc.PatchSet != 0 && gc.PatchSet != s.current {
		ps = fmt.Sprintf(" on patch set %d", gc.PatchSet)
	}
	who := "**" + whoMD(gc.Author) + "**"
	if real := s.onBehalfOf(gc); real != nil {
		who = "**" + whoMD(*real) + "**, as **" + whoMD(gc.Author) + "**,"
	}
	return fmt.Sprintf("%s ([Gerrit](%s))%s:", who, c.Gerrit.CommentURL(c.Project, n, gc.ID), ps)
}

// ownChange reports whether the change is account's own, as Gerrit's
// rule against self-approval reads it: its owner's, whoever uploaded its
// patch sets since (the owner's call, 2026-11-21: "The owner is who can't
// +2. If the uploader changes later, that is ignored"). An account that
// cannot be told is theirs.
func (s *commentSnapshot) ownChange(account gerrit.AccountInfo) bool {
	return (account.AccountID == 0 && account.Username == "") || sameAccount(account, s.owner)
}

// onBehalfOf is who posted Gerrit comment gc on its author's behalf, if
// anyone: Gerrit says so only on the change message of the reply it came
// with (real_author), found by its id, or else by author and time
// (seventeenth review: a reply's comments were posted with its named
// author's token). Unsure is on behalf of them, by someone unnamed
// (eighteenth review): a message id that names no message, or one of
// several in the same second that was posted on their behalf.
func (s *commentSnapshot) onBehalfOf(gc *gerrit.CommentInfo) *gerrit.AccountInfo {
	var by *gerrit.AccountInfo
	found := 0
	for _, m := range s.messages {
		if gc.ChangeMessageID != "" && m.ID != gc.ChangeMessageID {
			continue
		}
		if gc.ChangeMessageID == "" && (m.Author.AccountID != gc.Author.AccountID || m.Date != gc.Updated) {
			continue
		}
		found++
		if onBehalf(m) {
			by = m.RealAuthor
		}
	}
	switch {
	case gc.ChangeMessageID != "" && found == 0:
		return &someone
	case by != nil && found > 1:
		return &someone // which of them it came with, Gerrit does not say
	}
	return by
}

// someone is who posted a comment on its author's behalf, when Gerrit
// does not say who.
var someone = gerrit.AccountInfo{Name: "Someone"}

// poster is the Gerrit account whose GitHub link gc is posted with: its
// author's, or none (the bridge, naming both) if someone posted it on
// their behalf.
func (s *commentSnapshot) poster(gc *gerrit.CommentInfo) int {
	if s.onBehalfOf(gc) != nil {
		return 0
	}
	return gc.Author.AccountID
}

func gerritFooter(n int, id string) string { return fmt.Sprintf("<!-- bridge:gerrit/%d/%s -->", n, id) }

// ghBody is the GitHub body for a Gerrit comment, with an optional note
// (quoted code, the true anchor) above the message and an optional
// suggestion block below it, posted as GitHub account as (0: the bridge).
func (c *Comments) ghBody(n int, gc *gerrit.CommentInfo, s *commentSnapshot, note, suggestion string, as int64) string {
	head, foot := c.gerritHeader(n, gc, s, as), "\n\n"+gerritFooter(n, gc.ID)
	if head != "" {
		head += "\n\n"
	}
	if note != "" {
		note = fitForGitHub(forGitHub(note), maxGitHubNote) + "\n\n"
	}
	if len(suggestion) > maxGitHubComment/2 {
		suggestion = "" // too big to suggest; the comment is still there
	}
	// Bounded as a whole: GitHub refuses a comment over 65,536 characters
	// (defusing makes text longer), and one it refuses must not stop the
	// change's sync.
	room := maxGitHubComment - len(head) - len(note) - len(suggestion) - len(foot) - 2
	var b strings.Builder
	b.WriteString(head + note)
	b.WriteString(fitForGitHub(forGitHub(strings.TrimSpace(gc.Message)), room))
	if suggestion != "" {
		// Exact: it may be committed. Its fence keeps it code, where
		// nothing in it mentions anyone.
		b.WriteString("\n\n" + suggestion)
	}
	b.WriteString(foot)
	return b.String()
}

// maxGitHubComment bounds what the bridge posts as one GitHub comment, in
// bytes, under GitHub's 65,536 characters; maxGitHubNote bounds the note
// (quoted lines, say) above a mirrored comment.
const (
	maxGitHubComment = 60000
	maxGitHubNote    = 4000
)

// fitForGitHub cuts s to at most room bytes, at a character boundary,
// saying the rest is in Gerrit. Cutting only removes text, so nothing
// defused becomes live again.
func fitForGitHub(s string, room int) string {
	if len(s) <= room {
		return s
	}
	cut := max(room-len(tooLongForGitHub)-maxFence, 0)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return closeFence(s[:cut]) + tooLongForGitHub
}

// maxFence is the room fitForGitHub keeps for closing a code fence.
const maxFence = 64

// closeFence closes a code fence s leaves open, so a cut inside quoted
// code does not make code of the rest.
func closeFence(s string) string {
	open := ""
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimLeft(line, " ")
		run := len(t) - len(strings.TrimLeft(t, "`~"))
		if run < 3 || len(line)-len(t) > 3 {
			continue
		}
		fence := t[:run]
		if strings.Trim(fence, fence[:1]) != "" {
			continue // mixed: not a fence
		}
		switch {
		case open == "":
			open = fence
		case fence[0] == open[0] && len(fence) >= len(open) && strings.TrimSpace(t[run:]) == "":
			open = ""
		}
	}
	if open == "" || len(open) > maxFence-1 {
		return s
	}
	return s + "\n" + open
}

// refusedOnGitHub records Gerrit comment id as refused if err is GitHub
// refusing it for good (422), and reports whether it did: one comment
// GitHub will not take must not stop the change's sync.
func (c *Comments) refusedOnGitHub(n int, m *commentMap, id string, err error) bool {
	if !isUnprocessable(err) {
		return false
	}
	c.Logger.Warn("GitHub refused a Gerrit comment; not mirroring it", "change", n, "id", id, "err", err)
	m.add(state.Comment{GerritID: id, Kind: kindRefused, Origin: "gerrit"})
	return true
}

// replyQuote opens a Gerrit reply to a comment that is a PR comment on
// GitHub, which has no threads: who said it, linked to it, and what.
func replyQuote(s *commentSnapshot, parent *state.Comment) string {
	who, text := "", ""
	for _, ic := range s.ics {
		if ic.ID == parent.GitHubID {
			who, text = ic.User.Login, ic.Body
		}
	}
	// A Gerrit comment's own words, not the bridge's header around them.
	if gc := s.byID[parent.GerritID]; gc != nil && (parent.Origin == "gerrit" || text == "") {
		who, text = cmp.Or(gc.Author.Username, gc.Author.Name), gc.Message
	}
	said := "said"
	if who != "" {
		said = inlineName(who) + " said"
	}
	var q strings.Builder
	lines := strings.Split(strings.TrimSpace(lineBreaks.Replace(text)), "\n")
	for i, l := range lines {
		if i == maxReplyQuote {
			q.WriteString("\n> …")
			break
		}
		q.WriteString("\n> " + shorten(l, 200))
	}
	return fmt.Sprintf("[%s](%s#issuecomment-%d):%s", said, s.pull.HTMLURL, parent.GitHubID, q.String())
}

// maxReplyQuote is how many lines of the comment it answers a reply quotes.
const maxReplyQuote = 4

// repliesToQueued reports whether Gerrit comment gc replies, before any
// mapped comment, to one queued to post later in this pass.
func repliesToQueued(s *commentSnapshot, m *commentMap, queued map[string]bool, gc *gerrit.CommentInfo) bool {
	seen := map[string]bool{}
	for id := gc.InReplyTo; id != "" && !seen[id] && m.byGerrit[id] == nil; {
		if queued[id] {
			return true
		}
		seen[id] = true
		p := s.byID[id]
		if p == nil {
			return false
		}
		id = p.InReplyTo
	}
	return false
}

// githubParent finds the GitHub comment a Gerrit reply belongs under, by
// walking up its in_reply_to chain to the nearest mapped comment.
func githubParent(s *commentSnapshot, m *commentMap, gc *gerrit.CommentInfo) *state.Comment {
	seen := map[string]bool{}
	for id := gc.InReplyTo; id != "" && !seen[id]; {
		seen[id] = true
		if mc := m.byGerrit[id]; mc != nil {
			return mc
		}
		p := s.byID[id]
		if p == nil {
			return nil
		}
		id = p.InReplyTo
	}
	return nil
}

func (c *Comments) gerritToGitHub(ctx context.Context, n, pr int, s *commentSnapshot, m *commentMap, threads map[string]*state.Thread) (bool, error) {
	type group struct {
		ps    int
		items []*gerrit.CommentInfo
	}
	var groups []*group // review batches: one per (Gerrit reply, patch set)
	gkey := map[string]*group{}
	queued := map[string]bool{} // in groups, posted after this loop
	posted := false
	deferred := 0
	for i := range s.gerrit {
		gc := &s.gerrit[i]
		if c.bridgePost(gc) || m.byGerrit[gc.ID] != nil {
			continue
		}
		if repliesToQueued(s, m, queued, gc) {
			continue // the next pass, once its parent is on GitHub, threads it
		}
		if c.DryRun {
			c.Logger.Info("dry run: would mirror Gerrit comment to GitHub", "change", n, "pr", pr, "id", gc.ID, "path", gc.Path, "line", gc.Line)
			continue
		}
		if !c.PostBudget.Take(ctx, gc.Author.AccountID) {
			deferred++
			continue
		}
		parent := githubParent(s, m, gc)
		switch {
		case parent != nil && parent.Kind == kindReviewComment:
			root := parent.GitHubID
			if rc := s.rcByID[root]; rc != nil && rc.InReplyTo != 0 {
				root = rc.InReplyTo
			}
			p, err := c.posterFor(ctx, s, s.poster(gc))
			if err != nil {
				return posted, err
			}
			var out *github.ReviewComment
			as, err := c.post(n, p, func(api UserGitHub, as int64) (err error) {
				out, err = api.ReplyToReviewComment(ctx, pr, root, c.ghBody(n, gc, s, "", "", as))
				return err
			})
			if c.refusedOnGitHub(n, m, gc.ID, err) {
				continue
			}
			if err != nil {
				return posted, err
			}
			m.add(state.Comment{GerritID: gc.ID, GitHubID: out.ID, Kind: kindReviewComment, Origin: "gerrit", BodyHash: hashString(gc.Message), As: as})
			posted = true
		case gc.Path == gerrit.PatchSetLevel || parent != nil || gc.Path == gerrit.CommitMsg:
			ctxLine := ""
			switch {
			case parent != nil && parent.Kind == kindIssueComment && s.pull != nil:
				// The thread's first comment says where it is.
				ctxLine = replyQuote(s, parent)
			case gc.Path == gerrit.CommitMsg:
				ctxLine = c.commitMsgQuote(ctx, n, s, gc)
			}
			p, err := c.posterFor(ctx, s, s.poster(gc))
			if err != nil {
				return posted, err
			}
			var out *github.IssueComment
			as, err := c.post(n, p, func(api UserGitHub, as int64) (err error) {
				out, err = api.CreateIssueComment(ctx, pr, c.ghBody(n, gc, s, ctxLine, "", as))
				return err
			})
			if c.refusedOnGitHub(n, m, gc.ID, err) {
				continue
			}
			if err != nil {
				return posted, err
			}
			m.add(state.Comment{GerritID: gc.ID, GitHubID: out.ID, Kind: kindIssueComment, Origin: "gerrit", BodyHash: hashString(gc.Message), As: as})
			posted = true
		default:
			// Who posts it is part of the key: a reply on its author's
			// behalf in the same second as their own is not theirs
			// (eighteenth review).
			k := strconv.Itoa(gc.Author.AccountID) + "|" + gc.Updated + "|" + strconv.Itoa(gc.PatchSet) + "|" + strconv.Itoa(s.poster(gc))
			g := gkey[k]
			if g == nil {
				g = &group{ps: gc.PatchSet}
				gkey[k] = g
				groups = append(groups, g)
			}
			g.items = append(g.items, gc)
			queued[gc.ID] = true
		}
	}
	for _, msg := range s.messages {
		if m.byGerrit[msg.ID] != nil {
			continue
		}
		text := c.messageText(msg)
		// A linked user's approval or objection becomes their GitHub
		// review, with or without words.
		event := ""
		if c.Authors != nil && c.ownMessage(msg) {
			_, linked, err := c.Authors.Linked(ctx, msg.Author.AccountID)
			if err != nil {
				return false, err
			}
			if linked {
				switch v := codeReviewVote(msg.Message); {
				case v >= 2:
					event = "APPROVE"
				case v < 0:
					event = "REQUEST_CHANGES"
				}
			}
		}
		if text == "" && event == "" {
			continue
		}
		if c.DryRun {
			c.Logger.Info("dry run: would mirror Gerrit message to GitHub", "change", n, "pr", pr, "id", msg.ID)
			continue
		}
		if !c.PostBudget.Take(ctx, msg.Author.AccountID) {
			deferred++
			continue
		}
		account := msg.Author.AccountID
		if onBehalf(msg) {
			account = 0 // as the bridge, naming both
		}
		p, err := c.posterFor(ctx, s, account)
		if err != nil {
			return posted, err
		}
		if event != "" && p.api != nil {
			done, err := c.postVote(ctx, n, pr, s, m, p, msg, text, event)
			if err != nil {
				return posted, err
			}
			if done {
				posted = true
				continue
			}
		}
		if text == "" {
			// Only a vote, which statuses show: nothing posted, nothing
			// spent (eighteenth review: one waiting for its commit to be
			// the head spent its author's budget on every sync).
			c.PostBudget.Refund(ctx, msg.Author.AccountID)
			continue
		}
		var out *github.IssueComment
		as, err := c.post(n, p, func(api UserGitHub, as int64) (err error) {
			out, err = api.CreateIssueComment(ctx, pr, c.messageBody(n, msg, text, s, as))
			return err
		})
		if c.refusedOnGitHub(n, m, msg.ID, err) {
			continue
		}
		if err != nil {
			return posted, err
		}
		m.add(state.Comment{GerritID: msg.ID, GitHubID: out.ID, Kind: kindIssueComment, Origin: "gerrit", As: as})
		posted = true
	}
	for _, g := range groups {
		if err := c.postReview(ctx, n, pr, s, m, g.ps, g.items); err != nil {
			return true, err
		}
		posted = true
	}
	if deferred > 0 {
		c.Logger.Info("Gerrit comments deferred: their authors posted too many lately", "change", n, "pr", pr, "comments", deferred)
	}
	return posted, nil
}

// postVote posts change message msg, a linked user's Code-Review vote,
// as their GitHub review saying event (APPROVE, REQUEST_CHANGES) on the
// patch set it was given on. It reports whether it did: GitHub refusing
// (their token, or the review: on their own PR, or a commit GitHub does
// not have) leaves the message to be a PR comment, if it has words.
func (c *Comments) postVote(ctx context.Context, n, pr int, s *commentSnapshot, m *commentMap, p *poster, msg gerrit.ChangeMessage, text, event string) (bool, error) {
	ps, sha := s.latestOnGitHub(msg.RevisionNumber)
	if sha == "" || ps != msg.RevisionNumber {
		// Only on the commit it was given on: on an older one, it
		// would be their approval of code they never saw there (tenth
		// audit). Its words go as a comment that names the patch set.
		return false, nil
	}
	if event == "APPROVE" && c.GitHubOwned && s.ownChange(msg.Author) {
		// Where GitHub owns the branches its required reviews are the
		// gate, and GitHub counts no one's approval of their own PR; but
		// a Gerrit-born change's PR was the bridge's: the owner's +2
		// would be their approval of their own change, counted
		// (seventeenth review). Its words go as a comment.
		return false, nil
	}
	if event == "APPROVE" && !s.stillApproves(msg) {
		// Changed or withdrawn since (a vote not posted while its
		// commit was not the head is looked at again each sync): their
		// old +2 is not their approval now (seventeenth review: posted
		// when the branch went back to its commit, after their -2).
		return false, nil
	}
	if event == "APPROVE" && (s.pull == nil || s.pull.Head.SHA != sha) {
		// An approval only while it is the PR's head: GitHub's "dismiss
		// stale approvals" acts on a push, so one made after a push
		// would stand on code its author never saw (sixteenth review).
		// A change request on older code holds the PR back: harmless.
		return false, nil
	}
	rev, err := p.api.CreateReview(ctx, pr, github.NewReview{CommitID: sha, Event: event, Body: c.messageBody(n, msg, text, s, p.as.ID)})
	var ae *github.APIError
	switch {
	case err == nil:
		m.add(state.Comment{GerritID: msg.ID, GitHubID: rev.ID, Kind: kindReviewBody, Origin: "gerrit", As: p.as.ID})
		c.Logger.Info("mirrored a Gerrit vote as a GitHub review", "change", n, "pr", pr, "review", rev.ID, "event", event, "as", p.as.Login)
		return true, nil
	case errors.As(err, &ae) && (ae.Status == http.StatusUnauthorized || ae.Status == http.StatusForbidden || ae.Status == http.StatusNotFound):
		c.Logger.Warn("GitHub refused a linked user's token; posting as the bridge", "change", n, "github_login", p.as.Login, "err", err)
		p.api = nil
		if c.GitHubOwned && text == "" && event == "APPROVE" && ae.Status != http.StatusUnauthorized && ae.RetryAfter == 0 &&
			!strings.Contains(strings.ToLower(ae.Message), "rate limit") {
			// Only an approval, refused for good (not an expired token,
			// which is renewed, nor a rate limit: twentieth review): not
			// asked for again with that token on every sync (nineteenth
			// review: nothing else bounds it since a vote not posted
			// spends no budget). Losing one only holds the PR back; a
			// veto is asked for again, as GitHub may take it yet. Where
			// Gerrit owns the branches, everything is asked for again, as
			// on main (twenty-first review: a secondary rate limit can be
			// a 403 with no Retry-After).
			m.add(state.Comment{GerritID: msg.ID, Kind: kindRefused, Origin: "gerrit"})
			c.PostBudget.Refund(ctx, msg.Author.AccountID) // nothing posted (twentieth review)
			return true, nil
		}
		return false, nil
	case isUnprocessable(err) && text == "":
		// Only a vote, which the statuses show: once is enough to ask.
		c.Logger.Info("GitHub refused a vote as a review; not mirroring it", "change", n, "pr", pr, "event", event, "err", err)
		m.add(state.Comment{GerritID: msg.ID, Kind: kindRefused, Origin: "gerrit"})
		return true, nil
	case isUnprocessable(err):
		c.Logger.Info("GitHub refused a vote as a review; posting it as a comment", "change", n, "pr", pr, "event", event, "err", err)
		return false, nil
	}
	return false, err
}

// ownMessage reports whether change message msg is someone's own, not
// the bridge's, Gerrit's or CI's. One the bridge made as someone (Run-As)
// is the bridge's whatever its tag: posting a reply on an old patch set
// makes Gerrit add an untagged one, for the attention set, that says only
// who performed it.
func (c *Comments) ownMessage(msg gerrit.ChangeMessage) bool {
	if msg.RealAuthor != nil && msg.RealAuthor.AccountID == c.BridgeAccount {
		return false
	}
	return msg.Author.AccountID != c.BridgeAccount && msg.Author.AccountID != 0 && !strings.HasPrefix(msg.Tag, "autogenerated:") && !isBridgeTag(msg.Tag) &&
		(c.CIMessage == nil || !c.CIMessage.MatchString(msg.Message))
}

// onBehalf reports whether change message msg was posted by someone
// other than its author: on_behalf_of with Label-As, or another account's
// Run-As (Gerrit sets real_author). Its words and votes are not its
// author's own, so it goes as the bridge, naming both, never with the
// author's token nor as their review (sixteenth review).
func onBehalf(msg gerrit.ChangeMessage) bool {
	return msg.RealAuthor != nil && msg.RealAuthor.AccountID != msg.Author.AccountID
}

// stillApproves reports whether msg's Code-Review +2 is still its
// author's: no later message of theirs votes Code-Review (or removes it),
// and, on the current patch set, Gerrit still has their +2.
func (s *commentSnapshot) stillApproves(msg gerrit.ChangeMessage) bool {
	later := false
	for _, m := range s.messages {
		if m.ID == msg.ID {
			later = true
			continue
		}
		if later && m.Author.AccountID == msg.Author.AccountID && votesCodeReview(m.Message) {
			return false
		}
		if later && removesVote(m.Message, msg.Author) {
			return false
		}
	}
	if msg.RevisionNumber != s.current {
		return true
	}
	for _, a := range s.labels["Code-Review"].All {
		if (a.AccountID != 0 && a.AccountID == msg.Author.AccountID) ||
			(a.AccountID == 0 && a.Username != "" && a.Username == msg.Author.Username) {
			return a.Value >= 2
		}
	}
	return false
}

// removesVote reports whether a change message is Gerrit's for deleting
// someone's vote, or removing a reviewer, that may be who's. Its author is
// whoever did it, often not the voter, and it has no "Patch Set N:"
// header (eighteenth review: a vote deleted on an older patch set, which
// no label shows, became an approval). Gerrit names the voter as an
// account template, <GERRIT_ACCOUNT_id> (nineteenth review: 3.14 leaves
// it unexpanded in the REST message), never by a name, which another
// name can contain. Unsure (no account id) is theirs.
func removesVote(message string, who gerrit.AccountInfo) bool {
	g := removedCodeReview.FindStringSubmatch(message)
	if g == nil {
		return false // another label's vote, or a CC (twentieth review)
	}
	return who.AccountID == 0 || g[1] == strconv.Itoa(who.AccountID)
}

// removedCodeReview matches Gerrit's text for deleting a Code-Review vote
// (DeleteVoteOp) or removing a reviewer (DeleteReviewerOp), naming the
// account it was for.
var removedCodeReview = regexp.MustCompile(`\ARemoved (?:Code-Review[+-]?\d+ by|reviewer) <GERRIT_ACCOUNT_(\d+)>`)

// votesCodeReview reports whether a change message's "Patch Set N: ..."
// header sets or removes a Code-Review vote.
func votesCodeReview(message string) bool {
	_, rest, _ := strings.Cut(strings.TrimSpace(messageHeader.FindString(message)), ":")
	for _, tok := range strings.Fields(inlineCount.ReplaceAllString(rest, "")) {
		if m := voteToken.FindStringSubmatch(tok); m != nil && m[2] == "Code-Review" {
			return true
		}
	}
	return false
}

// codeReviewVote is the Code-Review vote a change message's "Patch Set
// N: ..." header gives, 0 if none.
func codeReviewVote(message string) int {
	_, rest, _ := strings.Cut(strings.TrimSpace(messageHeader.FindString(message)), ":")
	for _, tok := range strings.Fields(inlineCount.ReplaceAllString(rest, "")) {
		if m := voteToken.FindStringSubmatch(tok); m != nil && m[1] == "" && m[2] == "Code-Review" && m[3] != "" {
			v, _ := strconv.Atoi(m[3])
			return v
		}
	}
	return 0
}

// messageBody is the GitHub body for Gerrit change message msg, whose
// text is text, posted as GitHub account as (0: the bridge, which says
// whose it is).
func (c *Comments) messageBody(n int, msg gerrit.ChangeMessage, text string, s *commentSnapshot, as int64) string {
	var head string
	v := messageVotes(msg.Message)
	switch {
	case as == 0:
		votes := ""
		if v != "" {
			votes = ", **" + v + "**"
		}
		who := "**" + whoMD(msg.Author) + "**"
		if onBehalf(msg) {
			who = "**" + whoMD(*msg.RealAuthor) + "**, as **" + whoMD(msg.Author) + "**,"
		}
		head = fmt.Sprintf("%s ([Gerrit](%s)) on patch set %d%s:\n\n", who, c.messageURL(n, msg), msg.RevisionNumber, votes)
	case v != "":
		head = "**" + v + "**\n\n"
		switch ps, sha := s.latestOnGitHub(msg.RevisionNumber); {
		case ps != msg.RevisionNumber:
			// Votes on code GitHub does not have: posted as their
			// author, they must not read as theirs on this PR's.
			head = fmt.Sprintf("**%s** on [patch set %d](%s), which is not on GitHub\n\n", v, msg.RevisionNumber, c.messageURL(n, msg))
		case s.pull != nil && s.pull.Head.SHA != sha:
			// Nor on code it was not given on (eighteenth review: a +2
			// posted after a push read as theirs of the new head).
			head = fmt.Sprintf("**%s** on [patch set %d](%s), not the PR's head\n\n", v, msg.RevisionNumber, c.messageURL(n, msg))
		}
	}
	foot := "\n\n" + gerritFooter(n, msg.ID)
	return head + fitForGitHub(forGitHub(text), maxGitHubComment-len(head)-len(foot)) + foot
}

func ghSide(gerritSide string) string {
	if gerritSide == "PARENT" {
		return "LEFT"
	}
	return "RIGHT"
}

// ghAnchor is where a Gerrit comment goes on GitHub.
type ghAnchor struct {
	sha         string // GitHub commit
	first, last int    // lines; 0 means file level
	side        string // LEFT, RIGHT
	note        string // shown above the message
	suggestion  string // a ```suggestion block valid on first..last
}

// anchorFor translates a Gerrit comment's anchor (design §6.1).
func (c *Comments) anchorFor(ctx context.Context, n int, s *commentSnapshot, gc *gerrit.CommentInfo) ghAnchor {
	a := ghAnchor{sha: s.ghSHA(gc.PatchSet), side: ghSide(gc.Side), first: gc.Line, last: gc.Line}
	if r := gc.Range; r != nil {
		a.first, a.last = r.StartLine, r.EndLine
		if r.EndCharacter == 0 && r.EndLine > r.StartLine {
			a.last-- // the range ends at the start of EndLine
		}
	}
	if sug, first, last, ok := c.toSuggestion(ctx, n, gc); ok {
		a.first, a.last, a.suggestion, a.note = first, last, sug, ""
	}
	return a
}

func (a ghAnchor) draft(path, body string) github.DraftReviewComment {
	d := github.DraftReviewComment{Path: path, Body: body, Line: a.last, Side: a.side}
	if a.first != a.last {
		d.StartLine, d.StartSide = a.first, a.side
	}
	return d
}

func (a ghAnchor) comment(path, body string) github.NewReviewComment {
	nc := github.NewReviewComment{CommitID: a.sha, Path: path, Body: body, Line: a.last, Side: a.side}
	if a.first != a.last {
		nc.StartLine, nc.StartSide = a.first, a.side
	}
	return nc
}

// postReview posts one Gerrit reply's line and file comments as a single
// GitHub review. If GitHub refuses (a line outside the diff), each comment
// is posted on its own, which ports or falls back as needed.
func (c *Comments) postReview(ctx context.Context, n, pr int, s *commentSnapshot, m *commentMap, ps int, items []*gerrit.CommentInfo) error {
	sha := s.ghSHA(ps)
	var lineItems []*gerrit.CommentInfo
	var anchors []ghAnchor
	for _, gc := range items {
		a := c.anchorFor(ctx, n, s, gc)
		if a.first == 0 {
			if err := c.postSingle(ctx, n, pr, s, m, gc); err != nil {
				return err
			}
			continue
		}
		lineItems = append(lineItems, gc)
		anchors = append(anchors, a)
	}
	if len(lineItems) == 0 {
		return nil
	}
	// One Gerrit reply: one author.
	p, err := c.posterFor(ctx, s, s.poster(lineItems[0]))
	if err != nil {
		return err
	}
	var rev *github.Review
	var sent map[string]string // body -> Gerrit comment id
	as, err := c.post(n, p, func(api UserGitHub, as int64) (err error) {
		sent = map[string]string{}
		var drafts []github.DraftReviewComment
		for i, gc := range lineItems {
			body := c.ghBody(n, gc, s, anchors[i].note, anchors[i].suggestion, as)
			sent[strings.TrimSpace(body)] = gc.ID
			drafts = append(drafts, anchors[i].draft(gc.Path, body))
		}
		rev, err = api.CreateReview(ctx, pr, github.NewReview{CommitID: sha, Event: "COMMENT", Comments: drafts})
		return err
	})
	if err == nil {
		c.Logger.Info("mirrored Gerrit comments to GitHub review", "change", n, "pr", pr, "review", rev.ID, "comments", len(sent), "as", p.as.Login)
		// Map them now, by the exact text sent: their markers can be
		// edited by anyone with write access before the next pass reads
		// them. (If this read fails, the markers are the fallback.)
		posted, err := c.GitHub.ListReviewCommentsOf(ctx, pr, rev.ID)
		if err != nil {
			c.Logger.Warn("reading back the posted review", "change", n, "pr", pr, "err", err)
			return nil
		}
		for _, rc := range posted {
			if id, ok := sent[strings.TrimSpace(rc.Body)]; ok {
				gc := s.byID[id]
				m.add(state.Comment{GerritID: id, GitHubID: rc.ID, Kind: kindReviewComment, Origin: "gerrit", BodyHash: hashString(gc.Message), As: as})
				delete(sent, strings.TrimSpace(rc.Body))
			}
		}
		return nil
	}
	if !isUnprocessable(err) {
		return err
	}
	c.Logger.Info("GitHub refused the batch; posting comments one by one", "change", n, "pr", pr, "err", err)
	for _, gc := range lineItems {
		if err := c.postSingle(ctx, n, pr, s, m, gc); err != nil {
			return err
		}
	}
	return nil
}

// postSingle posts one comment, trying in turn: its own lines on its own
// patch set; the same lines ported to the current patch set (design §6.1
// step 6); file level with the lines quoted; and a PR comment.
func (c *Comments) postSingle(ctx context.Context, n, pr int, s *commentSnapshot, m *commentMap, gc *gerrit.CommentInfo) error {
	a := c.anchorFor(ctx, n, s, gc)
	p, err := c.posterFor(ctx, s, s.poster(gc))
	if err != nil {
		return err
	}
	// try posts nc, its body written as whoever posts it.
	try := func(nc github.NewReviewComment, note, suggestion string) (bool, error) {
		var out *github.ReviewComment
		as, err := c.post(n, p, func(api UserGitHub, as int64) (err error) {
			nc.Body = c.ghBody(n, gc, s, note, suggestion, as)
			out, err = api.CreateReviewComment(ctx, pr, nc)
			return err
		})
		if err == nil {
			m.add(state.Comment{GerritID: gc.ID, GitHubID: out.ID, Kind: kindReviewComment, Origin: "gerrit", BodyHash: hashString(gc.Message), As: as})
			return true, nil
		}
		if isUnprocessable(err) {
			return false, nil
		}
		return false, err
	}
	if a.first != 0 {
		if ok, err := try(a.comment(gc.Path, ""), a.note, a.suggestion); ok || err != nil {
			return err
		}
		if pt, ok := c.portToGitHub(ctx, n, s, gc, a); ok {
			if ok, err := try(pt.comment(gc.Path, ""), pt.note, pt.suggestion); ok || err != nil {
				return err
			}
		}
	}
	quote := ""
	if a.first != 0 {
		quote = c.quote(ctx, n, gc, gc.Path)
	}
	for _, sha := range []string{a.sha, s.onGitHub(s.current)} {
		if ok, err := try(github.NewReviewComment{CommitID: sha, Path: gc.Path, SubjectType: "file"}, quote, ""); ok || err != nil {
			return err
		}
	}
	if quote == "" {
		quote = codeSpan(gc.Path)
	}
	var ic *github.IssueComment
	as, err := c.post(n, p, func(api UserGitHub, as int64) (err error) {
		ic, err = api.CreateIssueComment(ctx, pr, c.ghBody(n, gc, s, quote, "", as))
		return err
	})
	if c.refusedOnGitHub(n, m, gc.ID, err) {
		return nil
	}
	if err != nil {
		return err
	}
	m.add(state.Comment{GerritID: gc.ID, GitHubID: ic.ID, Kind: kindIssueComment, Origin: "gerrit", BodyHash: hashString(gc.Message), As: as})
	return nil
}

// portToGitHub moves a comment's lines from its patch set to the latest
// one on GitHub (the current one, unless Gerrit is ahead of a fork's
// branch), if they are unchanged in between.
func (c *Comments) portToGitHub(ctx context.Context, n int, s *commentSnapshot, gc *gerrit.CommentInfo, a ghAnchor) (ghAnchor, bool) {
	to, sha := s.latestOnGitHub(s.current)
	if to == 0 || gc.PatchSet == to || gc.Side == "PARENT" {
		return a, false
	}
	oldC, err1 := c.Gerrit.FileContent(ctx, n, strconv.Itoa(gc.PatchSet), gc.Path)
	newC, err2 := c.Gerrit.FileContent(ctx, n, strconv.Itoa(to), gc.Path)
	if err1 != nil || err2 != nil {
		return a, false
	}
	first, last, ok := anchor.NewMap(anchor.Lines(string(oldC)), anchor.Lines(string(newC))).Range(a.first, a.last)
	if !ok {
		return a, false
	}
	p := a
	p.sha, p.first, p.last = sha, first, last
	where := fmt.Sprintf("line %d", a.first)
	if a.last != a.first {
		where = fmt.Sprintf("lines %d-%d", a.first, a.last)
	}
	p.note = strings.TrimSpace(fmt.Sprintf("<sub>Ported from patch set %d, %s.</sub> %s", gc.PatchSet, where, a.note))
	return p, true
}

// quote renders the commented lines as "`path`" plus the lines, as code
// numbered as in the file: they are someone's file, not Markdown or HTML
// to render.
func (c *Comments) quote(ctx context.Context, n int, gc *gerrit.CommentInfo, label string) string {
	first, last := gc.Line, gc.Line
	if r := gc.Range; r != nil {
		first, last = r.StartLine, r.EndLine
	}
	where := lineSpan(codeSpan(label), first, last)
	if first == 0 || gc.Side == "PARENT" {
		return where
	}
	content, err := c.Gerrit.FileContent(ctx, n, strconv.Itoa(gc.PatchSet), gc.Path)
	if err != nil {
		return where
	}
	return quoteLines(codeSpan(label), where, string(content), first, last, 0)
}

// commitMsgQuote is quote for a comment on the commit message, whose
// lines Gerrit numbers in its view of it: under a header of a line per
// parent, Author, AuthorDate, Commit, CommitDate and a blank line. Its
// content is the message alone, so the header's lines are not quoted. The
// line numbers given are Gerrit's, to find the comment there.
func (c *Comments) commitMsgQuote(ctx context.Context, n int, s *commentSnapshot, gc *gerrit.CommentInfo) string {
	parents, ok := s.parents[gc.PatchSet]
	first, last := gc.Line, gc.Line
	if r := gc.Range; r != nil {
		first, last = r.StartLine, r.EndLine
		if r.EndCharacter == 0 && r.EndLine > r.StartLine {
			last-- // the range ends at the start of EndLine
		}
	}
	label := codeSpan("Commit message")
	where := lineSpan(label, first, last)
	header := parents + 5
	if !ok || gc.Side == "PARENT" {
		return where
	}
	content, err := c.Gerrit.FileContent(ctx, n, strconv.Itoa(gc.PatchSet), gc.Path)
	if err != nil {
		return where
	}
	return quoteLines(label, where, string(content), max(first-header, 1), last-header, header)
}

// lineSpan is label with lines first to last: "`a.go` L3-L5".
func lineSpan(label string, first, last int) string {
	if first == 0 {
		return label
	}
	if last != first {
		return fmt.Sprintf("%s L%d-L%d", label, first, last)
	}
	return fmt.Sprintf("%s L%d", label, first)
}

// quoteLines is label and lines first to last (from 1) of content as
// code, each after its number (plus shift), if any of them has something
// in it; else where, which says the lines.
func quoteLines(label, where, content string, first, last, shift int) string {
	lines := strings.Split(content, "\n")
	var text []string
	for i := first; i <= last && i <= len(lines) && i-first < 10; i++ {
		text = append(text, shorten(lines[i-1], 300))
	}
	if strings.TrimSpace(strings.Join(text, "")) == "" {
		return where
	}
	width := len(strconv.Itoa(first + len(text) - 1 + shift))
	var code strings.Builder
	for i, l := range text {
		fmt.Fprintf(&code, "%*d │ %s\n", width, first+i+shift, l)
	}
	f := suggestionFence(code.String())
	return label + ":\n" + f + "\n" + code.String() + f
}

func isUnprocessable(err error) bool {
	var ae *github.APIError
	return errors.As(err, &ae) && ae.Status == http.StatusUnprocessableEntity
}

// --- GitHub -> Gerrit ---

// gerritBody is a GitHub comment's text for Gerrit. Posted as its author
// (Run-As) it needs no attribution; posted by the bridge it says who
// wrote it, and where.
func gerritBody(login, url, body string, asAuthor bool) string {
	body = limitComment(strings.TrimSpace(noAttachments(body, url)), url)
	if asAuthor {
		return body
	}
	// The bridge posts it: its mentions would be the bridge's.
	return fmt.Sprintf("**@%s** ([GitHub](%s)):\n\n%s", login, url, forGerrit(strings.TrimSpace(body)))
}

// isMirror reports whether a GitHub body was written by the bridge: a
// mirrored Gerrit comment or a bridge notice.
// byBridge reports whether a GitHub comment by login may carry bridge
// markers.
func (c *Comments) byBridge(login string) bool {
	return c.BridgeLogin == "" || strings.EqualFold(login, c.BridgeLogin)
}

func isMirror(body string) bool { return strings.Contains(body, "<!-- bridge:") }

// ownMirror reports whether a GitHub comment is the bridge's copy of
// something (under a login it no longer uses, say) rather than someone's
// comment: it carries a marker that its author put there. A marker edited
// into someone else's comment does not keep it out of Gerrit.
func ownMirror(edits map[int64]string, id int64, author, body string) bool {
	return isMirror(body) && !editedByOther(edits, id, author)
}

// mine reports whether the bridge's GitHub account wrote a comment: never
// mirrored to Gerrit as someone's GitHub comment, whatever its text says
// now.
func (c *Comments) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// mentionsRetest reports whether text may carry gerrit-buildkite's
// command to build a patch set, a line `(?m)^retest$`, once Gerrit has
// it: "retest" anywhere, in any case. What the bridge and Gerrit do to a
// comment on the way trims its ends (Go and Java each their own set of
// characters) and cuts it to size, which can leave such a line where a
// stricter match saw none (seventh audit: "retest "; eighth: a no-break
// space, a control character, a cut at 12 KiB). Prose that says it waits
// too, which costs only the wait.
func mentionsRetest(text string) bool { return strings.Contains(strings.ToLower(text), "retest") }

// tooFresh reports whether a comment changed at changed, saying body,
// waits before it is posted as its author: a "retest" starts CI as them
// (editSettle). s keeps the longest wait.
func (c *Comments) tooFresh(s *commentSnapshot, changed time.Time, body string) bool {
	w := editSettle - c.now().Sub(changed)
	if w <= 0 || !mentionsRetest(body) {
		return false
	}
	s.wait = max(s.wait, w)
	return true
}

// bodyTooFresh is tooFresh for a body GitHub gives no edit time for, a
// review's (key): changed when the bridge first saw it as it is, or when
// it was submitted, if later. Anyone with write access can edit a review,
// and GraphQL, which says who did, may lag REST (seventh audit).
func (c *Comments) bodyTooFresh(s *commentSnapshot, key string, submitted time.Time, body string) bool {
	if !mentionsRetest(body) {
		return false
	}
	now := c.now()
	k := key + " " + hashString(body)
	c.mu.Lock()
	first, ok := c.firstSeen[k]
	if !ok {
		if c.firstSeen == nil {
			c.firstSeen = map[string]time.Time{}
		}
		for k, at := range c.firstSeen {
			if now.Sub(at) > time.Hour {
				delete(c.firstSeen, k)
			}
		}
		first, c.firstSeen[k] = now, now
	}
	c.mu.Unlock()
	return c.tooFresh(s, latest(first, submitted), body)
}

func (c *Comments) mine(login string) bool {
	return c.BridgeLogin != "" && strings.EqualFold(login, c.BridgeLogin)
}

// noticeMarker marks bridge notices (not mirrors of anything).
const noticeMarker = "<!-- bridge:notice -->"

func (c *Comments) githubToGerrit(ctx context.Context, n, pr int, s *commentSnapshot, m *commentMap, threads map[string]*state.Thread) (bool, error) {
	resolved := map[int64]bool{}
	for _, t := range s.threads {
		resolved[t.RootID] = t.IsResolved
	}
	// One SetReview per (GitHub review, patch set).
	type batch struct {
		ps       int
		login    string         // GitHub author, posted as (Run-As)
		author   string         // their Gerrit account, as its text was written for ("": the bridge)
		labels   map[string]int // votes from a GitHub review
		comments map[string][]gerrit.CommentInput
		// plain is comments without fix suggestions (the suggestion
		// stays in the text), for Gerrit sites that do not allow them.
		plain map[string][]gerrit.CommentInput
		srcs  []ghComment // what it mirrors
	}
	var order []string
	batches := map[string]*batch{}
	// asAuthor reports whether login's comments are posted as their
	// Gerrit account.
	authors := map[string]string{}
	// GitHub's numeric ids for the logins: a login names one account at
	// a time, the same in every answer.
	ids := map[string]int64{}
	// unknown is a lookup that could not answer: then nothing is posted
	// (as the bridge's, for good), and it all waits (fifteenth review).
	var unknown error
	for _, rc := range s.rcs {
		ids[rc.User.Login] = rc.User.ID
	}
	for _, ic := range s.ics {
		ids[ic.User.Login] = ic.User.ID
	}
	for _, rv := range s.reviews {
		ids[rv.User.Login] = rv.User.ID
	}
	asAuthor := func(login string) bool {
		if login == "" {
			return false
		}
		if u, ok := authors[login]; ok {
			return u != ""
		}
		_, u, err := c.asUser(ctx, github.User{Login: login, ID: ids[login]})
		if err != nil {
			unknown = cmp.Or(unknown, err) // nothing is posted, below
			return false
		}
		authors[login] = u
		return u != ""
	}
	claimed := map[string]bool{}
	// add queues ci, the Gerrit form of GitHub comment src, unless it was
	// posted already (see claim); plain is its message for sites without
	// fix suggestions ("" if ci has none).
	add := func(key, login string, src ghComment, ps int, path string, ci gerrit.CommentInput, plain ...string) {
		if c.claim(s, m, claimed, authors[login], src, ps, path, ci, plain...) {
			return
		}
		// Who posts is part of the key: one review's inline comments and
		// its body, one of them edited by someone else, are two posts.
		k := batchKey(key, ps, login)
		b := batches[k]
		if b == nil {
			b = &batch{ps: ps, login: login, author: authors[login], comments: map[string][]gerrit.CommentInput{}, plain: map[string][]gerrit.CommentInput{}}
			batches[k] = b
			order = append(order, k)
		}
		b.comments[path] = append(b.comments[path], ci)
		b.srcs = append(b.srcs, src)
		if ci.FixSuggestions != nil && len(plain) > 0 {
			ci.FixSuggestions, ci.Message = nil, plain[0]
		}
		b.plain[path] = append(b.plain[path], ci)
	}
	for i := range s.rcs {
		rc := &s.rcs[i]
		if c.mine(rc.User.Login) || ownMirror(s.edits, rc.ID, rc.User.Login, rc.Body) || m.byGitHub[ghKey(kindReviewComment, rc.ID)] != nil {
			continue
		}
		rootID := rc.ID
		if rc.InReplyTo != 0 {
			rootID = rc.InReplyTo
		}
		unresolved := !resolved[rootID]
		key := "review/" + strconv.FormatInt(rc.ReviewID, 10)
		login := rc.User.Login
		if editedByOther(s.edits, rc.ID, rc.User.Login) {
			// Anyone with write access can edit anyone's comment: not as
			// the author.
			login, key = "", key+"/edited"
		}
		if login != "" && c.tooFresh(s, latest(rc.CreatedAt, rc.UpdatedAt), rc.Body) {
			continue
		}
		body := gerritBody(rc.User.Login, rc.HTMLURL, rc.Body, asAuthor(login))
		ci := gerrit.CommentInput{Message: body, Unresolved: &unresolved}
		src := ghComment{kindReviewComment, rc.ID, rc.Body}
		if rc.InReplyTo != 0 {
			parent := m.byGitHub[ghKey(kindReviewComment, rc.InReplyTo)]
			if parent == nil {
				continue // the root has not been mirrored yet; next pass
			}
			pc := s.byID[parent.GerritID]
			if pc == nil {
				continue
			}
			ci.InReplyTo = pc.ID
			ci.Line, ci.Range, ci.Side = pc.Line, pc.Range, pc.Side
			add(key, login, src, pc.PatchSet, pc.Path, ci)
			continue
		}
		commit := rc.OriginalCommitID
		if commit == "" {
			commit = rc.CommitID
		}
		line := rc.OriginalLine
		if line == 0 {
			line = rc.Line
		}
		first := rc.OriginalStart
		if first == 0 || first > line {
			first = line
		}
		ps, ok := s.shaToPS[commit]
		if !ok && rc.SubjectType != "file" && rc.Side != "LEFT" {
			// A commit Gerrit never saw, e.g. an intermediate commit of
			// a multi-commit layer: port to the patch set built from the
			// first later head that contains it (design §6.1).
			if p, f, l, ok2 := c.portFromGitHub(ctx, s, commit, rc.Path, first, line); ok2 {
				ps, first, line, ok = p, f, l, true
				ci.Message = fmt.Sprintf("%s\n\n<sub>(Ported from GitHub commit %s.)</sub>", ci.Message, short(commit))
			}
		}
		if !ok {
			// Nowhere to anchor it: keep the comment, at file level on
			// the patch set its author could have seen, saying where it
			// was.
			if ps = s.seen(rc.CreatedAt); ps == 0 {
				ps, login, key = s.current, "", key+"/unseen"
				body = gerritBody(rc.User.Login, rc.HTMLURL, rc.Body, asAuthor(login))
			}
			ci.Message = fmt.Sprintf("%s\n\n<sub>(on GitHub commit %s, line %d)</sub>", body, short(commit), rc.OriginalLine)
			add(key, login, src, ps, rc.Path, ci)
			continue
		}
		if rc.SubjectType != "file" {
			if rc.Side == "LEFT" {
				ci.Side = "PARENT"
			}
			lastLen := c.lineLen(ctx, n, ps, rc.Path, line, ci.Side)
			if first != line {
				ci.Range = &gerrit.Range{StartLine: first, EndLine: line, EndCharacter: lastLen}
			} else {
				ci.Line = line
			}
			if ci.Side == "" {
				plain := ci.Message
				ci.Message, ci.FixSuggestions = fromSuggestion(ci.Message, rc.Path, first, line, lastLen)
				if ci.FixSuggestions != nil {
					// The fix is the author's exact code: from the raw
					// body, not the defused text (a decorator's @ would
					// get a joiner).
					if _, raw := fromSuggestion(rc.Body, rc.Path, first, line, lastLen); raw != nil {
						ci.FixSuggestions = raw
					}
				}
				add(key, login, src, ps, rc.Path, ci, plain)
				continue
			}
		}
		add(key, login, src, ps, rc.Path, ci)
	}
	for _, rv := range s.reviews {
		// Approvals and change requests count even without a body: they
		// become votes (and a note saying where they came from).
		vote := rv.State == "APPROVED" || rv.State == "CHANGES_REQUESTED"
		if (strings.TrimSpace(rv.Body) == "" && !vote) || c.mine(rv.User.Login) || ownMirror(s.reviewEdits, rv.ID, rv.User.Login, rv.Body) || m.byGitHub[ghKey(kindReviewBody, rv.ID)] != nil {
			continue
		}
		if rv.State != "COMMENTED" && !vote {
			continue
		}
		reviewed, known := s.shaToPS[rv.CommitID]
		// A review names the PR's head when it was submitted unless its
		// client says otherwise (GitHub's API, gh pr review): one pushed
		// moments before is not what was read (sixth audit). As for
		// comments and /submit, it counts only once on GitHub minSeen.
		early := known && !s.shown(rv.CommitID, rv.SubmittedAt)
		ps := reviewed
		if !known || early {
			ps = s.seen(rv.SubmittedAt)
		}
		body := rv.Body
		switch rv.State {
		case "APPROVED":
			body = "Approved on GitHub.\n\n" + body
		case "CHANGES_REQUESTED":
			body = "Requested changes on GitHub.\n\n" + body
		}
		if vote && !known {
			// GitHub showed code Gerrit does not have (say a push not
			// imported yet): a vote would land on code nobody reviewed.
			body = notCounted + " it was made on a commit that is not a patch set in Gerrit.\n\n" + body
		} else if vote && early {
			body = notCounted + " it was made on a commit that reached GitHub less than a minute before it. Review it again to count it.\n\n" + body
		}
		login := rv.User.Login
		if ps == 0 {
			ps, login = s.current, "" // nothing it could have seen: not as its author
		}
		if editedByOther(s.reviewEdits, rv.ID, login) {
			// Edited by someone else: not as the author, and no vote.
			login = ""
			if vote {
				body = notCounted + " someone other than its author edited it.\n\n" + body
			}
		}
		// Mirrored late (the bridge was busy, or down), it is older than
		// the reviewer's own vote in Gerrit since, which stands: an old
		// approval must not undo their veto (seventh audit).
		since := vote && known && !early && login != "" && asAuthor(login) &&
			s.votedSince(gerrit.AccountInfo{Username: authors[login]}, rv.SubmittedAt, anyCodeReview)
		if since {
			body = notCounted + " its author has voted in Gerrit since.\n\n" + body
		}
		// Where GitHub owns the branches, a Gerrit-born change's PR
		// opened as the bridge lets its owner approve it, and GitHub
		// counts that: theirs of their own change (eighteenth review). No
		// vote, and dismissStale dismisses it.
		own := rv.State == "APPROVED" && c.GitHubOwned && known && !early && !since && login != "" && asAuthor(login) &&
			s.ownChange(gerrit.AccountInfo{Username: authors[login]})
		if own {
			body = notCounted + " it approves its author's own change.\n\n" + body
		}
		if login != "" && c.bodyTooFresh(s, "review/"+strconv.FormatInt(rv.ID, 10), rv.SubmittedAt, rv.Body) {
			continue
		}
		f := false
		key := "review/" + strconv.FormatInt(rv.ID, 10)
		add(key, login, ghComment{kindReviewBody, rv.ID, rv.Body}, ps, gerrit.PatchSetLevel,
			gerrit.CommentInput{Message: gerritBody(rv.User.Login, rv.HTMLURL, body, asAuthor(login)), Unresolved: &f})
		if vote && known && !early && !since && !own && reviewed == s.current && login != "" {
			// Design §6.4: approve = Code-Review +2 (or the most the user
			// may give), request changes = -1. Only as the user (Run-As);
			// the bridge never votes on someone's behalf as itself.
			v := -1
			if rv.State == "APPROVED" {
				v = 2
			}
			if b := batches[batchKey(key, ps, login)]; b != nil { // nil: posted already
				b.labels = map[string]int{"Code-Review": v}
			}
		}
	}
	for _, ic := range s.ics {
		if c.mine(ic.User.Login) || ownMirror(s.edits, ic.ID, ic.User.Login, ic.Body) || m.byGitHub[ghKey(kindIssueComment, ic.ID)] != nil {
			continue
		}
		f := false
		login := ic.User.Login
		if editedByOther(s.edits, ic.ID, ic.User.Login) {
			login = "" // edited by someone else: not as the author
		}
		if login != "" && c.tooFresh(s, lastChanged(ic), ic.Body) {
			continue
		}
		ps := s.seen(ic.CreatedAt)
		if ps == 0 {
			ps, login = s.current, "" // nothing it could have seen: not as its author
		}
		add("issue/"+strconv.FormatInt(ic.ID, 10), login, ghComment{kindIssueComment, ic.ID, ic.Body}, ps, gerrit.PatchSetLevel,
			gerrit.CommentInput{Message: gerritBody(ic.User.Login, ic.HTMLURL, ic.Body, asAuthor(login)), Unresolved: &f})
	}
	if unknown != nil {
		return false, unknown
	}
	for _, k := range order {
		b := batches[k]
		if c.DryRun {
			c.Logger.Info("dry run: would mirror GitHub comments to Gerrit", "change", n, "pr", pr, "batch", k, "files", len(b.comments))
			continue
		}
		err := c.postBatch(ctx, n, b.login, b.author, b.ps, b.comments, b.plain, b.labels)
		var ge *gerrit.Error
		if errors.As(err, &ge) && (ge.Status == http.StatusBadRequest || ge.Status == http.StatusConflict || ge.Status == http.StatusRequestEntityTooLarge) {
			// Gerrit will never take it (a change's comment limits, say):
			// recorded as refused so it is not retried, and the rest of
			// the change still syncs. Otherwise anyone could stop a
			// change's sync, /submit and votes with one bad comment.
			c.Logger.Warn("Gerrit refused GitHub comments; not mirroring them", "change", n, "pr", pr, "batch", k, "err", err)
			for _, src := range b.srcs {
				m.add(state.Comment{GerritID: refusedID(src), GitHubID: src.id, Kind: src.kind, Origin: "github", BodyHash: hashString(src.body)})
			}
			continue
		}
		if err != nil {
			return true, fmt.Errorf("posting %s to change %d: %w", k, n, err)
		}
		c.Logger.Info("mirrored GitHub comments to Gerrit", "change", n, "pr", pr, "batch", k, "patch_set", b.ps)
	}
	return len(order) > 0 && !c.DryRun, nil
}

// batchKey names the batch of GitHub comments that key's source (a review,
// an issue comment) posts on patch set ps as login ("" for the bridge).
func batchKey(key string, ps int, login string) string {
	return key + "|" + strconv.Itoa(ps) + "|" + login
}

// refusedID stands in for the Gerrit comment of a GitHub comment Gerrit
// refused: no Gerrit comment has it, so nothing replies to or edits it.
func refusedID(src ghComment) string { return "refused:" + ghKey(src.kind, src.id) }

// maxGerritComment bounds what the bridge posts as one Gerrit comment,
// under Gerrit's change.commentSizeLimit (16 KiB by default).
const maxGerritComment = 12 << 10

// limitComment shortens body to maxGerritComment bytes (on a UTF-8
// boundary), saying where the rest is.
func limitComment(body, url string) string {
	if len(body) <= maxGerritComment {
		return body
	}
	cut := maxGerritComment
	for cut > 0 && !utf8.RuneStart(body[cut]) {
		cut--
	}
	return body[:cut] + fmt.Sprintf("\n\n[… too long for Gerrit; the rest is on [GitHub](%s)]", url)
}

// ghComment identifies a GitHub comment being mirrored.
type ghComment struct {
	kind string
	id   int64
	body string
}

// claim maps src to a Gerrit comment the bridge already posted for it and
// reports whether it found one. Comments posted as their author carry no
// link back to GitHub, so the Gerrit copy is recognised by what was
// posted: a bridge post (by the bridge, or tagged as a mirror by user),
// not mapped yet, at the same place, with the same text. Identical
// comments pair up oldest first. This is how a posted comment gets mapped
// on the next pass, and why a crash between posting and saving the map
// does not post it twice.
func (c *Comments) claim(s *commentSnapshot, m *commentMap, claimed map[string]bool, user string, src ghComment,
	ps int, path string, ci gerrit.CommentInput, plain ...string) bool {
	texts := []string{strings.TrimSpace(ci.Message), strings.TrimSpace(byBridgeFor(ci.Message))}
	for _, p := range plain {
		texts = append(texts, strings.TrimSpace(p), strings.TrimSpace(byBridgeFor(p)))
	}
	for i := range s.gerrit { // oldest first
		gc := &s.gerrit[i]
		if claimed[gc.ID] || m.byGerrit[gc.ID] != nil || !c.bridgePost(gc) || gc.PatchSet != ps || gc.Path != path ||
			gc.InReplyTo != ci.InReplyTo || gc.Line != ci.Line || !sameRange(gc.Range, ci.Range) || gc.Side != ci.Side ||
			!slices.Contains(texts, strings.TrimSpace(gc.Message)) {
			continue
		}
		if gc.Author.AccountID != c.BridgeAccount && (user == "" || !strings.EqualFold(gc.Author.Username, user)) {
			continue
		}
		claimed[gc.ID] = true
		m.add(state.Comment{GerritID: gc.ID, GitHubID: src.id, Kind: src.kind, Origin: "github", BodyHash: hashString(src.body)})
		return true
	}
	return false
}

func sameRange(a, b *gerrit.Range) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// lineLen is the length of a line, for a Gerrit range ending at its end.
func (c *Comments) lineLen(ctx context.Context, n, ps int, path string, line int, side string) int {
	rev := strconv.Itoa(ps)
	if side == "PARENT" {
		return 0 // whole lines; Gerrit accepts end_character 0 on the next line
	}
	content, err := c.Gerrit.FileContent(ctx, n, rev, path)
	if err != nil {
		return 0
	}
	lines := strings.Split(string(content), "\n")
	if line < 1 || line > len(lines) {
		return 0
	}
	return len(lines[line-1])
}

// --- approvals ---

// dismissStale dismisses GitHub approvals and change requests that Gerrit
// no longer agrees with (design §6.4): the reviewer's Code-Review vote is
// now the other way or gone, because they changed it in Gerrit, a new
// patch set reset it, or it was never cast (made on an older patch set).
// Only reviews already mirrored count, so a vote still on its way is not
// mistaken for a missing one; GitHub then shows what Gerrit counts.
func (c *Comments) dismissStale(ctx context.Context, n, pr int, s *commentSnapshot, m *commentMap) error {
	if c.Users == nil || c.GerritAs == nil {
		return nil // no votes are cast from GitHub
	}
	if c.GitHubOwned && s.pull != nil && s.pull.Merged {
		// Decided: where GitHub owns the branch, the merge's commit is
		// Gerrit's last patch set, with no votes, and dismissing what
		// merged it says only that. A PR closed unmerged is not: its
		// change may be restored, and a dismissal there still withdraws
		// the vote (twelfth review).
		return nil
	}
	// GitHub's review state per reviewer is their latest approval, change
	// request or dismissal; comments do not change it.
	latest := map[string]github.Review{}
	for _, rv := range s.reviews {
		switch rv.State {
		case "APPROVED", "CHANGES_REQUESTED", "DISMISSED":
			k := strings.ToLower(rv.User.Login)
			if cur, ok := latest[k]; !ok || !rv.SubmittedAt.Before(cur.SubmittedAt) {
				latest[k] = rv
			}
		}
	}
	var dismissals map[int64]github.Dismissal
	for _, login := range sortedStringKeys(latest) {
		rv := latest[login]
		mc := m.byGitHub[ghKey(kindReviewBody, rv.ID)]
		if c.mine(rv.User.Login) {
			continue
		}
		if rv.State == "DISMISSED" {
			// Mirrored or not: one dismissed while it was being mirrored
			// is never mapped, though its vote was cast (sixth audit).
			if err := c.dropDismissed(ctx, n, pr, rv, mc, s, &dismissals); err != nil {
				return err
			}
			if c.GitHubOwned {
				if err := c.reapprove(ctx, n, pr, rv, mc, s, m, &dismissals); err != nil {
					return err
				}
			}
			continue
		}
		if rv.State == "APPROVED" && c.GitHubOwned {
			// GitHub counts it, mirrored or not: one by whoever owns the
			// change or uploaded the PR head's code is theirs of their
			// own code, made through the bridge's authorship and pushes
			// (eighteenth review). Read on every sync: a later upload of
			// theirs makes an older approval their own too.
			dismissed, err := c.dismissOwn(ctx, n, pr, rv, s)
			if err != nil {
				return err
			}
			if dismissed {
				continue
			}
		}
		if mc == nil || strings.HasPrefix(mc.GerritID, "refused:") {
			continue // not mirrored, or Gerrit would not take it: nothing to disagree with
		}
		if gc := s.byID[mc.GerritID]; rv.State == "CHANGES_REQUESTED" && gc != nil && strings.Contains(gc.Message, notCounted) {
			// It cast no vote (made on a commit only just pushed, say):
			// dismissed for disagreeing with the reviewer's older +2,
			// their objection would be gone from both sides (seventh
			// audit). Gerrit has its text, saying it was not counted.
			continue
		}
		user, ok, err := c.Users.Lookup(ctx, rv.User)
		if err != nil {
			return err
		}
		if !ok {
			continue // never voted: the review is only text in Gerrit
		}
		v, voted := 0, false
		for _, a := range s.labels["Code-Review"].All {
			if strings.EqualFold(a.Username, user) && a.Value != 0 {
				v, voted = a.Value, true
			}
		}
		// An approval the bridge posted for a Gerrit +2 stands for a +2;
		// one cast from GitHub, for the positive vote it cast (tenth
		// audit: a +2 lowered to +1 left the approval standing).
		approves := 1
		if mc.Origin == "gerrit" {
			approves = 2
		}
		if (rv.State == "APPROVED" && v >= approves) || (rv.State == "CHANGES_REQUESTED" && v < 0) {
			continue
		}
		if rv.State == "CHANGES_REQUESTED" && c.GitHubOwned && !s.liftedSince(gerrit.AccountInfo{Username: user}, rv.SubmittedAt) {
			// Where GitHub owns the branches a change request is the
			// gate, and only its reviewer (or whoever may dismiss
			// reviews) lifts it: Gerrit not copying a -1 to a new patch
			// set, anyone's, is not theirs (nineteenth review). Only
			// their own later vote of 0 or more in Gerrit is.
			continue
		}
		now := "has no Code-Review vote"
		if voted {
			now = "is now Code-Review " + voteString(v)
		}
		msg := fmt.Sprintf("In [Gerrit](%s), @%s %s on patch set %d.",
			c.Gerrit.ChangeURL(c.Project, n), rv.User.Login, now, s.current)
		if c.DryRun {
			c.Logger.Info("dry run: would dismiss GitHub review", "change", n, "pr", pr, "review", rv.ID, "reason", now)
			continue
		}
		if err := c.GitHub.DismissReview(ctx, pr, rv.ID, msg); err != nil {
			return fmt.Errorf("dismissing review %d on #%d: %w", rv.ID, pr, err)
		}
		// As GitHub has it now, for the reviewer sync after (sixth review:
		// a change request lifted by a +2 asked its reviewer again).
		for i := range s.allReviews {
			if s.allReviews[i].ID == rv.ID {
				s.allReviews[i].State = "DISMISSED"
			}
		}
		c.Logger.Info("dismissed GitHub review Gerrit disagrees with", "change", n, "pr", pr, "review", rv.ID, "user", rv.User.Login, "state", rv.State, "gerrit", now)
	}
	return nil
}

// dismissOwn dismisses GitHub approval rv if it is its author's of their
// own change: they own it (ownChange). It reports whether it did.
func (c *Comments) dismissOwn(ctx context.Context, n, pr int, rv github.Review, s *commentSnapshot) (bool, error) {
	user, ok, err := c.Users.Lookup(ctx, rv.User)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	if !s.ownChange(gerrit.AccountInfo{Username: user}) {
		return false, nil
	}
	msg := fmt.Sprintf("@%s owns this change in [Gerrit](%s): an approval of one's own change is not a review.",
		rv.User.Login, c.Gerrit.ChangeURL(c.Project, n))
	if c.DryRun {
		c.Logger.Info("dry run: would dismiss an approval of its author's own code", "change", n, "pr", pr, "review", rv.ID, "user", rv.User.Login)
		return true, nil
	}
	err = c.GitHub.DismissReview(ctx, pr, rv.ID, msg)
	var ae *github.APIError
	if errors.As(err, &ae) && ae.Status >= 400 && ae.Status < 500 {
		// Refused (who may dismiss reviews is the repository's rule):
		// said, not a failure that stops the change's sync every pass
		// (nineteenth review).
		c.Logger.Warn("GitHub refused to dismiss an approval of its author's own code; it stands", "change", n, "pr", pr, "review", rv.ID, "user", rv.User.Login, "err", err)
		// Said once on the PR, not only in the log (twentieth review).
		marker := fmt.Sprintf("<!-- bridge:own-approval/%d -->", rv.ID)
		if slices.ContainsFunc(s.ics, func(ic github.IssueComment) bool {
			return c.byBridge(ic.User.Login) && strings.Contains(ic.Body, marker)
		}) {
			return true, nil
		}
		note := fmt.Sprintf("@%s owns this change in [Gerrit](%s), so their approval is not a review, but GitHub would not let the "+
			"bridge dismiss it. Someone who may dismiss reviews should.\n\n%s\n%s", rv.User.Login, c.Gerrit.ChangeURL(c.Project, n), noticeMarker, marker)
		if _, err := c.GitHub.CreateIssueComment(ctx, pr, note); err != nil {
			return false, err
		}
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("dismissing review %d on #%d: %w", rv.ID, pr, err)
	}
	c.Logger.Info("dismissed a GitHub approval of its author's own code", "change", n, "pr", pr, "review", rv.ID, "user", rv.User.Login)
	return true, nil
}

// stale reports whether dismissal d is GitHub's own, of an approval gone
// stale (dismiss stale approvals): on a push (naming its commit), or on
// the bridge's moving the PR's base (onto the branch, once the PR below
// merged: team1868 #204), which GitHub does as the bridge, with its
// message, or on GitHub's own automatic move of it (Retarget: as whoever
// merged the PR below, team1868 #210). Never one the bridge made itself,
// nor a person's.
func (c *Comments) stale(d github.Dismissal) bool {
	return d.Commit != "" || ((c.mine(d.By) || d.Retarget) && d.Message == github.BaseChanged)
}

// reapprove approves again, as its reviewer, GitHub approval rv that
// GitHub itself dismissed on a push or a base change (stale()) when Gerrit
// kept the reviewer's vote across that patch set (its copyCondition: a
// trivial rebase, say). Where GitHub owns the branches its approvals are
// the gate, and Gerrit's vote said nothing new to post: the PR was held
// back while Gerrit counted the approval. Only on the current patch set's
// commit, while it is the PR's head; only with the reviewer's own link;
// never their own change; once for each dismissed review, and only for
// one mirrored either way.
func (c *Comments) reapprove(ctx context.Context, n, pr int, rv github.Review, mc *state.Comment, s *commentSnapshot, m *commentMap, dismissals *map[int64]github.Dismissal) error {
	if s.pull == nil || s.pull.State == "closed" || s.pull.Merged {
		return nil
	}
	ps, sha := s.latestOnGitHub(s.current)
	if ps != s.current || sha == "" || s.pull.Head.SHA != sha {
		return nil
	}
	key := "reapproved:" + strconv.FormatInt(rv.ID, 10)
	if mc == nil || strings.HasPrefix(mc.GerritID, "refused:") || m.byGerrit[key] != nil {
		// Only one mirrored, either way: an approval that cast no vote is
		// not the reviewer's Gerrit vote.
		return nil
	}
	if *dismissals == nil {
		ds, err := c.GitHub.Dismissals(ctx, pr)
		if err != nil {
			return err
		}
		*dismissals = ds
	}
	if d, ok := (*dismissals)[rv.ID]; !ok || d.State != "approved" || !c.stale(d) {
		return nil // a person's or a bot's call, not a push's or a base change's
	}
	_, user, err := c.asUser(ctx, rv.User)
	if err != nil {
		return err
	}
	if user == "" || gerrit.AmbiguousUsername(user) {
		return nil
	}
	var vote *gerrit.ApprovalInfo
	for _, a := range s.labels["Code-Review"].All {
		if strings.EqualFold(a.Username, user) {
			vote = &a
		}
	}
	// As dismissStale reads agreement: one the bridge posted for a Gerrit
	// +2 stands for a +2; one cast from GitHub, for a positive vote.
	approves := 1
	if mc.Origin == "gerrit" {
		approves = 2
	}
	if vote == nil || vote.Value < approves {
		return nil
	}
	voter := vote.AccountInfo
	for _, msg := range s.messages { // named by username only: their own messages say who
		if voter.AccountID == 0 && strings.EqualFold(msg.Author.Username, user) {
			voter = msg.Author
		}
	}
	if voter.AccountID == 0 || s.ownChange(voter) {
		return nil
	}
	p, err := c.posterFor(ctx, s, voter.AccountID)
	if err != nil {
		return err
	}
	if p.api == nil || p.as.ID != rv.User.ID {
		return nil // only as them
	}
	for _, u := range s.pull.RequestedReviewers {
		if u.ID == rv.User.ID {
			// Asked to review again since: a review as them would end
			// that request, someone's doing.
			return nil
		}
	}
	why := "the push"
	if d := (*dismissals)[rv.ID]; d.Commit == "" {
		why = "the change of the PR's base"
	}
	body := fmt.Sprintf("In [Gerrit](%s), @%s's Code-Review %s carried over to patch set %d; GitHub dismissed the approval on %s.",
		c.Gerrit.ChangeURL(c.Project, n), rv.User.Login, voteString(vote.Value), ps, why)
	out, err := p.api.CreateReview(ctx, pr, github.NewReview{CommitID: sha, Event: "APPROVE", Body: body})
	var ae *github.APIError
	if errors.As(err, &ae) && ae.Status >= 400 && ae.Status < 500 && ae.Status != http.StatusConflict && ae.Status != http.StatusTooManyRequests && ae.RetryAfter == 0 {
		c.Logger.Info("GitHub refused approving again for a vote Gerrit kept", "change", n, "pr", pr, "github_login", rv.User.Login, "err", err)
		m.add(state.Comment{GerritID: key, Kind: kindRefused, Origin: "gerrit"})
		return nil
	}
	if err != nil {
		return err
	}
	m.add(state.Comment{GerritID: key, GitHubID: out.ID, Kind: kindReviewBody, Origin: mc.Origin, As: p.as.ID})
	c.Logger.Info("approved again on GitHub for a vote Gerrit kept across a push", "change", n, "pr", pr, "review", out.ID, "dismissed", rv.ID, "as", p.as.Login)
	return nil
}

// carryApprovals approves on GitHub, as its reviewer, a Gerrit +2 that
// Gerrit carried to the current patch set from the one it was cast on
// (its copyCondition: a trivial rebase), where GitHub owns the branches
// and its approvals are the gate. postVote posts a vote only on the
// commit it was cast on, while that is the PR's head, and reapprove only
// gives back an approval GitHub dismissed: a vote cast before the PR was
// made, or on a patch set never the PR's head, was never an approval, and
// held each PR of a stack climb back (team1868 #251: shivanip's +2 on
// patch set 1, carried over two rebases, the PR made at patch set 3).
//
// Only on the current patch set's commit, while it is the PR's head; only
// a vote that is the reviewer's own (not on their behalf), still theirs,
// not on their own change, with their own link; never over any review of
// theirs on the PR (theirs to give, or reapprove's), nor a pending request
// to them; once for each vote and commit.
func (c *Comments) carryApprovals(ctx context.Context, n, pr int, s *commentSnapshot, m *commentMap) error {
	if !c.GitHubOwned || c.Authors == nil || s.pull == nil || s.pull.State == "closed" || s.pull.Merged {
		return nil
	}
	ps, sha := s.latestOnGitHub(s.current)
	if ps != s.current || sha == "" || s.pull.Head.SHA != sha {
		return nil
	}
	for _, a := range s.labels["Code-Review"].All {
		if a.Value < 2 {
			continue
		}
		// The message that cast it: their latest Code-Review vote.
		var cast *gerrit.ChangeMessage
		for i := range s.messages {
			if msg := &s.messages[i]; sameAccount(a.AccountInfo, msg.Author) && votesCodeReview(msg.Message) {
				cast = msg
			}
		}
		if cast == nil || cast.RevisionNumber >= s.current || codeReviewVote(cast.Message) < 2 {
			continue // on the current patch set it is postVote's
		}
		// Still theirs: Gerrit's tally has it, and their latest vote cast it.
		if !c.ownMessage(*cast) || onBehalf(*cast) || s.ownChange(cast.Author) {
			continue
		}
		key := "carried:" + cast.ID + ":" + sha
		if m.byGerrit[key] != nil {
			continue
		}
		p, err := c.posterFor(ctx, s, cast.Author.AccountID)
		if err != nil {
			return err
		}
		if p.api == nil {
			continue // only as them
		}
		if slices.ContainsFunc(s.reviews, func(rv github.Review) bool {
			return rv.User.ID == p.as.ID && (rv.State == "APPROVED" || rv.State == "CHANGES_REQUESTED" || rv.State == "DISMISSED")
		}) || slices.ContainsFunc(s.pull.RequestedReviewers, func(u github.User) bool { return u.ID == p.as.ID }) {
			continue
		}
		if c.DryRun {
			c.Logger.Info("dry run: would approve on GitHub for a vote Gerrit carried over", "change", n, "pr", pr, "as", p.as.Login)
			continue
		}
		body := fmt.Sprintf("In [Gerrit](%s), @%s's Code-Review +2 on patch set %d carried over to patch set %d.",
			c.Gerrit.ChangeURL(c.Project, n), p.as.Login, cast.RevisionNumber, s.current)
		out, err := p.api.CreateReview(ctx, pr, github.NewReview{CommitID: sha, Event: "APPROVE", Body: body})
		var ae *github.APIError
		if errors.As(err, &ae) && ae.Status >= 400 && ae.Status < 500 && ae.Status != http.StatusUnauthorized && ae.Status != http.StatusConflict &&
			ae.Status != http.StatusTooManyRequests && ae.RetryAfter == 0 {
			c.Logger.Info("GitHub refused approving for a vote Gerrit carried over", "change", n, "pr", pr, "github_login", p.as.Login, "err", err)
			m.add(state.Comment{GerritID: key, Kind: kindRefused, Origin: "gerrit"})
			continue
		}
		if err != nil {
			return err
		}
		m.add(state.Comment{GerritID: key, GitHubID: out.ID, Kind: kindReviewBody, Origin: "gerrit", As: p.as.ID})
		c.Logger.Info("approved on GitHub for a vote Gerrit carried over", "change", n, "pr", pr, "review", out.ID, "as", p.as.Login)
	}
	return nil
}

// dropDismissed withdraws the Code-Review vote a GitHub approval cast once
// someone (a person, not GitHub, a bot or the bridge) dismisses that
// approval on GitHub (the owner's call, 2026-10-19): the reviewer's
// positive vote on the current patch set is reset to 0, as them, unless
// they voted for it again in Gerrit since. Gerrit dates a vote it copies
// to a new patch set by that patch set, so whether they did is read from
// their own change messages, which are never copied (sixth audit). Where
// the bridge cannot withdraw it, it says so on the change and the PR.
// mc is the review's mirror, if mapped.
func (c *Comments) dropDismissed(ctx context.Context, n, pr int, rv github.Review, mc *state.Comment, s *commentSnapshot, dismissals *map[int64]github.Dismissal) error {
	g, user, err := c.asUser(ctx, rv.User)
	if err != nil {
		return err
	}
	if gerrit.AmbiguousUsername(user) {
		user = ""
	}
	reviewer := gerrit.AccountInfo{Username: user}
	if user == "" {
		// The login no longer maps to the account its review was
		// mirrored as (renamed, deactivated): the vote is still theirs.
		gc := (*gerrit.CommentInfo)(nil)
		if mc != nil {
			gc = s.byID[mc.GerritID]
		}
		if gc == nil || gc.Author.AccountID == c.BridgeAccount {
			return nil // never voted
		}
		reviewer = gc.Author
	}
	var vote *gerrit.ApprovalInfo
	for _, a := range s.labels["Code-Review"].All {
		if sameAccount(a.AccountInfo, reviewer) && a.Value > 0 {
			vote = &a
		}
	}
	if vote == nil {
		return nil
	}
	if !s.mirroredVoteSince(reviewer, rv.SubmittedAt) {
		// The approval cast no vote (not counted): the reviewer's vote is
		// one they gave in Gerrit, theirs alone (ninth audit).
		return nil
	}
	if *dismissals == nil {
		ds, err := c.GitHub.Dismissals(ctx, pr)
		if err != nil {
			return err
		}
		*dismissals = ds
	}
	d, ok := (*dismissals)[rv.ID]
	if !ok || d.State != "approved" || d.Bot || d.Commit != "" || d.Retarget || (d.By != "" && c.mine(d.By)) {
		// Not a person's call (§6.4: GitHub's own stale-approval
		// dismissals, on a push, leave the vote to Gerrit's copyCondition;
		// the bridge's dismiss only votes already gone; nor GitHub's on
		// its automatic change of the PR's base, as whoever merged the PR
		// below, team1868 #210). Nobody named is a deleted account:
		// still a person's.
		return nil
	}
	if s.votedSince(reviewer, d.At, positiveCodeReview) {
		return nil // voted again since
	}
	// Read again just before acting: the reviewer may have vetoed since
	// the snapshot, while every page of the PR's issue events, which
	// anyone can pad, was read (seventh audit). Gerrit has no
	// compare-and-set for votes; this keeps the window short.
	now, err := c.Gerrit.GetChange(ctx, n, "DETAILED_LABELS", "DETAILED_ACCOUNTS")
	if err != nil {
		return err
	}
	vote = nil
	for _, a := range now.Labels["Code-Review"].All {
		if sameAccount(a.AccountInfo, reviewer) && a.Value > 0 {
			vote = &a
		}
	}
	if vote == nil {
		return nil
	}
	by := "@" + d.By
	if d.By == "" {
		by = "A deleted GitHub account"
	}
	if c.DryRun {
		c.Logger.Info("dry run: would withdraw a dismissed approval's vote", "change", n, "pr", pr, "review", rv.ID, "user", user)
		return nil
	}
	if user == "" {
		return c.cannotWithdraw(ctx, n, pr, rv, s, vote, by, "the bridge no longer knows @"+rv.User.Login+"'s Gerrit account")
	}
	msg := fmt.Sprintf("Code-Review %s withdrawn: %s dismissed this approval on GitHub.", voteString(vote.Value), by)
	err = g.SetReview(ctx, n, strconv.Itoa(s.current), gerrit.ReviewInput{Message: forGerrit(msg), Tag: mirrorTag, Labels: map[string]int{"Code-Review": 0}})
	var ge *gerrit.Error
	if errors.As(err, &ge) && ge.Status < 500 {
		// Over the change's message limits, say, which anyone can fill
		// up (sixth audit): deleting the vote, which Gerrit still takes.
		c.Logger.Warn("Gerrit refused to reset a dismissed approval's vote; deleting it", "change", n, "user", user, "err", err)
		err = g.DeleteVote(ctx, n, "self", "Code-Review")
	}
	if errors.As(err, &ge) && ge.Status < 500 {
		c.Logger.Warn("Gerrit refused to withdraw a dismissed approval's vote", "change", n, "user", user, "err", err)
		return c.cannotWithdraw(ctx, n, pr, rv, s, vote, by, "Gerrit refused")
	}
	if err != nil {
		return fmt.Errorf("withdrawing %s's vote on change %d: %w", user, n, err)
	}
	c.Logger.Info("withdrew the vote of an approval dismissed on GitHub", "change", n, "pr", pr, "review", rv.ID, "user", user, "dismissed_by", d.By)
	return nil
}

// sameAccount reports whether a and b are one Gerrit account: by id, if
// both say, else by username.
func sameAccount(a, b gerrit.AccountInfo) bool {
	if a.AccountID != 0 && b.AccountID != 0 {
		return a.AccountID == b.AccountID
	}
	return a.Username != "" && strings.EqualFold(a.Username, b.Username)
}

// notCounted begins the Gerrit text of a review that cast no vote.
const notCounted = "Not counted as a vote:"

// positiveCodeReview matches the change message Gerrit writes when
// someone votes Code-Review up ("Patch Set 3: Code-Review+2", with any
// other labels); anyCodeReview when they vote it at all, reset it
// ("-Code-Review") or remove it.
var (
	positiveCodeReview = regexp.MustCompile(`\APatch Set \d+:(?: [^ \n]+)*? Code-Review\+[1-9]`)
	liftsCodeReview    = regexp.MustCompile(`\APatch Set \d+:(?: [^ \n]+)*? (?:Code-Review\+[1-9]|-Code-Review)`)
	anyCodeReview      = regexp.MustCompile(`\A(?:Patch Set \d+:(?: [^ \n]+)*? (?:Code-Review[+-]\d|-Code-Review)|Removed Code-Review[+-]?\d)`)
)

// votedSince reports whether reviewer voted Code-Review in Gerrit after
// t themselves, not through the bridge, as re matches the message.
func (s *commentSnapshot) votedSince(reviewer gerrit.AccountInfo, t time.Time, re *regexp.Regexp) bool {
	for _, m := range s.messages {
		at, err := time.Parse("2006-01-02 15:04:05.999999999", m.Date)
		if err == nil && at.After(t) && sameAccount(m.Author, reviewer) && !isBridgeTag(m.Tag) && re.MatchString(m.Message) {
			return true
		}
	}
	return false
}

// liftedSince reports whether reviewer, themselves, voted Code-Review 0
// or more in Gerrit after t: not through the bridge, nor posted on their
// behalf (twentieth review: carol's on_behalf_of vote as bob lifted his
// GitHub change request).
func (s *commentSnapshot) liftedSince(reviewer gerrit.AccountInfo, t time.Time) bool {
	for _, m := range s.messages {
		at, err := time.Parse("2006-01-02 15:04:05.999999999", m.Date)
		if err == nil && at.After(t) && sameAccount(m.Author, reviewer) && !onBehalf(m) && !isBridgeTag(m.Tag) && liftsCodeReview.MatchString(m.Message) {
			return true
		}
	}
	return false
}

// mirroredVoteSince reports whether the bridge cast a positive
// Code-Review as reviewer since t: a GitHub approval's vote.
func (s *commentSnapshot) mirroredVoteSince(reviewer gerrit.AccountInfo, t time.Time) bool {
	for _, m := range s.messages {
		at, err := time.Parse("2006-01-02 15:04:05.999999999", m.Date)
		if err == nil && !at.Before(t) && sameAccount(m.Author, reviewer) && m.Tag == mirrorTag && positiveCodeReview.MatchString(m.Message) {
			return true
		}
	}
	return false
}

// cannotWithdraw says, once, on change n and its PR, that the vote of
// dismissed review rv still stands, and why: whoever submits must know.
// Gerrit refusing the message (the change's limits, again) stops nothing
// else.
func (c *Comments) cannotWithdraw(ctx context.Context, n, pr int, rv github.Review, s *commentSnapshot, vote *gerrit.ApprovalInfo, by, why string) error {
	// Said once on each side, as only the bridge can say it: anyone's
	// text the bridge mirrors is posted by its accounts too, so a marker
	// that text could carry would keep the notice from being posted
	// (seventh audit). On GitHub, a bridge marker, which mirrored text
	// cannot carry (forGitHub), in a comment nobody else edited; in
	// Gerrit, a tag nothing mirrored has.
	marker := fmt.Sprintf("(GitHub review %d)", rv.ID)
	ghMarker := fmt.Sprintf("<!-- bridge:withdraw/%d -->", rv.ID)
	msg := fmt.Sprintf("%s dismissed @%s's approval on GitHub, but the bridge could not withdraw its Code-Review %s in Gerrit: %s. Remove the vote in Gerrit if it should not count. %s",
		by, rv.User.Login, voteString(vote.Value), why, marker)
	if !slices.ContainsFunc(s.ics, func(ic github.IssueComment) bool {
		return c.mine(ic.User.Login) && !editedByOther(s.edits, ic.ID, ic.User.Login) && strings.Contains(ic.Body, ghMarker)
	}) {
		if _, err := c.GitHub.CreateIssueComment(ctx, pr, forGitHub(msg)+"\n\n"+noticeMarker+"\n"+ghMarker); err != nil {
			return err
		}
	}
	if slices.ContainsFunc(s.messages, func(m gerrit.ChangeMessage) bool {
		return m.Author.AccountID == c.BridgeAccount && m.Tag == withdrawTag && strings.Contains(m.Message, marker)
	}) {
		return nil
	}
	err := c.Gerrit.SetReview(ctx, n, strconv.Itoa(s.current), gerrit.ReviewInput{Message: forGerrit(msg), Tag: withdrawTag})
	var ge *gerrit.Error
	if errors.As(err, &ge) && ge.Status < 500 {
		c.Logger.Warn("Gerrit refused a notice", "change", n, "err", err)
		return nil
	}
	return err
}

// --- resolution ---

// edited reports whether a GitHub comment was changed after it was posted.
// editedByOther reports whether comment id was last edited by someone
// other than its author (edits from GitHub.Edits).
func editedByOther(edits map[int64]string, id int64, author string) bool {
	editor, ok := edits[id]
	return ok && !strings.EqualFold(editor, author)
}

// gerritResolved is whether a Gerrit thread is resolved: the unresolved
// flag of its latest comment.
func gerritResolved(s *commentSnapshot, root string) bool {
	children := map[string][]*gerrit.CommentInfo{}
	for i := range s.gerrit {
		gc := &s.gerrit[i]
		if gc.InReplyTo != "" {
			children[gc.InReplyTo] = append(children[gc.InReplyTo], gc)
		}
	}
	last := s.byID[root]
	queue := []string{root}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		for _, ch := range children[id] {
			if ch.Updated > last.Updated || (ch.Updated == last.Updated && ch.ID > last.ID) {
				last = ch
			}
			queue = append(queue, ch.ID)
		}
	}
	return !last.Unresolved
}

// syncResolution mirrors thread resolutions, reporting whether it did any.
func (c *Comments) syncResolution(ctx context.Context, n, pr int, s *commentSnapshot, threads map[string]*state.Thread) (bool, error) {
	changed := false
	ghResolved := map[string]bool{}
	resolver := map[string]github.User{} // thread -> who resolved it
	for _, t := range s.threads {
		ghResolved[t.ID] = t.IsResolved
		resolver[t.ID] = t.ResolvedBy
	}
	roots := make([]string, 0, len(threads))
	for r := range threads {
		roots = append(roots, r)
	}
	slices.Sort(roots)
	for _, root := range roots {
		t := threads[root]
		if t.GitHubThread == "" || s.byID[root] == nil {
			continue
		}
		gr := gerritResolved(s, root)
		hr := ghResolved[t.GitHubThread]
		switch {
		case gr == hr:
			t.Resolved = gr
		case gr != t.Resolved:
			// Gerrit changed (or both did: Gerrit wins).
			last := lastInThread(s, root)
			as, err := c.resolveAs(ctx, n, s, last, t.GitHubThread, gr)
			var nr *notResolvable
			if errors.As(err, &nr) {
				// GitHub keeps it open: so does Gerrit, saying why.
				if err := c.keptOpen(ctx, n, last, nr.why); err != nil {
					return changed, err
				}
				c.Logger.Info("not resolving a GitHub thread for someone GitHub would not let", "change", n, "pr", pr, "thread", root, "why", nr.why)
				t.Resolved, changed = false, true
				continue
			}
			if err != nil {
				return changed, err
			}
			c.Logger.Info("mirrored Gerrit resolution to GitHub", "change", n, "pr", pr, "thread", root, "resolved", gr, "as", as)
			t.Resolved, changed = gr, true
		default:
			// GitHub changed.
			last := lastInThread(s, root)
			unresolved := !hr
			msg := "Resolved on GitHub."
			if !hr {
				msg = "Unresolved on GitHub."
			}
			_, user, err := c.asUser(ctx, resolver[t.GitHubThread])
			if err != nil {
				return changed, err
			}
			err = c.setReviewAs(ctx, resolver[t.GitHubThread].Login, user, n, strconv.Itoa(last.PatchSet), gerrit.ReviewInput{
				Comments: map[string][]gerrit.CommentInput{last.Path: {{
					InReplyTo: last.ID, Line: last.Line, Range: last.Range, Side: last.Side,
					Message: msg, Unresolved: &unresolved,
				}}},
			})
			if err != nil {
				return changed, err
			}
			c.Logger.Info("mirrored GitHub resolution to Gerrit", "change", n, "pr", pr, "thread", root, "resolved", hr)
			t.Resolved, changed = hr, true
		}
	}
	return changed, nil
}

// resolveAs resolves (or unresolves) GitHub thread as whoever did in
// Gerrit, the author of its last comment there, if they linked their
// GitHub account; as the bridge if not, or if GitHub will not let them
// (resolving takes write access, or authoring the PR or thread). It
// returns the GitHub login it did it as, "" for the bridge.
func (c *Comments) resolveAs(ctx context.Context, n int, s *commentSnapshot, last *gerrit.CommentInfo, thread string, resolved bool) (string, error) {
	if c.bridgePost(last) {
		if !c.GitHubOwned || !resolved {
			// The bridge's own copy of a GitHub comment, posted as its
			// author: they resolved nothing in Gerrit (tenth audit).
			return "", c.GitHub.SetThreadResolved(ctx, thread, resolved)
		}
		// Where GitHub owns the branches the bridge's own post (a
		// copy, an edit's note, which carries Gerrit's state) resolves
		// nothing for anyone (nineteenth review): the resolver is whoever
		// last wrote in the thread themselves, if they resolved it.
		last = lastOwnInThread(c, s, threadRoot(s, last.ID))
		if last == nil || last.Unresolved {
			return "", &notResolvable{"nobody resolved it in Gerrit but the bridge"}
		}
	}
	// One posted on their behalf resolves as the bridge (seventeenth
	// review).
	p, err := c.posterFor(ctx, s, s.poster(last))
	if err != nil {
		return "", err
	}
	// Where GitHub owns the branches, resolving a conversation can be a
	// merge gate, and nobody gets more through Gerrit than they have on
	// GitHub (design §3.1): a thread is resolved there only by its
	// resolver, never by the bridge for them (eighteenth review).
	// Unresolving one only holds the PR back, so the bridge may.
	gate := c.GitHubOwned && resolved
	who := p.as.Login
	if p.api == nil {
		who = last.Author.Name
		if who == "" {
			who = last.Author.Username
		}
	}
	if p.api != nil {
		err := p.api.SetThreadResolved(ctx, thread, resolved)
		var ae *github.APIError
		var ge *github.GraphQLError
		switch {
		case err == nil:
			return p.as.Login, nil
		case errors.As(err, &ae) && (ae.Status == http.StatusUnauthorized || ae.Status == http.StatusForbidden || ae.Status == http.StatusNotFound):
			c.Logger.Warn("GitHub refused a linked user's token; posting as the bridge", "change", n, "github_login", p.as.Login, "err", err)
			if gate {
				return "", &notResolvable{"GitHub refused " + who + "'s linked token"}
			}
			p.api = nil
		case errors.As(err, &ge):
			if gate {
				return "", &notResolvable{"GitHub does not let " + who + " resolve it"}
			}
			c.Logger.Info("GitHub would not let a linked user resolve a thread; the bridge does", "change", n, "github_login", p.as.Login, "err", err)
		default:
			return "", err
		}
	} else if gate {
		why := who + " has no linked GitHub account"
		if s.poster(last) == 0 {
			why = "it was resolved on " + who + "'s behalf"
		}
		return "", &notResolvable{why}
	}
	return "", c.GitHub.SetThreadResolved(ctx, thread, resolved)
}

// notResolvable is a Gerrit resolution GitHub keeps open: why says why.
type notResolvable struct{ why string }

func (e *notResolvable) Error() string { return "not resolvable on GitHub: " + e.why }

// keptOpen replies in Gerrit thread last as the bridge, unresolving it:
// GitHub keeps it open, and why.
func (c *Comments) keptOpen(ctx context.Context, n int, last *gerrit.CommentInfo, why string) error {
	t := true
	err := c.Gerrit.SetReview(ctx, n, strconv.Itoa(last.PatchSet), gerrit.ReviewInput{
		Tag: commentTag,
		Comments: map[string][]gerrit.CommentInput{last.Path: {{
			InReplyTo: last.ID, Line: last.Line, Range: last.Range, Side: last.Side,
			Message:    forGerrit("Not resolved on GitHub: " + why + ". Someone GitHub lets resolve threads can resolve it there."),
			Unresolved: &t,
		}}},
	})
	var ge *gerrit.Error
	if errors.As(err, &ge) && ge.Status < 500 {
		c.Logger.Warn("Gerrit refused a notice", "change", n, "err", err)
		return nil
	}
	return err
}

// lastOwnInThread is the last comment in root's thread that is not the
// bridge's own post, if any.
func lastOwnInThread(c *Comments, s *commentSnapshot, root string) *gerrit.CommentInfo {
	var last *gerrit.CommentInfo
	if gc := s.byID[root]; gc != nil && !c.bridgePost(gc) {
		last = gc
	}
	inThread := map[string]bool{root: true}
	for i := range s.gerrit { // sorted by time, so parents come first
		gc := &s.gerrit[i]
		if inThread[gc.InReplyTo] {
			inThread[gc.ID] = true
			if !c.bridgePost(gc) {
				last = gc
			}
		}
	}
	return last
}

func lastInThread(s *commentSnapshot, root string) *gerrit.CommentInfo {
	last := s.byID[root]
	inThread := map[string]bool{root: true}
	for i := range s.gerrit { // sorted by time, so parents come first
		gc := &s.gerrit[i]
		if inThread[gc.InReplyTo] {
			inThread[gc.ID] = true
			last = gc
		}
	}
	return last
}

// updateStateFn loads, mutates and saves change n's state, retrying once
// on a concurrent write.
func updateStateFn(ctx context.Context, store *state.Store, n int, msg string, f func(*state.Change)) error {
	for try := 0; ; try++ {
		st, err := store.Load(ctx, n)
		if err != nil {
			return err
		}
		f(st)
		err = store.Save(ctx, n, st, msg)
		if errors.Is(err, state.ErrConflict) && try == 0 {
			continue
		}
		return err
	}
}

var (
	// "Patch Set 3: Code-Review+2 Verified-1" (or "Patch Set 3:") header.
	messageHeader = regexp.MustCompile(`^Patch Set \d+:[^\n]*\n*`)
	// "(2 comments)" summary, which Gerrit adds when inline comments
	// (mirrored separately) came with the reply.
	commentCount = regexp.MustCompile(`(?m)^\(\d+ (inline )?comments?\)\s*$`)
)

// messageText is the human-written part of a change message, or "" if the
// message should not be mirrored: Gerrit's own messages, the bridge's,
// CI's, and messages that only carried votes or inline comments.
func (c *Comments) messageText(msg gerrit.ChangeMessage) string {
	if !c.ownMessage(msg) {
		return ""
	}
	text := messageHeader.ReplaceAllString(msg.Message, "")
	text = commentCount.ReplaceAllString(text, "")
	return strings.TrimSpace(text)
}

var inlineCount = regexp.MustCompile(`\(\d+ (inline )?comments?\)`)

// voteToken is one vote in a change message header: "Code-Review+2", or
// "-Code-Review" for a removed vote.
var voteToken = regexp.MustCompile(`^(-?)([A-Za-z][A-Za-z0-9-]*?)([+-]\d+)?$`)

// messageVotes renders the votes in a change message's "Patch Set N: ..."
// header ("Code-Review +2, Verified removed"), or "" if it has none.
func messageVotes(message string) string {
	header := messageHeader.FindString(message)
	if header == "" {
		return ""
	}
	_, rest, _ := strings.Cut(strings.TrimSpace(header), ":")
	rest = inlineCount.ReplaceAllString(rest, "")
	var votes []string
	for _, tok := range strings.Fields(rest) {
		m := voteToken.FindStringSubmatch(tok)
		switch {
		case m == nil:
			return "" // not a votes-only header
		case m[1] == "-" && m[3] == "":
			votes = append(votes, m[2]+" removed")
		case m[1] == "" && m[3] != "":
			if m[3] == "+0" || m[3] == "-0" {
				votes = append(votes, m[2]+" removed")
			} else {
				votes = append(votes, m[2]+" "+m[3])
			}
		default:
			return ""
		}
	}
	return strings.Join(votes, ", ")
}

func (c *Comments) messageURL(n int, msg gerrit.ChangeMessage) string {
	return fmt.Sprintf("%s#message-%s", c.Gerrit.ChangeURL(c.Project, n), msg.ID)
}

// --- suggestions (design §8) ---

var suggestionOpen = regexp.MustCompile("(?m)^(```+)suggestion[^\n]*\n")

// toSuggestion renders a Gerrit fix suggestion as a GitHub suggestion
// block, and the lines it must be anchored on. Only a single replacement in
// the commented file, on the revision side, converts.
func (c *Comments) toSuggestion(ctx context.Context, n int, gc *gerrit.CommentInfo) (string, int, int, bool) {
	if len(gc.FixSuggestions) == 0 || gc.Side == "PARENT" {
		return "", 0, 0, false
	}
	reps := gc.FixSuggestions[0].Replacements
	if len(reps) != 1 || reps[0].Path != gc.Path {
		return "", 0, 0, false
	}
	content, err := c.Gerrit.FileContent(ctx, n, strconv.Itoa(gc.PatchSet), gc.Path)
	if err != nil {
		return "", 0, 0, false
	}
	text, first, last, ok := applyReplacement(strings.Split(string(content), "\n"), reps[0])
	if !ok {
		return "", 0, 0, false
	}
	f := suggestionFence(text)
	return f + "suggestion\n" + text + f, first, last, true
}

// applyReplacement returns the new text of the whole lines a replacement
// touches (ending in a newline unless empty), and those lines.
func applyReplacement(lines []string, r gerrit.FixReplacement) (string, int, int, bool) {
	rg := r.Range
	first, last := rg.StartLine, rg.EndLine
	wholeLines := rg.EndCharacter == 0 && last > first
	if wholeLines {
		last-- // ends at the start of EndLine
	}
	if first < 1 || last < first || last > len(lines) || rg.StartCharacter > len(lines[first-1]) {
		return "", 0, 0, false
	}
	prefix := lines[first-1][:rg.StartCharacter]
	suffix := ""
	if !wholeLines {
		if rg.EndCharacter > len(lines[last-1]) {
			return "", 0, 0, false
		}
		suffix = lines[last-1][rg.EndCharacter:]
	}
	text := prefix + r.Replacement + suffix
	if wholeLines {
		text = strings.TrimSuffix(text, "\n")
	}
	if text != "" {
		text += "\n"
	}
	return text, first, last, true
}

// fromSuggestion turns a GitHub suggestion block into a Gerrit fix on
// lines first..last of path, returning the message without the block.
func fromSuggestion(body, path string, first, last, lastLen int) (string, []gerrit.FixSuggestion) {
	om := suggestionOpen.FindStringSubmatchIndex(body)
	if om == nil || first < 1 || last < first {
		return body, nil
	}
	fence := body[om[2]:om[3]]
	end := strings.Index(body[om[1]:], fence)
	if end < 0 {
		return body, nil
	}
	end += om[1]
	replacement := strings.TrimSuffix(body[om[1]:end], "\n")
	msg := strings.TrimSpace(body[:om[0]] + "_(Suggested change attached: use Apply fix.)_" + body[end+len(fence):])
	return msg, []gerrit.FixSuggestion{{
		Description: "Suggested on GitHub",
		Replacements: []gerrit.FixReplacement{{
			Path:        path,
			Range:       gerrit.Range{StartLine: first, EndLine: last, EndCharacter: lastLen},
			Replacement: replacement,
		}},
	}}
}

// portFromGitHub maps lines of path in GitHub commit commit to the first
// recorded revision whose GitHub head contains commit.
func (c *Comments) portFromGitHub(ctx context.Context, s *commentSnapshot, commit, path string, first, last int) (int, int, int, bool) {
	for _, r := range s.revisions {
		if r.GitHubSHA == "" {
			continue
		}
		if ok, err := c.GitHub.IsAncestor(ctx, commit, r.GitHubSHA); err != nil || !ok {
			continue
		}
		oldC, err1 := c.GitHub.FileAt(ctx, commit, path)
		newC, err2 := c.GitHub.FileAt(ctx, r.GitHubSHA, path)
		if err1 != nil || err2 != nil {
			return 0, 0, 0, false
		}
		f, l, ok := anchor.NewMap(anchor.Lines(string(oldC)), anchor.Lines(string(newC))).Range(first, last)
		if !ok {
			return 0, 0, 0, false
		}
		return r.PatchSet, f, l, true
	}
	return 0, 0, 0, false
}

// --- edits (design §8) ---

// githubBody returns a GitHub comment's current body, author and URL.
func (s *commentSnapshot) githubBody(kind string, id int64) (body, login, url string, ok bool) {
	switch kind {
	case kindReviewComment:
		if rc := s.rcByID[id]; rc != nil {
			return rc.Body, rc.User.Login, rc.HTMLURL, true
		}
	case kindIssueComment:
		for _, ic := range s.ics {
			if ic.ID == id {
				return ic.Body, ic.User.Login, ic.HTMLURL, true
			}
		}
	case kindReviewBody:
		for _, rv := range s.reviews {
			if rv.ID == id {
				return rv.Body, rv.User.Login, rv.HTMLURL, true
			}
		}
	}
	return "", "", "", false
}

// mirrorEdits mirrors comments edited since they were mirrored.
//
// GitHub -> Gerrit: published Gerrit comments are immutable, so an edit
// becomes a reply in the same thread with the new text. The reply links
// the PR, not the comment, so it is never taken for a mirror of a new
// GitHub comment. Deleted GitHub comments are left alone.
//
// Gerrit -> GitHub: Gerrit comments only change when an administrator
// deletes their content; the bridge's GitHub copy is updated to match.
//
// BodyHash in comments.json is the hash of the source side's text as last
// mirrored.
func (c *Comments) mirrorEdits(ctx context.Context, n, pr int, s *commentSnapshot, m *commentMap) (bool, error) {
	posted := false
	for _, k := range sortedStringKeys(m.byGitHub) {
		mc := m.byGitHub[k]
		gc := s.byID[mc.GerritID]
		body, login, url, ok := s.githubBody(mc.Kind, mc.GitHubID)
		if ok && gc == nil && mc.Origin == "gerrit" {
			// A change message's copy (a PR comment, or a vote's
			// review), as its author's or the bot's: like any other copy,
			// put back if someone else edited it (tenth audit).
			if err := c.restoreMessageCopy(ctx, n, pr, s, mc, login); err != nil {
				return posted, err
			}
			continue
		}
		if !ok || gc == nil {
			continue
		}
		switch mc.Origin {
		case "github":
			h := hashString(body)
			if mc.BodyHash == h {
				continue
			}
			if mc.BodyHash == "" {
				mc.BodyHash = h // first sight
				continue
			}
			if c.DryRun {
				c.Logger.Info("dry run: would mirror GitHub edit to Gerrit", "change", n, "github_id", mc.GitHubID)
				continue
			}
			prURL, _, _ := strings.Cut(url, "#")
			f := false
			ci := gerrit.CommentInput{
				InReplyTo: gc.ID, Line: gc.Line, Range: gc.Range, Side: gc.Side,
				Message:    fmt.Sprintf("**@%s**'s comment was edited on GitHub ([GitHub](%s)):\n\n%s", login, prURL, forGerrit(limitComment(strings.TrimSpace(noAttachments(body, url)), url))),
				Unresolved: &f,
			}
			if mc.Kind == kindReviewComment {
				unresolved := !gerritResolved(s, threadRoot(s, gc.ID))
				ci.Unresolved = &unresolved
			}
			// As the bridge: anyone with write access can edit a comment,
			// and GitHub does not say who did.
			err := c.Gerrit.SetReview(ctx, n, strconv.Itoa(gc.PatchSet), gerrit.ReviewInput{
				Tag:      commentTag,
				Comments: map[string][]gerrit.CommentInput{gc.Path: {ci}},
			})
			var ge *gerrit.Error
			if errors.As(err, &ge) && (ge.Status == http.StatusBadRequest || ge.Status == http.StatusConflict || ge.Status == http.StatusRequestEntityTooLarge) {
				// As for new comments: one Gerrit will not take must not
				// stop the change's sync.
				c.Logger.Warn("Gerrit refused a GitHub edit; not mirroring it", "change", n, "github_id", mc.GitHubID, "err", err)
				mc.BodyHash = h
				continue
			}
			if err != nil {
				return posted, err
			}
			c.Logger.Info("mirrored GitHub edit to Gerrit", "change", n, "pr", pr, "github_id", mc.GitHubID)
			mc.BodyHash = h
			posted = true
		case "gerrit":
			if editor, ok := s.edits[mc.GitHubID]; ok && !c.byBridge(editor) && !(mc.As != 0 && strings.EqualFold(editor, login)) {
				// The GitHub copy of a Gerrit comment was edited on
				// GitHub by someone other than whoever it was posted as:
				// Gerrit comments only change in Gerrit, so put it back
				// (text and marker). One posted as its author is theirs
				// on GitHub too, to edit.
				if c.DryRun {
					c.Logger.Info("dry run: would restore edited copy of a Gerrit comment", "change", n, "github_id", mc.GitHubID, "editor", editor)
					continue
				}
				a := c.anchorFor(ctx, n, s, gc)
				nb := c.ghBody(n, gc, s, strings.TrimSpace(a.note+
					"\n\n<sub>(Restored by the bridge: this mirrors a Gerrit comment, which can only change in Gerrit.)</sub>"), a.suggestion, mc.As)
				if err := c.updateGitHub(ctx, mc, nb); err != nil {
					return posted, err
				}
				c.Logger.Warn("restored a Gerrit comment's GitHub copy edited on GitHub", "change", n, "pr", pr, "github_id", mc.GitHubID, "editor", editor)
				mc.BodyHash = hashString(gc.Message)
				continue
			}
			h := hashString(gc.Message)
			if mc.BodyHash == h {
				continue
			}
			if mc.BodyHash == "" || mc.BodyHash == hashString(body) {
				mc.BodyHash = h
				continue
			}
			if c.DryRun {
				continue
			}
			nb := c.ghBody(n, gc, s, "<sub>(Changed in Gerrit.)</sub>", "", mc.As)
			if err := c.updateGitHub(ctx, mc, nb); err != nil {
				return posted, err
			}
			mc.BodyHash = h
		}
	}
	return posted, nil
}

// restoreMessageCopy puts back the GitHub copy mc of a change message,
// posted as login, if someone else edited it on GitHub: messages only
// change in Gerrit. One posted as its author is theirs to edit.
func (c *Comments) restoreMessageCopy(ctx context.Context, n, pr int, s *commentSnapshot, mc *state.Comment, login string) error {
	var msg *gerrit.ChangeMessage
	for i := range s.messages {
		if s.messages[i].ID == mc.GerritID {
			msg = &s.messages[i]
		}
	}
	edits := s.edits
	if mc.Kind == kindReviewBody {
		edits = s.reviewEdits
	} else if mc.Kind != kindIssueComment {
		return nil
	}
	editor, edited := edits[mc.GitHubID]
	if msg == nil || !edited || c.byBridge(editor) || (mc.As != 0 && strings.EqualFold(editor, login)) {
		return nil
	}
	if c.DryRun {
		c.Logger.Info("dry run: would restore edited copy of a Gerrit message", "change", n, "github_id", mc.GitHubID, "editor", editor)
		return nil
	}
	body := c.messageBody(n, *msg, c.messageText(*msg), s, mc.As)
	var err error
	if mc.Kind == kindReviewBody {
		err = c.GitHub.UpdateReview(ctx, pr, mc.GitHubID, body)
	} else {
		err = c.GitHub.UpdateIssueComment(ctx, mc.GitHubID, body)
	}
	var ae *github.APIError
	if errors.As(err, &ae) && ae.Status >= 400 && ae.Status < 500 {
		// GitHub won't (a review only its author may edit, say): that
		// must not stop the change's sync.
		c.Logger.Warn("GitHub refused to restore a Gerrit message's copy edited on GitHub", "change", n, "github_id", mc.GitHubID, "editor", editor, "err", err)
		return nil
	}
	if err != nil {
		return err
	}
	c.Logger.Warn("restored a Gerrit message's GitHub copy edited on GitHub", "change", n, "pr", pr, "github_id", mc.GitHubID, "editor", editor)
	return nil
}

// updateGitHub replaces the body of the bridge's GitHub copy mc.
func (c *Comments) updateGitHub(ctx context.Context, mc *state.Comment, body string) error {
	if mc.Kind == kindReviewComment {
		return c.GitHub.UpdateReviewComment(ctx, mc.GitHubID, body)
	}
	return c.GitHub.UpdateIssueComment(ctx, mc.GitHubID, body)
}

// threadRoot walks in_reply_to up to a thread's first comment.
func threadRoot(s *commentSnapshot, id string) string {
	seen := map[string]bool{}
	for !seen[id] {
		seen[id] = true
		gc := s.byID[id]
		if gc == nil || gc.InReplyTo == "" {
			return id
		}
		id = gc.InReplyTo
	}
	return id
}

func hasFixes(cs map[string][]gerrit.CommentInput) bool {
	for _, l := range cs {
		for _, ci := range l {
			if len(ci.FixSuggestions) > 0 {
				return true
			}
		}
	}
	return false
}

// bridgePost reports whether a Gerrit comment was posted by the bridge:
// by its account, or (Run-As) with a bridge tag.
func (c *Comments) bridgePost(gc *gerrit.CommentInfo) bool {
	return gc.Author.AccountID == c.BridgeAccount || isBridgeTag(gc.Tag)
}

// as returns the Gerrit client to post GitHub user login's content with:
// their own account if they have one and Run-As is set up, else the
// bridge's.
func (c *Comments) asUser(ctx context.Context, gh github.User) (GerritAPI, string, error) {
	if c.GerritAs == nil || c.Users == nil || gh.Login == "" {
		return c.Gerrit, "", nil
	}
	user, ok, err := c.Users.Lookup(ctx, gh)
	if err != nil {
		return nil, "", err
	}
	if ok {
		return c.GerritAs(user), user, nil
	}
	return c.Gerrit, "", nil
}

// setReviewAs posts in as GitHub user login's Gerrit account user (Run-As;
// "": as the bridge), falling back to the bridge if Gerrit refuses to let
// the bridge act for them. user is the account in was written for, looked
// up once: looked up again, it could come back otherwise (a lookup error,
// a rename), and words written to be its author's would be posted as the
// bridge's own (sixth audit).
func (c *Comments) setReviewAs(ctx context.Context, login, user string, n int, rev string, in gerrit.ReviewInput) error {
	if user == "" || gerrit.AmbiguousUsername(user) || c.GerritAs == nil {
		in.Tag, in.Labels = commentTag, nil
		return c.Gerrit.SetReview(ctx, n, rev, in)
	}
	g := c.GerritAs(user)
	in.Tag = mirrorTag
	err := g.SetReview(ctx, n, rev, in)
	var ge *gerrit.Error
	if len(in.Labels) == 0 && errors.As(err, &ge) && (ge.Status == http.StatusForbidden || ge.Status == http.StatusUnprocessableEntity) {
		// With votes, a refusal may be about the vote: the caller lowers
		// or drops it. The bridge itself never votes for anyone.
		c.Logger.Warn("Run-As refused; posting as the bridge", "change", n, "user", user, "err", err)
		in.Tag, in.Labels = commentTag, nil
		// The comments were written for posting as their author, so say
		// whose they are, and defuse them as anything the bridge posts.
		in.Message = strings.TrimSpace(fmt.Sprintf("From @%s on GitHub.\n\n%s", login, forGerrit(in.Message)))
		comments := map[string][]gerrit.CommentInput{}
		for path, cs := range in.Comments {
			for _, ci := range cs {
				ci.Message = byBridgeFor(ci.Message)
				comments[path] = append(comments[path], ci)
			}
		}
		in.Comments = comments
		return c.Gerrit.SetReview(ctx, n, rev, in)
	}
	return err
}

// byBridgeFor is a comment written to be posted as its GitHub author, as
// the bridge posts it when Run-As is refused: said to be someone else's,
// and defused. It never starts with the attribution header recover()
// reads back, whatever the author wrote.
func byBridgeFor(msg string) string {
	return "(From GitHub; posted by the bridge.)\n\n" + forGerrit(msg)
}

// castVote sets labels as login's account user, or Code-Review +1 if +2
// is refused.
func (c *Comments) castVote(ctx context.Context, login, user string, n int, rev string, labels map[string]int) {
	err := c.setReviewAs(ctx, login, user, n, rev, gerrit.ReviewInput{Labels: labels})
	var ge *gerrit.Error
	if errors.As(err, &ge) && (ge.Status == http.StatusForbidden || ge.Status == http.StatusBadRequest) && labels["Code-Review"] == 2 {
		err = c.setReviewAs(ctx, login, user, n, rev, gerrit.ReviewInput{Labels: map[string]int{"Code-Review": 1}})
	}
	if err != nil {
		c.Logger.Warn("casting a vote without its comments", "change", n, "github_login", login, "err", err)
	}
}

// postBatch posts one GitHub review (or comment) to Gerrit as its author,
// degrading gracefully: fix suggestions become text on sites without the
// feature flag, and a vote the user may not give is lowered (+2 to +1)
// or dropped, so the comments always get through.
func (c *Comments) postBatch(ctx context.Context, n int, login, user string, ps int, comments, plain map[string][]gerrit.CommentInput, labels map[string]int) error {
	rev := strconv.Itoa(ps)
	// Not OmitDuplicateComments: claim already keeps a comment from being
	// posted twice, and two GitHub comments may well say the same thing
	// in the same place ("Done").
	in := gerrit.ReviewInput{Comments: comments}
	if user != "" {
		in.Labels = labels
	}
	want := in.Labels
	for attempt := 0; ; attempt++ {
		err := c.setReviewAs(ctx, login, user, n, rev, in)
		var ge *gerrit.Error
		switch {
		case err == nil:
			return nil
		case attempt > 4 || !errors.As(err, &ge):
			return err
		case len(want) > 0 && len(in.Comments) > 0 && in.Labels == nil &&
			(ge.Status == http.StatusBadRequest || ge.Status == http.StatusConflict || ge.Status == http.StatusRequestEntityTooLarge):
			// Gerrit will not take the comments, with or without the vote
			// (a change's comment limits, say): the vote alone, which it
			// still takes, so nobody's vote is lost to someone else's
			// comments. The caller records the comments as refused.
			c.castVote(ctx, login, user, n, rev, want)
			return err
		case ge.Status == http.StatusConflict && len(in.Labels) > 0:
			c.Logger.Info("Gerrit refused the vote (closed change?); posting the comment only", "change", n, "github_login", login, "err", err)
			in.Labels = nil
		case ge.Status >= 500 && hasFixes(in.Comments):
			// Fix suggestions in human comments are behind Gerrit's
			// experiments.enabled = GerritBackendFeature__allow_fix_suggestions_in_comments
			// flag; without it, keep the suggestion as text.
			c.Logger.Warn("Gerrit refused fix suggestions; posting them as text", "change", n, "err", err)
			in.Comments = plain
		case (ge.Status == http.StatusForbidden || ge.Status == http.StatusBadRequest) && in.Labels["Code-Review"] == 2:
			c.Logger.Info("user may not give Code-Review+2; voting +1", "change", n, "github_login", login)
			in.Labels = map[string]int{"Code-Review": 1}
		case (ge.Status == http.StatusForbidden || ge.Status == http.StatusBadRequest) && len(in.Labels) > 0:
			c.Logger.Info("user may not vote; posting the comment only", "change", n, "github_login", login, "err", err)
			in.Labels = nil
		default:
			return err
		}
	}
}
