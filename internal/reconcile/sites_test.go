package reconcile

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AustinSchuh/github-gerrit-bridge/internal/gerrit"
	"github.com/AustinSchuh/github-gerrit-bridge/internal/github"
	"github.com/AustinSchuh/github-gerrit-bridge/internal/gitmirror"
	"github.com/AustinSchuh/github-gerrit-bridge/internal/httplog"
	"github.com/AustinSchuh/github-gerrit-bridge/internal/state"
)

// sites is an in-memory Gerrit and GitHub behind one HTTP server, for the
// parts of the bridge that use the real clients (Code and Importer), with
// real git repositories for each side:
//
//	gerrit.git  Gerrit's repository (the mirror's origin)
//	github.git  GitHub's repository (Code.GitHubURL)
//	work        a work tree that makes commits and pushes to both
type sites struct {
	t   *testing.T
	srv *httptest.Server
	dir string
	// openedBy is the Gerrit account each PR was opened as (OpenAs).
	openedBy map[int]int

	mu sync.Mutex
	// Gerrit
	changes map[int]*gerrit.ChangeInfo
	// may lists the Gerrit users who may abandon, restore, edit the commit
	// message of and toggle WIP on each change, as Gerrit's permissions
	// would say.
	may      map[int][]string
	accounts map[string]gerrit.AccountInfo
	together map[int][]int // change -> submitted together
	// rebases are the rebases asked for, as "<action> <change> as <user>";
	// refuseRebase makes them 403s, and conflicts those changes' 409s.
	rebases      []string
	refuseRebase bool
	conflicts    map[int]bool
	// GitHub
	// protected are the branches GitHub protects ("classic"), and
	// ruled those a ruleset's rules apply to.
	protected, ruled map[string]bool
	// unreadable are the branches whose protection GitHub will not say.
	unreadable map[string]bool
	pulls      map[int]*github.PullRequest
	events     map[int][]github.IssueEvent
	comments   map[int][]string
	statuses   map[string][]github.Status // sha -> statuses
	// pushLog is GitHub's activity log per "owner/repo refs/heads/x",
	// oldest first.
	pushLog map[string][]pushEntry
	// moved is the last push to each ref: from, to.
	moved    map[string][2]string
	unstacks []int
	stacks   []*github.Stack           // made with POST /stacks, as GitHub would
	activity map[int]github.PRActivity // what Activity returns per PR
	// onActivity, if set, runs (under s.mu) when Activity is asked.
	onActivity func()
	nextID     int64
	clock      time.Time
	calls      []string // Gerrit edits made, as "<what> <change> as <user>"
	// refuseReview makes reviews of a change fail with that status.
	refuseReview map[int]int
	// failBranches makes Gerrit's branch lookups fail.
	failBranches bool
	// protectionReads counts the reads of what is protected or Gerrit's,
	// by endpoint: one per branch ("branch", "rules", "gerrit branch"),
	// or all at once ("branches", "rulesets", "gerrit branches").
	protectionReads map[string]int
	// refusePulls makes edits of these PRs fail as GitHub's validation.
	refusePulls map[int]bool
	// actionMsgs is the message of each change's last abandon or restore.
	actionMsgs map[int]string
	// reviewMsgs are the messages of each change's reviews.
	reviewMsgs map[int][]string
	// maintainServer lets the bridge use Gerrit's check-and-fix.
	maintainServer bool
}

func newSites(t *testing.T) *sites {
	t.Helper()
	s := &sites{t: t, dir: t.TempDir(),
		changes: map[int]*gerrit.ChangeInfo{}, may: map[int][]string{}, activity: map[int]github.PRActivity{}, accounts: map[string]gerrit.AccountInfo{},
		together: map[int][]int{}, pulls: map[int]*github.PullRequest{}, events: map[int][]github.IssueEvent{},
		comments: map[int][]string{}, statuses: map[string][]github.Status{}, protectionReads: map[string]int{},
		clock: time.Date(2026, 10, 18, 0, 0, 0, 0, time.UTC)}
	for _, r := range []string{"gerrit.git", "github.git"} {
		s.git("", "init", "-q", "--bare", "-b", "main", filepath.Join(s.dir, r))
	}
	s.git("", "init", "-q", "-b", "main", filepath.Join(s.dir, "work"))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /a/changes/{n}", s.getChange)
	mux.HandleFunc("GET /a/changes/", s.queryChanges)
	mux.HandleFunc("POST /a/changes/{n}/{action}", s.changeAction)
	mux.HandleFunc("POST /a/changes/{n}/revisions/{rev}/review", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Message string }
		json.NewDecoder(r.Body).Decode(&in)
		s.mu.Lock()
		s.calls = append(s.calls, "review "+r.PathValue("n"))
		if s.reviewMsgs == nil {
			s.reviewMsgs = map[int][]string{}
		}
		s.reviewMsgs[num(r)] = append(s.reviewMsgs[num(r)], in.Message)
		status := s.refuseReview[num(r)]
		s.mu.Unlock()
		if status != 0 {
			http.Error(w, "refused", status)
			return
		}
		s.json(w, map[string]any{}, true)
	})
	mux.HandleFunc("PUT /a/changes/{n}/message", s.setMessage)
	mux.HandleFunc("GET /a/projects/{p}/branches/{b}", s.branch)
	mux.HandleFunc("GET /a/projects/{p}/commits/{sha}/in", func(w http.ResponseWriter, r *http.Request) {
		// The branches of gerrit.git that contain it; 404 for a commit it
		// does not have, as Gerrit answers.
		if exec.Command("git", "-C", filepath.Join(s.dir, "gerrit.git"), "cat-file", "-e", r.PathValue("sha")+"^{commit}").Run() != nil {
			http.NotFound(w, r)
			return
		}
		out, _ := exec.Command("git", "-C", filepath.Join(s.dir, "gerrit.git"), "branch", "--format=%(refname:short)", "--contains", r.PathValue("sha")).Output()
		in := struct {
			Branches []string `json:"branches"`
		}{strings.Fields(string(out))}
		s.json(w, in, true)
	})
	mux.HandleFunc("POST /graphql", s.graphql)
	mux.HandleFunc("GET /a/changes/{n}/submitted_together", s.submittedTogether)
	mux.HandleFunc("GET /a/accounts/{user}", s.account)
	mux.HandleFunc("GET /repos/o/r/branches/{b...}", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.protectionReads["branch"]++
		if s.unreadable[r.PathValue("b")] {
			http.Error(w, `{"message":"Resource not accessible by integration"}`, http.StatusForbidden)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"name": r.PathValue("b"), "protected": s.protected[r.PathValue("b")]})
	})
	// What GitHub protects, all at once (github.BranchProtections): the
	// protected branches, and each ruled branch as a ruleset naming it.
	// Rulesets go unreadable with any branch's protection.
	mux.HandleFunc("GET /repos/o/r/branches", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.protectionReads["branches"]++
		out := []map[string]any{}
		for _, b := range sortedStringKeys(s.protected) {
			if s.protected[b] && r.URL.Query().Get("protected") == "true" {
				out = append(out, map[string]any{"name": b, "protected": true})
			}
		}
		json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("GET /repos/o/r", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"default_branch": "main"})
	})
	ruled := func() []string {
		var out []string
		for _, b := range sortedStringKeys(s.ruled) {
			if s.ruled[b] {
				out = append(out, b)
			}
		}
		return out
	}
	mux.HandleFunc("GET /repos/o/r/rulesets", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.protectionReads["rulesets"]++
		if len(s.unreadable) > 0 {
			http.Error(w, `{"message":"Resource not accessible by integration"}`, http.StatusForbidden)
			return
		}
		out := []map[string]any{}
		for i := range ruled() {
			out = append(out, map[string]any{"id": i + 1, "target": "branch", "enforcement": "active"})
		}
		json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("GET /repos/o/r/rulesets/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		i, _ := strconv.Atoi(r.PathValue("id"))
		bs := ruled()
		if i < 1 || i > len(bs) {
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"target": "branch", "enforcement": "active",
			"rules":      []map[string]string{{"type": "pull_request"}},
			"conditions": map[string]any{"ref_name": map[string]any{"include": []string{"refs/heads/" + bs[i-1]}, "exclude": []string{}}},
		})
	})
	mux.HandleFunc("GET /a/projects/{p}/branches/{$}", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.protectionReads["gerrit branches"]++
		s.mu.Unlock()
		if s.failBranches {
			http.Error(w, "Internal server error", http.StatusInternalServerError)
			return
		}
		out, _ := exec.Command("git", "-C", filepath.Join(s.dir, "gerrit.git"), "for-each-ref", "--format=%(refname)", "refs/heads/").Output()
		bs := []map[string]string{}
		for _, ref := range strings.Fields(string(out)) {
			bs = append(bs, map[string]string{"ref": ref})
		}
		s.json(w, bs, true)
	})
	mux.HandleFunc("GET /repos/o/r/rules/branches/{b...}", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.protectionReads["rules"]++
		rules := []map[string]string{}
		if s.ruled[r.PathValue("b")] {
			rules = append(rules, map[string]string{"type": "pull_request"})
		}
		json.NewEncoder(w).Encode(rules)
	})
	mux.HandleFunc("GET /repos/o/r/pulls", s.listPulls)
	mux.HandleFunc("GET /repos/{owner}/{repo}/activity", s.activityLog)
	mux.HandleFunc("GET /repos/o/r/pulls/{n}", s.getPull)
	mux.HandleFunc("PATCH /repos/o/r/pulls/{n}", s.updatePull)
	mux.HandleFunc("GET /repos/o/r/issues/{n}/events", s.issueEvents)
	mux.HandleFunc("POST /repos/o/r/issues/{n}/comments", s.createComment)
	mux.HandleFunc("POST /repos/o/r/statuses/{sha}", s.createStatus)
	mux.HandleFunc("GET /repos/o/r/commits/{sha}/status", s.combinedStatus)
	mux.HandleFunc("POST /repos/o/r/stacks/{n}/unstack", s.unstack)
	mux.HandleFunc("GET /repos/o/r/stacks", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.json(w, append([]*github.Stack{}, s.stacks...), false)
	})
	mux.HandleFunc("POST /repos/o/r/stacks", s.createStack)
	mux.HandleFunc("POST /repos/o/r/pulls", func(w http.ResponseWriter, r *http.Request) {
		var in github.NewPull
		json.NewDecoder(r.Body).Decode(&in)
		s.mu.Lock()
		defer s.mu.Unlock()
		n := 100 + len(s.pulls)
		pr := &github.PullRequest{Number: n, NodeID: fmt.Sprintf("PR_%d", n), State: "open", Title: in.Title, Body: in.Body, Draft: in.Draft,
			User: github.User{Login: "bot"}, HTMLURL: fmt.Sprintf("https://github.com/o/r/pull/%d", n), CreatedAt: s.clock,
			Head: github.Ref{Ref: in.Head, SHA: strings.TrimSpace(s.gitOut("github.git", "rev-parse", "refs/heads/"+in.Head)), Repo: &struct {
				FullName string `json:"full_name"`
			}{"o/r"}},
			Base: github.Ref{Ref: in.Base}}
		s.pulls[n] = pr
		s.json(w, pr, false)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("fake sites: unexpected %s %s", r.Method, r.URL)
		http.Error(w, "not faked", http.StatusNotImplemented)
	})
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	return s
}

// git runs git in dir (relative to the sites' directory; "" = there).
func (s *sites) git(dir string, args ...string) string {
	s.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = filepath.Join(s.dir, dir)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Austin", "GIT_AUTHOR_EMAIL=austin@example.com", "GIT_AUTHOR_DATE=1700000000 +0000",
		"GIT_COMMITTER_NAME=Austin", "GIT_COMMITTER_EMAIL=austin@example.com", "GIT_COMMITTER_DATE=1700000000 +0000")
	out, err := cmd.CombinedOutput()
	if err != nil {
		s.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// gitOut runs git in dir without failing the test (for handlers).
func (s *sites) gitOut(dir string, args ...string) string {
	cmd := exec.Command("git", args...)
	cmd.Dir = filepath.Join(s.dir, dir)
	out, _ := cmd.Output()
	return string(out)
}

// commit commits file in the work tree on top of parent ("" = the current
// HEAD) and returns the commit.
func (s *sites) commit(parent, file, content, msg string) string {
	s.t.Helper()
	if parent != "" {
		s.git("work", "checkout", "-q", "--detach", parent)
	}
	os.WriteFile(filepath.Join(s.dir, "work", file), []byte(content), 0o644)
	s.git("work", "add", file)
	s.git("work", "commit", "-q", "-m", msg)
	return s.git("work", "rev-parse", "HEAD")
}

// push force-pushes commit to ref in gerrit.git or github.git.
func (s *sites) push(repo, commit, ref string) {
	s.t.Helper()
	was, err := exec.Command("git", "-C", filepath.Join(s.dir, repo), "rev-parse", "--verify", "--quiet", ref).Output()
	if err != nil {
		was = []byte(zeroSHA)
	}
	s.git("work", "push", "-q", "-f", filepath.Join(s.dir, repo), commit+":"+ref)
	if s.moved == nil {
		s.moved = map[string][2]string{}
	}
	s.moved[ref] = [2]string{strings.TrimSpace(string(was)), commit}
}

const zeroSHA = "0000000000000000000000000000000000000000"

// before is what the push of sha to ref, logged now, was from: what
// push moved ref from, if it moved it to sha, else the push logged before
// (or nothing: a creation).
func (s *sites) before(repo, ref, sha string) string {
	if m, ok := s.moved[ref]; ok && m[1] == sha {
		return m[0]
	}
	if log := s.pushLog[repo+" "+ref]; len(log) > 0 {
		return log[len(log)-1].sha
	}
	return zeroSHA
}

func (s *sites) ref(repo, ref string) string {
	s.t.Helper()
	return s.git(repo, "rev-parse", ref)
}

func (s *sites) mirror(ctx context.Context) *gitmirror.Repo {
	s.t.Helper()
	m := &gitmirror.Repo{Dir: filepath.Join(s.dir, "m.git"), Remote: filepath.Join(s.dir, "gerrit.git"), Name: "Bridge", Email: "bridge@example.com"}
	if err := m.Init(ctx); err != nil {
		s.t.Fatal(err)
	}
	return m
}

func (s *sites) gerritClient() *gerrit.Client {
	return &gerrit.Client{BaseURL: s.srv.URL, User: "bridge", Password: "x", HTTP: &http.Client{Transport: &httplog.Transport{Name: "gerrit"}}}
}

func (s *sites) githubClient() *github.Client {
	// As the bridge's: every request is a span of a run's trace.
	return &github.Client{BaseURL: s.srv.URL, Owner: "o", Repo: "r", Tokens: github.StaticToken("t"), HTTP: &http.Client{Transport: &httplog.Transport{Name: "github"}}}
}

// change adds change n at patch set ps (commit rev) with Change-Id cid.
func (s *sites) change(n int, cid, rev, msg, status string) *gerrit.ChangeInfo {
	commit := commitInfo(s.gitOut("work", "log", "-1", "--format="+commitInfoFormat, rev))
	commit.Message = msg
	ci := &gerrit.ChangeInfo{Number: n, ChangeID: cid, Project: "p", Branch: "main", Status: status, CurrentRevision: rev,
		Revisions: map[string]gerrit.RevisionInfo{rev: {Number: 1, Ref: fmt.Sprintf("refs/changes/%02d/%d/1", n%100, n),
			Kind: "REWORK", Commit: commit}}}
	s.changes[n] = ci
	s.push("gerrit.git", rev, ci.Revisions[rev].Ref)
	return ci
}

// commitInfoFormat is the git log format commitInfo reads.
const commitInfoFormat = "%P%x00%an%x00%ae%x00%cn%x00%ce%x00%s%x00%B"

// commitInfo is a commit as Gerrit's ALL_COMMITS shows it, from git log
// with commitInfoFormat ("" if git did not say).
func commitInfo(out string) gerrit.CommitInfo {
	var ci gerrit.CommitInfo
	f := strings.SplitN(out, "\x00", 7)
	if len(f) != 7 {
		return ci
	}
	for _, p := range strings.Fields(f[0]) {
		ci.Parents = append(ci.Parents, struct {
			Commit string `json:"commit"`
		}{p})
	}
	ci.Author, ci.Committer = gerrit.Person{Name: f[1], Email: f[2]}, gerrit.Person{Name: f[3], Email: f[4]}
	ci.Subject, ci.Message = f[5], f[6]
	return ci
}

func (s *sites) pr(n int, head, sha, base, author string) *github.PullRequest {
	pr := &github.PullRequest{Number: n, NodeID: fmt.Sprintf("PR_%d", n), State: "open", Title: "PR", User: github.User{Login: author},
		HTMLURL: fmt.Sprintf("https://github.com/o/r/pull/%d", n), CreatedAt: s.clock,
		Head: github.Ref{Ref: head, SHA: sha, Repo: &struct {
			FullName string `json:"full_name"`
		}{"o/r"}},
		Base: github.Ref{Ref: base}}
	s.pulls[n] = pr
	return pr
}

// createStack makes a stack of the PRs named, refusing a fork's PR as
// GitHub does.
func (s *sites) createStack(w http.ResponseWriter, r *http.Request) {
	var in struct {
		PullRequests []int `json:"pull_requests"`
	}
	json.NewDecoder(r.Body).Decode(&in)
	s.mu.Lock()
	defer s.mu.Unlock()
	st := &github.Stack{Number: len(s.stacks) + 1, Open: true}
	for _, n := range in.PullRequests {
		if pr := s.pulls[n]; pr != nil && pr.Head.Repo != nil && pr.Head.Repo.FullName != "o/r" {
			http.Error(w, `{"message":"Pull requests from forks cannot be added to stacks."}`, http.StatusUnprocessableEntity)
			return
		}
		st.PullRequests = append(st.PullRequests, github.StackPR{Number: n, State: "open"})
	}
	s.stacks = append(s.stacks, st)
	s.json(w, st, false)
}

// webhookPush records, as a webhook would, that login pushed PR n's head
// to its branch.
func (s *sites) webhookPush(p *Pushers, n int, login string) {
	pr := s.pulls[n]
	ref := "refs/heads/" + pr.Head.Ref
	p.Record(pr.Head.Repo.FullName, ref, s.before(pr.Head.Repo.FullName, ref, pr.Head.SHA), pr.Head.SHA, github.User{Login: login})
}

// ghEvent records that login closed or reopened PR n, a minute after the
// last thing that happened.
func (s *sites) ghEvent(n int, event, login string) {
	s.clock = s.clock.Add(time.Minute)
	s.events[n] = append(s.events[n], github.IssueEvent{Event: event, Actor: github.User{Login: login}, CreatedAt: s.clock})
}

// gerritStatus changes change n's status as Gerrit would, with the message
// abandon/restore leaves.
func (s *sites) gerritStatus(n int, status, author string) {
	s.clock = s.clock.Add(time.Minute)
	tag := map[string]string{"ABANDONED": "autogenerated:gerrit:abandon", "NEW": "autogenerated:gerrit:restore"}[status]
	text := map[string]string{"ABANDONED": "Abandoned", "NEW": "Restored"}[status]
	ci := s.changes[n]
	ci.Status = status
	ci.Messages = append(ci.Messages, gerrit.ChangeMessage{ID: fmt.Sprintf("m%d", len(ci.Messages)+1), Tag: tag, Message: text,
		Author: gerrit.AccountInfo{Username: author}, Date: s.clock.Format("2006-01-02 15:04:05.000000000")})
}

// branch answers whether gerrit.git has the branch.
func (s *sites) branch(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.protectionReads["gerrit branch"]++
	s.mu.Unlock()
	if s.failBranches {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	cmd := exec.Command("git", "rev-parse", "--verify", "--quiet", r.PathValue("b"))
	cmd.Dir = filepath.Join(s.dir, "gerrit.git")
	if cmd.Run() != nil {
		http.NotFound(w, r)
		return
	}
	s.json(w, map[string]string{"ref": r.PathValue("b")}, true)
}

func (s *sites) json(w http.ResponseWriter, v any, xssi bool) {
	w.Header().Set("Content-Type", "application/json")
	if xssi {
		w.Write([]byte(")]}'\n"))
	}
	json.NewEncoder(w).Encode(v)
}

func num(r *http.Request) int {
	n, _ := strconv.Atoi(r.PathValue("n"))
	return n
}

func (s *sites) getChange(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ci := s.changes[num(r)]
	if ci == nil {
		http.NotFound(w, r)
		return
	}
	s.json(w, asAsked(ci, r.URL.Query()["o"]), true)
}

// asAsked is ci as Gerrit answers for options o: every revision only with
// ALL_REVISIONS (else the current one), and their commits only with
// ALL_COMMITS (CURRENT_COMMIT: the current one's): thirteenth review,
// the fake answered everything, so a missing option passed.
func asAsked(ci *gerrit.ChangeInfo, o []string) *gerrit.ChangeInfo {
	all, allCommits, curCommit := slices.Contains(o, "ALL_REVISIONS"), slices.Contains(o, "ALL_COMMITS"), slices.Contains(o, "CURRENT_COMMIT")
	cp := *ci
	cp.Revisions = map[string]gerrit.RevisionInfo{}
	for sha, rv := range ci.Revisions {
		if !all && sha != ci.CurrentRevision {
			continue
		}
		if !allCommits && !(curCommit && sha == ci.CurrentRevision) {
			rv.Commit = gerrit.CommitInfo{}
		}
		cp.Revisions[sha] = rv
	}
	return &cp
}

// queryChanges answers "... change:<Change-Id>" and "... status:open".
func (s *sites) queryChanges(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := r.URL.Query().Get("q")
	out := []*gerrit.ChangeInfo{}
	// Only the project asked about: a change of another project (its
	// Project set) has nothing to say here.
	project := ""
	if i := strings.Index(q, "project:"); i >= 0 {
		project = strings.Trim(strings.Fields(q[i+len("project:"):])[0], `"`)
	}
	for _, n := range sortedKeys(s.changes) {
		ci := s.changes[n]
		if project != "" && ci.Project != project {
			continue
		}
		_, hasCommit := ci.Revisions[strings.TrimPrefix(q[strings.LastIndex(q, " ")+1:], "commit:")]
		if strings.Contains(q, "change:"+ci.ChangeID) || (strings.Contains(q, "status:open") && ci.Status == "NEW") ||
			(strings.Contains(q, "commit:") && hasCommit) {
			out = append(out, asAsked(ci, r.URL.Query()["o"]))
		}
	}
	s.json(w, out, true)
}

// changeAction abandons or restores a change, as the Run-As user if any,
// if mayAbandon lets them.
func (s *sites) changeAction(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, action := num(r), r.PathValue("action")
	user := r.Header.Get("X-Gerrit-RunAs")
	if user == "" {
		user, _, _ = r.BasicAuth()
	}
	ci := s.changes[n]
	switch {
	case ci == nil:
		http.NotFound(w, r)
	case action == "check":
		// Gerrit's check-and-fix: only with Maintain Server.
		if !s.maintainServer {
			http.Error(w, "maintain server not permitted", http.StatusForbidden)
			return
		}
		var in struct {
			ExpectMergedAs string `json:"expect_merged_as"`
		}
		json.NewDecoder(r.Body).Decode(&in)
		ci.Status, ci.CurrentRevision = "MERGED", in.ExpectMergedAs
		ci.Revisions[in.ExpectMergedAs] = gerrit.RevisionInfo{Number: len(ci.Revisions) + 1}
		s.json(w, ci, true)
	case action == "rebase" || action == "rebase:chain":
		s.gerritRebase(w, n, action, user)
	case !strings.Contains(" "+strings.Join(s.may[n], " ")+" ", " "+user+" "):
		http.Error(w, action+" not permitted", http.StatusForbidden)
	case action == "abandon" || action == "restore":
		var in struct{ Message string }
		json.NewDecoder(r.Body).Decode(&in)
		if s.actionMsgs == nil {
			s.actionMsgs = map[int]string{}
		}
		s.actionMsgs[n] = in.Message
		s.gerritStatus(n, map[string]string{"abandon": "ABANDONED", "restore": "NEW"}[action], user)
		s.json(w, ci, true)
	case action == "wip" || action == "ready":
		ci.WorkInProgress = action == "wip"
		s.calls = append(s.calls, fmt.Sprintf("%s %d as %s", action, n, user))
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "not faked: "+action, http.StatusNotImplemented)
	}
}

// gerritRebase is Gerrit's rebase of change n (action "rebase") or of it and
// the open changes below it ("rebase:chain"), on the uploader's behalf:
// the bottom onto its parent change's current patch set (the parent any
// of that open change's patch sets, as on 3.14: integration's
// TestRebaseChainOnBehalfOfUploader), or the branch if it is no open
// change's; each above onto the current one below. Each new
// patch set is a TRIVIAL_REBASE, uploaded by the old one's uploader,
// really by user. Nothing to do is a 409, as Gerrit's.
func (s *sites) gerritRebase(w http.ResponseWriter, n int, action, user string) {
	s.calls = append(s.calls, fmt.Sprintf("%s %d as %s", action, n, user))
	s.rebases = append(s.rebases, fmt.Sprintf("%s %d as %s", action, n, user))
	if s.refuseRebase {
		http.Error(w, "rebase on behalf of uploader not permitted", http.StatusForbidden)
		return
	}
	openAt := func(rev string) int {
		for m, ci := range s.changes {
			if _, ok := ci.Revisions[rev]; ok && ci.Status == "NEW" {
				return m
			}
		}
		return 0
	}
	parentOf := func(m int) string {
		ci := s.changes[m]
		if ps := ci.Revisions[ci.CurrentRevision].Commit.Parents; len(ps) > 0 {
			return ps[0].Commit
		}
		return strings.Fields(s.gitOut("gerrit.git", "rev-parse", ci.CurrentRevision+"^"))[0]
	}
	chain := []int{n}
	for action == "rebase:chain" {
		m := openAt(parentOf(chain[0]))
		if m == 0 || slices.Contains(chain, m) {
			break
		}
		chain = append([]int{m}, chain...)
	}
	git := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = filepath.Join(s.dir, "gerrit.git")
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=Austin", "GIT_AUTHOR_EMAIL=austin@example.com", "GIT_AUTHOR_DATE=1700000000 +0000",
			"GIT_COMMITTER_NAME=Austin", "GIT_COMMITTER_EMAIL=austin@example.com", "GIT_COMMITTER_DATE=1700000000 +0000")
		out, err := cmd.Output()
		if err != nil {
			s.t.Errorf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	moved := false
	onto := ""
	for i, m := range chain {
		ci := s.changes[m]
		rev, parent := ci.CurrentRevision, parentOf(m)
		target := onto
		if i == 0 {
			if below := openAt(parent); below != 0 {
				target = s.changes[below].CurrentRevision
			} else {
				target = git("rev-parse", "refs/heads/main")
			}
		}
		if target == parent {
			onto = rev
			continue
		}
		if s.conflicts[m] {
			http.Error(w, "The change could not be rebased due to a conflict during merge.", http.StatusConflict)
			return
		}
		tree := strings.Fields(git("merge-tree", "--write-tree", "--merge-base="+parent, target, rev))[0]
		msg := git("log", "-1", "--format=%B", rev)
		newRev := git("commit-tree", tree, "-p", target, "-m", msg)
		old := ci.Revisions[rev]
		ps := len(ci.Revisions) + 1
		real := s.accounts[user]
		commit := commitInfo(s.gitOut("gerrit.git", "log", "-1", "--format="+commitInfoFormat, newRev))
		ci.Revisions[newRev] = gerrit.RevisionInfo{Number: ps, Ref: fmt.Sprintf("refs/changes/%02d/%d/%d", m%100, m, ps),
			Kind: "TRIVIAL_REBASE", Uploader: old.Uploader, RealUploader: &real, Commit: commit}
		git("update-ref", ci.Revisions[newRev].Ref, newRev)
		ci.CurrentRevision = newRev
		onto, moved = newRev, true
	}
	if !moved {
		msg := "Change is already up to date."
		if action == "rebase:chain" {
			msg = "The whole chain is already up to date."
		}
		http.Error(w, msg, http.StatusConflict)
		return
	}
	s.json(w, s.changes[n], true)
}

// setMessage edits change n's commit message (a new patch set, same tree)
// as the Run-As user, if may lets them.
func (s *sites) setMessage(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := num(r)
	user := r.Header.Get("X-Gerrit-RunAs")
	if user == "" {
		user, _, _ = r.BasicAuth()
	}
	if !strings.Contains(" "+strings.Join(s.may[n], " ")+" ", " "+user+" ") {
		http.Error(w, "edit not permitted", http.StatusForbidden)
		return
	}
	var in struct{ Message string }
	json.NewDecoder(r.Body).Decode(&in)
	ci := s.changes[n]
	sha := fmt.Sprintf("msg%d", len(ci.Revisions)+1)
	ci.Revisions[sha] = gerrit.RevisionInfo{Number: len(ci.Revisions) + 1, Commit: gerrit.CommitInfo{Message: in.Message}}
	ci.CurrentRevision = sha
	s.calls = append(s.calls, fmt.Sprintf("message %d as %s", n, user))
	w.WriteHeader(http.StatusNoContent)
}

// graphql answers Activity's query.
func (s *sites) graphql(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var in struct {
		Variables struct{ N int }
	}
	json.NewDecoder(r.Body).Decode(&in)
	a := s.activity[in.Variables.N]
	if s.onActivity != nil {
		s.onActivity()
	}
	actor := func(u github.User) map[string]any { return map[string]any{"login": u.Login, "databaseId": u.ID} }
	var nodes []map[string]any
	pr := map[string]any{"timelineItems": map[string]any{"nodes": &nodes}}
	if a.BodyEditor.Login != "" {
		pr["lastEditedAt"], pr["editor"] = s.clock, actor(a.BodyEditor)
	}
	if a.TitleEditor.Login != "" {
		nodes = append(nodes, map[string]any{"__typename": "RenamedTitleEvent", "createdAt": s.clock, "actor": actor(a.TitleEditor)})
	}
	if a.DraftActor.Login != "" {
		nodes = append(nodes, map[string]any{"__typename": "ConvertToDraftEvent", "createdAt": s.clock, "actor": actor(a.DraftActor)})
	}
	s.json(w, map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": pr}}}, false)
}

func (s *sites) submittedTogether(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []*gerrit.ChangeInfo{}
	for _, n := range s.together[num(r)] {
		out = append(out, s.changes[n])
	}
	s.json(w, out, true)
}

func (s *sites) account(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.accounts[r.PathValue("user")]
	if !ok {
		http.NotFound(w, r)
		return
	}
	s.json(w, a, true)
}

type pushEntry struct{ before, sha, actor, kind string }

// pushed logs that actor pushed sha to ref of repo, as GitHub's activity
// log would.
func (s *sites) pushed(repo, ref, sha, actor string) {
	if s.pushLog == nil {
		s.pushLog = map[string][]pushEntry{}
	}
	s.pushLog[repo+" "+ref] = append(s.pushLog[repo+" "+ref], pushEntry{s.before(repo, ref, sha), sha, actor, "push"})
}

func (s *sites) activityLog(w http.ResponseWriter, r *http.Request) {
	repo, ref := r.PathValue("owner")+"/"+r.PathValue("repo"), r.URL.Query().Get("ref")
	s.mu.Lock()
	log := s.pushLog[repo+" "+ref]
	var out []map[string]any
	for i := len(log) - 1; i >= 0; i-- { // newest first
		// GitHub names the actor by id too: the PR author's, here.
		var id int64
		for _, pr := range s.pulls {
			if pr.User.Login == log[i].actor {
				id = pr.User.ID
			}
		}
		out = append(out, map[string]any{"ref": ref, "before": log[i].before, "after": log[i].sha, "activity_type": log[i].kind,
			"actor": map[string]any{"login": log[i].actor, "id": id}})
	}
	s.mu.Unlock()
	s.json(w, out, false)
}

func (s *sites) listPulls(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []*github.PullRequest{}
	for _, n := range sortedKeys(s.pulls) {
		if pr := s.pulls[n]; r.URL.Query().Get("state") == pr.State {
			out = append(out, pr)
		}
	}
	s.json(w, out, false)
}

func (s *sites) getPull(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pr := s.pulls[num(r)]
	if pr == nil {
		http.NotFound(w, r)
		return
	}
	s.json(w, pr, false)
}

func (s *sites) updatePull(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pr := s.pulls[num(r)]
	s.calls = append(s.calls, fmt.Sprintf("update #%d", num(r)))
	if s.refusePulls[num(r)] {
		http.Error(w, `{"message":"Validation Failed"}`, http.StatusUnprocessableEntity)
		return
	}
	var u github.PullUpdate
	json.NewDecoder(r.Body).Decode(&u)
	if u.State != nil {
		pr.State = *u.State
	}
	if u.Base != nil {
		pr.Base.Ref = *u.Base
	}
	if u.Title != nil {
		pr.Title = *u.Title
	}
	if u.Body != nil {
		pr.Body = *u.Body
	}
	s.json(w, pr, false)
}

func (s *sites) issueEvents(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.json(w, append([]github.IssueEvent{}, s.events[num(r)]...), false)
}

func (s *sites) createComment(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var in struct{ Body string }
	json.NewDecoder(r.Body).Decode(&in)
	n := num(r)
	s.comments[n] = append(s.comments[n], in.Body)
	s.nextID++
	s.json(w, github.IssueComment{ID: s.nextID, Body: in.Body}, false)
}

// combinedStatus answers GitHub's combined status: the latest of each
// context.
func (s *sites) combinedStatus(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	latest := []github.Status{}
	seen := map[string]bool{}
	all := s.statuses[r.PathValue("sha")]
	for i := len(all) - 1; i >= 0; i-- {
		if !seen[all[i].Context] {
			seen[all[i].Context] = true
			latest = append(latest, all[i])
		}
	}
	s.json(w, map[string]any{"statuses": latest}, false)
}

func (s *sites) createStatus(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var st github.Status
	json.NewDecoder(r.Body).Decode(&st)
	s.statuses[r.PathValue("sha")] = append(s.statuses[r.PathValue("sha")], st)
	s.json(w, st, false)
}

func (s *sites) unstack(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unstacks = append(s.unstacks, num(r))
	for _, pr := range s.pulls {
		if pr.Stack != nil && pr.Stack.Number == num(r) {
			pr.Stack = nil
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// code is a Code against the sites, with change state in store.
func (s *sites) code(ctx context.Context) (*Code, *state.Store) {
	s.t.Helper()
	m := s.mirror(ctx)
	store := &state.Store{Repo: m}
	return &Code{Project: "p", Gerrit: s.gerritClient(), GitHub: s.githubClient(), GitHubURL: filepath.Join(s.dir, "github.git"),
		Mirror: m, Store: store, DefaultBranch: "main", Logger: slog.Default(), BridgeLogin: "bot",
		Identity: &Users{Overrides: map[string]string{"austin": "austin", "brt": "brt"}},
		// PRs opened as a change's owner: here, on the same fake GitHub,
		// noting whose (s.openedAs).
		OpenAs: func(_ context.Context, account int) (PullOpener, bool, error) {
			return openedAs{s, account}, true, nil
		}}, store
}

// openedAs opens PRs on the sites' GitHub as Gerrit account account.
type openedAs struct {
	s       *sites
	account int
}

func (o openedAs) CreatePull(ctx context.Context, p github.NewPull) (*github.PullRequest, error) {
	pr, err := o.s.githubClient().CreatePull(ctx, p)
	if err == nil {
		if o.s.openedBy == nil {
			o.s.openedBy = map[int]int{}
		}
		o.s.openedBy[pr.Number] = o.account
	}
	return pr, err
}

func (s *sites) save(ctx context.Context, store *state.Store, n int, st *state.Change) {
	s.t.Helper()
	if err := store.Save(ctx, n, st, "test"); err != nil {
		s.t.Fatal(err)
	}
}

// noneBelow is a belowReader for tests whose commits are made up: each
// patch set sits right on its branch. It opts a test out of the check of
// the code below (parentsTrusted never runs): those tests are of the
// patch set's own code; the sites-based ones check what is below.
type noneBelow struct{}

func (noneBelow) parentsOf(context.Context, string) ([]string, error)             { return nil, nil }
func (noneBelow) inBranch(context.Context, string, string) (bool, error)          { return true, nil }
func (noneBelow) changesOf(context.Context, string) ([]gerrit.ChangeInfo, error)  { return nil, nil }
func (noneBelow) onRepoBranch(context.Context, int, string, string) (bool, error) { return false, nil }
func (noneBelow) headOf(context.Context, int) (string, error)                     { return "", nil }
