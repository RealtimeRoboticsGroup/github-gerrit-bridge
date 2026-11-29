package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

// Protections is what GitHub protects in the repository, read once, for
// an import pass to ask of every open PR's branch: BranchProtected's two
// calls per branch (on every reconcile, for every open PR) made a
// reconcile of a repository with 97 open PRs take minutes.
//
// It answers only where it is sure. Classic protection is read as
// BranchProtected reads it (the protected branches GitHub lists). Rulesets
// are matched here, against their ref_name patterns; where GitHub's
// matching is not known to the bridge (whether * crosses /, case, a
// character class, a condition other than the ref's), every plausible
// reading is tried, and the branch is left to BranchProtected unless all
// agree.
type Protections struct {
	classic map[string]bool
	// rulesets are the active branch rulesets with rules.
	rulesets []refCondition
	// unsure: something about the rulesets was not understood (or not
	// readable); BranchProtected decides each branch.
	unsure        bool
	defaultBranch string
}

type refCondition struct {
	Include []string `json:"include"`
	Exclude []string `json:"exclude"`
}

// BranchProtections reads what GitHub protects in the repository.
func (c *Client) BranchProtections(ctx context.Context) (*Protections, error) {
	p := &Protections{classic: map[string]bool{}}
	branches, err := list[struct {
		Name string `json:"name"`
	}](ctx, c, c.RepoPath("branches?protected=true"))
	if err != nil {
		return nil, err
	}
	for _, b := range branches {
		p.classic[b.Name] = true
	}
	var repo struct {
		DefaultBranch string `json:"default_branch"`
	}
	if _, err := c.Do(ctx, http.MethodGet, c.RepoPath(""), nil, &repo); err != nil {
		return nil, err
	}
	p.defaultBranch = repo.DefaultBranch
	type summary struct {
		ID          int64  `json:"id"`
		Target      string `json:"target"`
		Enforcement string `json:"enforcement"`
	}
	sums, err := list[summary](ctx, c, c.RepoPath("rulesets?includes_parents=true"))
	var ae *APIError
	if errors.As(err, &ae) && (ae.Status == http.StatusForbidden || ae.Status == http.StatusNotFound) {
		p.unsure = true // not readable: each branch asks GitHub
		return p, nil
	}
	if err != nil {
		return nil, err
	}
	for _, s := range sums {
		if s.Enforcement != "active" || s.Target == "tag" {
			continue // only active rules apply (rules/branches lists those)
		}
		if s.Target != "branch" && s.Target != "" {
			p.unsure = true // push rulesets, or a target new to the bridge
			continue
		}
		var rs struct {
			Rules      []json.RawMessage          `json:"rules"`
			Conditions map[string]json.RawMessage `json:"conditions"`
		}
		_, err := c.Do(ctx, http.MethodGet, c.RepoPath(fmt.Sprintf("rulesets/%d?includes_parents=true", s.ID)), nil, &rs)
		if errors.As(err, &ae) && (ae.Status == http.StatusForbidden || ae.Status == http.StatusNotFound) {
			p.unsure = true
			continue
		}
		if err != nil {
			return nil, err
		}
		if len(rs.Rules) == 0 {
			continue
		}
		var ref refCondition
		understood := len(rs.Conditions) == 1 && rs.Conditions["ref_name"] != nil &&
			json.Unmarshal(rs.Conditions["ref_name"], &ref) == nil
		if !understood {
			// No ref condition, or one on the repository's name, property
			// or ID (an organization's ruleset): not the bridge's to judge.
			p.unsure = true
			continue
		}
		p.rulesets = append(p.rulesets, ref)
	}
	return p, nil
}

// Protected reports whether GitHub protects branch, and whether it is
// sure: when it is not, BranchProtected decides.
func (p *Protections) Protected(branch string) (protected, sure bool) {
	if p.classic[branch] {
		return true, true
	}
	if p.unsure {
		return false, false
	}
	ref := "refs/heads/" + branch
	for _, rs := range p.rulesets {
		in, ok := p.matchesAny(rs.Include, ref)
		if !ok {
			return false, false
		}
		if !in {
			continue
		}
		out, ok := p.matchesAny(rs.Exclude, ref)
		if !ok {
			return false, false
		}
		if !out {
			return true, true
		}
	}
	return false, true
}

// matchesAny reports whether ref matches any of the patterns, and whether
// every reading of them agrees.
func (p *Protections) matchesAny(patterns []string, ref string) (match, sure bool) {
	for _, pat := range patterns {
		m, ok := p.matches(pat, ref)
		if !ok {
			return false, false
		}
		if m {
			return true, true
		}
	}
	return false, true
}

// globChars are the characters of a pattern matched literally; anything
// else but * leaves the bridge unsure.
var globChars = regexp.MustCompile(`^[A-Za-z0-9._/*-]*$`)

func (p *Protections) matches(pat, ref string) (match, sure bool) {
	switch pat {
	case "~ALL":
		return true, true
	case "~DEFAULT_BRANCH":
		return p.defaultBranch != "" && ref == "refs/heads/"+p.defaultBranch, p.defaultBranch != ""
	}
	if !strings.HasPrefix(pat, "refs/heads/") || !globChars.MatchString(pat) {
		return false, false
	}
	first := true
	for _, starCrosses := range []bool{false, true} {
		for _, doubleCrosses := range []bool{false, true} {
			for _, fold := range []bool{false, true} {
				m := globRegexp(pat, starCrosses, doubleCrosses, fold).MatchString(ref)
				if first {
					match, first = m, false
				} else if m != match {
					return false, false
				}
			}
		}
	}
	return match, true
}

// globRegexp is pat as a regexp, read one way: whether * and ** each
// match a /, and whether case matters.
func globRegexp(pat string, starCrosses, doubleCrosses, fold bool) *regexp.Regexp {
	var b strings.Builder
	if fold {
		b.WriteString("(?i)")
	}
	b.WriteString("^")
	for i := 0; i < len(pat); i++ {
		switch {
		case strings.HasPrefix(pat[i:], "**"):
			if doubleCrosses {
				b.WriteString(".*")
			} else {
				b.WriteString("[^/]*")
			}
			i++
		case pat[i] == '*':
			if starCrosses {
				b.WriteString(".*")
			} else {
				b.WriteString("[^/]*")
			}
		default:
			b.WriteString(regexp.QuoteMeta(pat[i : i+1]))
		}
	}
	b.WriteString("$")
	return regexp.MustCompile(b.String())
}
