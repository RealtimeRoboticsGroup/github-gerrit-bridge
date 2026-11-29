package github

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// protectionsSite serves a repository with the given protected branches
// and rulesets (by ID, as GitHub's GET of one answers).
func protectionsSite(t *testing.T, protected []string, rulesets map[int]map[string]any, listStatus int) *Client {
	return newClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/o/r/branches":
			if r.URL.Query().Get("protected") != "true" {
				t.Errorf("listed branches without protected=true: %s", r.URL)
			}
			var out []map[string]any
			for _, b := range protected {
				out = append(out, map[string]any{"name": b, "protected": true})
			}
			json.NewEncoder(w).Encode(out)
		case r.URL.Path == "/repos/o/r":
			json.NewEncoder(w).Encode(map[string]any{"default_branch": "trunk"})
		case r.URL.Path == "/repos/o/r/rulesets":
			if listStatus != 0 {
				http.Error(w, `{"message":"no"}`, listStatus)
				return
			}
			var out []map[string]any
			for id := 1; id <= len(rulesets); id++ {
				rs := rulesets[id]
				out = append(out, map[string]any{"id": id, "target": rs["target"], "enforcement": rs["enforcement"]})
			}
			json.NewEncoder(w).Encode(out)
		case strings.HasPrefix(r.URL.Path, "/repos/o/r/rulesets/"):
			var id int
			for i, s := range []string{"1", "2", "3", "4", "5"} {
				if r.URL.Path == "/repos/o/r/rulesets/"+s {
					id = i + 1
				}
			}
			json.NewEncoder(w).Encode(rulesets[id])
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	})
}

func ruleset(include []string, exclude ...string) map[string]any {
	return map[string]any{
		"target": "branch", "enforcement": "active",
		"rules":      []map[string]string{{"type": "update"}},
		"conditions": map[string]any{"ref_name": map[string]any{"include": include, "exclude": exclude}},
	}
}

// What GitHub protects is read once (classic protection and rulesets),
// and each branch answered from it, sure only where every reading of
// GitHub's patterns agrees (team1868's two rulesets: the default branch,
// and refs/heads/gerrit-base/**).
func TestProtectionsAnswerWhereSure(t *testing.T) {
	c := protectionsSite(t, []string{"production"}, map[int]map[string]any{
		1: ruleset([]string{"~DEFAULT_BRANCH"}),
		2: ruleset([]string{"refs/heads/gerrit-base/**"}),
		3: ruleset([]string{"refs/heads/release-*"}, "refs/heads/release-old"),
		4: {"target": "branch", "enforcement": "evaluate", "rules": []map[string]string{{"type": "update"}},
			"conditions": map[string]any{"ref_name": map[string]any{"include": []string{"~ALL"}}}},
		5: {"target": "tag", "enforcement": "active"},
	}, 0)
	p, err := c.BranchProtections(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		branch          string
		protected, sure bool
	}{
		{"production", true, true}, // classic
		{"trunk", true, true},      // ~DEFAULT_BRANCH
		{"main", false, true},
		{"gerrit-base/I0123", true, true},
		{"gerrit/I0123", false, true},
		{"gerrit-basement", false, true},
		{"release-1", true, true},
		{"release-old", false, true}, // excluded
		{"feature", false, true},     // an evaluate ruleset blocks nothing
		// Whether * crosses / is not the bridge's to say: GitHub decides.
		{"release-1/hotfix", false, false},
		// Nor whether case matters.
		{"Release-1", false, false},
		{"GERRIT-BASE/I0123", false, false},
	} {
		protected, sure := p.Protected(tc.branch)
		if protected != tc.protected || sure != tc.sure {
			t.Errorf("Protected(%q) = %v, %v, want %v, %v", tc.branch, protected, sure, tc.protected, tc.sure)
		}
	}
}

// What the bridge does not understand of a ruleset leaves every branch
// (but a classically protected one) to GitHub's own answer.
func TestProtectionsUnsureOfWhatTheyDoNotUnderstand(t *testing.T) {
	for name, tc := range map[string]struct {
		rulesets   map[int]map[string]any
		listStatus int
	}{
		"rulesets unreadable": {listStatus: http.StatusForbidden},
		"rulesets not found":  {listStatus: http.StatusNotFound},
		"a push ruleset":      {rulesets: map[int]map[string]any{1: {"target": "push", "enforcement": "active"}}},
		"a repository condition": {rulesets: map[int]map[string]any{1: {"target": "branch", "enforcement": "active",
			"rules": []map[string]string{{"type": "update"}},
			"conditions": map[string]any{
				"ref_name":        map[string]any{"include": []string{"refs/heads/x"}},
				"repository_name": map[string]any{"include": []string{"r"}},
			}}}},
		"no ref condition": {rulesets: map[int]map[string]any{1: {"target": "branch", "enforcement": "active",
			"rules": []map[string]string{{"type": "update"}}, "conditions": map[string]any{}}}},
	} {
		t.Run(name, func(t *testing.T) {
			p, err := protectionsSite(t, []string{"production"}, tc.rulesets, tc.listStatus).BranchProtections(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if protected, sure := p.Protected("feature"); protected || sure {
				t.Errorf("feature: %v, %v, want unsure", protected, sure)
			}
			if protected, sure := p.Protected("production"); !protected || !sure {
				t.Errorf("production: %v, %v, want protected", protected, sure)
			}
		})
	}
}

// A pattern with more than literal characters and * (a class, ?, an
// escape) is GitHub's to match.
func TestProtectionsUnsureOfPatternsTheyDoNotRead(t *testing.T) {
	for _, pat := range []string{"refs/heads/release-?", "refs/heads/release-[0-9]", `refs/heads/a\*`, "refs/heads/{a,b}", "release-*"} {
		p := &Protections{rulesets: []refCondition{{Include: []string{pat}}}}
		if protected, sure := p.Protected("feature"); protected || sure {
			t.Errorf("%s: Protected(feature) = %v, %v, want unsure", pat, protected, sure)
		}
	}
	// An unsure exclude is unsure too.
	p := &Protections{rulesets: []refCondition{{Include: []string{"~ALL"}, Exclude: []string{"refs/heads/feat?re"}}}}
	if protected, sure := p.Protected("feature"); protected || sure {
		t.Errorf("unsure exclude: %v, %v, want unsure", protected, sure)
	}
	// And ~DEFAULT_BRANCH, with no default branch known.
	p = &Protections{rulesets: []refCondition{{Include: []string{"~DEFAULT_BRANCH"}}}}
	if protected, sure := p.Protected("main"); protected || sure {
		t.Errorf("no default branch: %v, %v, want unsure", protected, sure)
	}
}

// A ruleset with no rules protects nothing (rules/branches lists none).
func TestProtectionsRulesetWithoutRules(t *testing.T) {
	rs := ruleset([]string{"~ALL"})
	rs["rules"] = []map[string]string{}
	p, err := protectionsSite(t, nil, map[int]map[string]any{1: rs}, 0).BranchProtections(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if protected, sure := p.Protected("feature"); protected || !sure {
		t.Errorf("Protected(feature) = %v, %v, want not, sure", protected, sure)
	}
}
