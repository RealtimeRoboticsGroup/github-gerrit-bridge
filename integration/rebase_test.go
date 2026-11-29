package integration

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AustinSchuh/github-gerrit-bridge/internal/gerrit"
	"github.com/AustinSchuh/github-gerrit-bridge/internal/testgerrit"
)

// docs/no-stacks.md, on a real Gerrit: once a change merges (here: a
// commit with its Change-Id pushed to the branch, as Follow brings
// GitHub's squash), the bridge rebases the chain above it in Gerrit on
// its uploader's behalf. On 3.14 that needs Rebase (or Submit) on the
// branch; each new patch set is its uploader's, really the bridge's,
// changing no code (NO_CHANGE when the squash has the merged patch set's
// tree, else TRIVIAL_REBASE), and the +2s are kept. A chain up to date
// is a 409; one change rebased alone leaves the one above it be, and
// rebase:chain on that one then puts it on the rebased one's current
// patch set.
func TestRebaseChainOnBehalfOfUploader(t *testing.T) {
	ctx := context.Background()
	const proj = "rebase-chain"
	if err := srv.CreateProject(ctx, proj); err != nil {
		t.Fatal(err)
	}
	var group struct {
		ID string `json:"id"`
	}
	if err := srv.Admin.Do(ctx, http.MethodGet, "groups/"+url.PathEscape(testgerrit.BridgeGroup), nil, &group); err != nil {
		t.Fatal(err)
	}
	grant := func(perms map[string]any) {
		t.Helper()
		if err := srv.Admin.Do(ctx, http.MethodPost, "projects/"+proj+"/access", map[string]any{
			"add": map[string]any{"refs/heads/*": map[string]any{"permissions": perms}},
		}, nil); err != nil {
			t.Fatal(err)
		}
	}
	allow := map[string]any{"rules": map[string]any{group.ID: map[string]any{"action": "ALLOW"}}}
	// Following GitHub's branch: as for TestGitHubOwnedOnGerrit.
	grant(map[string]any{
		"push":           map[string]any{"rules": map[string]any{group.ID: map[string]any{"action": "ALLOW", "force": true}}},
		"forgeAuthor":    allow,
		"forgeCommitter": allow,
	})

	// Alice's chain A <- B <- C, in one push.
	work := t.TempDir()
	gitIn(t, work, env.Alice, "init", "-q")
	gitIn(t, work, env.Alice, "fetch", "-q", srv.URL+"/a/"+proj, "refs/heads/main")
	base := gitIn(t, work, env.Alice, "rev-parse", "FETCH_HEAD")
	gitIn(t, work, env.Alice, "checkout", "-q", base)
	ids := map[string]string{"a": "I" + strings.Repeat("a", 40), "b": "I" + strings.Repeat("b", 40), "c": "I" + strings.Repeat("c", 40)}
	revs := map[string]string{}
	for _, f := range []string{"a", "b", "c"} {
		os.WriteFile(filepath.Join(work, f), []byte(f+"\n"), 0o644)
		gitIn(t, work, env.Alice, "add", f)
		gitIn(t, work, env.Alice, "commit", "-q", "-m", "Add "+f+"\n\nChange-Id: "+ids[f])
		revs[f] = gitIn(t, work, env.Alice, "rev-parse", "HEAD")
	}
	gitIn(t, work, env.Alice, "push", "-q", srv.URL+"/a/"+proj, "HEAD:refs/for/main")
	type rev struct {
		Number       int                 `json:"_number"`
		Kind         string              `json:"kind"`
		Uploader     gerrit.AccountInfo  `json:"uploader"`
		RealUploader *gerrit.AccountInfo `json:"real_uploader"`
		Commit       struct {
			Parents []struct {
				Commit string `json:"commit"`
			} `json:"parents"`
		} `json:"commit"`
	}
	type change struct {
		Status          string         `json:"status"`
		CurrentRevision string         `json:"current_revision"`
		Revisions       map[string]rev `json:"revisions"`
		Labels          map[string]struct {
			All []struct {
				Username string `json:"username"`
				Value    int    `json:"value"`
			} `json:"all"`
		} `json:"labels"`
	}
	get := func(f string) (change, rev) {
		t.Helper()
		var c change
		if err := srv.Admin.Do(ctx, http.MethodGet, "changes/"+ids[f]+"?o=CURRENT_REVISION&o=CURRENT_COMMIT&o=DETAILED_LABELS&o=DETAILED_ACCOUNTS", nil, &c); err != nil {
			t.Fatal(err)
		}
		return c, c.Revisions[c.CurrentRevision]
	}
	crPlusTwo := func(c change) bool {
		for _, a := range c.Labels["Code-Review"].All {
			if a.Value == 2 {
				return true
			}
		}
		return false
	}
	// A +2 on B and C, which a trivial rebase should keep.
	for _, f := range []string{"b", "c"} {
		if err := srv.Admin.Do(ctx, http.MethodPost, "changes/"+ids[f]+"/revisions/current/review",
			map[string]any{"labels": map[string]int{"Code-Review": 2}}, nil); err != nil {
			t.Fatal(err)
		}
	}

	// A merges on GitHub: its squash, with its Change-Id, comes to main.
	gitIn(t, work, env.Alice, "checkout", "-q", base)
	os.WriteFile(filepath.Join(work, "a"), []byte("a\n"), 0o644)
	gitIn(t, work, env.Alice, "add", "a")
	gitIn(t, work, env.Alice, "commit", "-q", "-m", "Add a (#1)\n\nChange-Id: "+ids["a"])
	squash := gitIn(t, work, env.Alice, "rev-parse", "HEAD")
	gitIn(t, work, env.Bridge, "push", "-q", srv.URL+"/a/"+proj, squash+":refs/heads/main")
	if c, _ := get("a"); c.Status != "MERGED" {
		t.Fatalf("change a is %s after its squash came to main", c.Status)
	}

	bridge := &gerrit.Client{BaseURL: srv.URL, User: env.Bridge.Username, Password: env.Bridge.HTTPPassword}
	rebaseChain := func() error {
		return bridge.Do(ctx, http.MethodPost, "changes/"+ids["c"]+"/rebase:chain", map[string]any{"on_behalf_of_uploader": true}, nil)
	}
	// Without Rebase, the bridge may not.
	var ge *gerrit.Error
	if err := rebaseChain(); !errors.As(err, &ge) || ge.Status != http.StatusForbidden {
		t.Errorf("rebase:chain without Rebase: %v, want 403", err)
	}
	grant(map[string]any{"rebase": allow})
	if err := rebaseChain(); err != nil {
		t.Fatalf("rebase:chain with Rebase: %v", err)
	}
	cb, rb := get("b")
	cc, rc := get("c")
	pure := map[string]bool{"NO_CHANGE": true, "TRIVIAL_REBASE": true}
	if rb.Number != 2 || rb.Commit.Parents[0].Commit != squash || !pure[rb.Kind] {
		t.Errorf("b: patch set %d, %s, on %s: want 2, no code changed, on the squash %s", rb.Number, rb.Kind, rb.Commit.Parents[0].Commit, squash)
	}
	if rc.Number != 2 || rc.Commit.Parents[0].Commit != cb.CurrentRevision || !pure[rc.Kind] {
		t.Errorf("c: patch set %d, %s, on %s: want 2, no code changed, on b's %s", rc.Number, rc.Kind, rc.Commit.Parents[0].Commit, cb.CurrentRevision)
	}
	for f, r := range map[string]rev{"b": rb, "c": rc} {
		if r.Uploader.AccountID != env.Alice.ID || r.RealUploader == nil || r.RealUploader.AccountID != env.Bridge.ID {
			t.Errorf("%s: uploader %d, real uploader %v: want alice (%d), really the bridge (%d)", f, r.Uploader.AccountID, r.RealUploader, env.Alice.ID, env.Bridge.ID)
		}
	}
	if !crPlusTwo(cb) || !crPlusTwo(cc) {
		t.Errorf("the +2s were not kept: b %v, c %v", cb.Labels, cc.Labels)
	}

	// Again: nothing to do, a 409.
	if err := rebaseChain(); !errors.As(err, &ge) || ge.Status != http.StatusConflict || !strings.Contains(ge.Body, "up to date") {
		t.Errorf("rebase:chain of a chain up to date: %v, want 409", err)
	}

	// One layer alone: b onto a newer main leaves c on b's old patch set.
	gitIn(t, work, env.Alice, "checkout", "-q", squash)
	os.WriteFile(filepath.Join(work, "z"), []byte("z\n"), 0o644)
	gitIn(t, work, env.Alice, "add", "z")
	gitIn(t, work, env.Alice, "commit", "-q", "-m", "Something else")
	newer := gitIn(t, work, env.Alice, "rev-parse", "HEAD")
	gitIn(t, work, env.Bridge, "push", "-q", srv.URL+"/a/"+proj, newer+":refs/heads/main")
	if err := bridge.Do(ctx, http.MethodPost, "changes/"+ids["b"]+"/rebase", map[string]any{"on_behalf_of_uploader": true}, nil); err != nil {
		t.Fatalf("rebase of b alone: %v", err)
	}
	_, rb = get("b")
	_, rc2 := get("c")
	if rb.Commit.Parents[0].Commit != newer || rc2.Number != rc.Number {
		t.Errorf("rebase of b alone: b on %s (want main's %s), c at patch set %d (want %d, left)", rb.Commit.Parents[0].Commit, newer, rc2.Number, rc.Number)
	}
	// c, on b's older patch set: rebase:chain on c puts it on b's current.
	if err := rebaseChain(); err != nil {
		t.Fatalf("rebase:chain of c on b's older patch set: %v", err)
	}
	cb, rb = get("b")
	_, rc3 := get("c")
	if rc3.Number != rc.Number+1 || rc3.Commit.Parents[0].Commit != cb.CurrentRevision || rb.Number != 3 {
		t.Errorf("rebase:chain of c: c patch set %d on %s, want %d on b's current %s (b at %d, want 3, left)",
			rc3.Number, rc3.Commit.Parents[0].Commit, rc.Number+1, cb.CurrentRevision, rb.Number)
	}
}
