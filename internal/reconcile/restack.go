package reconcile

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/AustinSchuh/github-gerrit-bridge/internal/gerrit"
	"github.com/AustinSchuh/github-gerrit-bridge/internal/state"
)

// Holds are the changes a /submit climbing its chain has rebased alone
// (docs/no-stacks.md): the chain above each waits for the climb, rather
// than being rebased after every merge (n merges, each rebasing the
// layers left: O(n²) patch sets and CI runs). The climb holds the next
// layer before it merges the one below, and lets go once it is merged or
// stopped. In memory: after a restart nothing is held, and the rule
// (Code.restack) rebases the rest.
type Holds struct {
	mu   sync.Mutex
	held map[int]int64 // change -> the /submit comment holding it
}

// Hold holds change n for the /submit comment by.
func (h *Holds) Hold(n int, by int64) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held == nil {
		h.held = map[int]int64{}
	}
	h.held[n] = by
}

// Release lets go of change n.
func (h *Holds) Release(n int) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.held, n)
}

// ReleaseAll lets go of every change the /submit comment by holds.
func (h *Holds) ReleaseAll(by int64) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for n, b := range h.held {
		if b == by {
			delete(h.held, n)
		}
	}
}

// all is the changes held now.
func (h *Holds) all() map[int]bool {
	out := map[int]bool{}
	if h == nil {
		return out
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for n := range h.held {
		out[n] = true
	}
	return out
}

// Held reports whether change n is held.
func (h *Holds) Held(n int) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.held[n]
	return ok
}

// restack rebases in Gerrit what GitHub's restack moved when the bridge
// made stacks (docs/no-stacks.md, GitHub-owned branches with
// github.stacks false): every open Gerrit-born change standing on a patch
// set of a merged change, or on the patch set the bridge rebased the
// change below away from alone (RestackedFrom: its restack, not finished,
// once the climb lets go or after a restart), with the chain of
// Gerrit-born changes above it, on each uploader's behalf (rebase:chain on
// each top; on 3.14 it puts each on the current patch set of the change
// below, whichever it stood on). A change a climb holds is rebased alone,
// and what stands on it left for the climb. The export then pushes the
// new patch sets: pushes of the bridge's own.
//
// A rebase Gerrit refuses (a conflict, say) leaves the chain as it is,
// with a notice on the change, once per patch set, to rebase it in
// Gerrit; rule 2 then freezes the PR above it, as for any outdated
// parent. GitHub-born changes are not rebased (their branches are their
// authors'), nor what stands on one: Gerrit decides there. It reports
// whether it rebased anything.
func (c *Code) restack(ctx context.Context, s *Snapshot) (bool, error) {
	if !s.GitHubOwned || !s.NoStacks {
		return false, nil
	}
	// The change each patch set belongs to, and each open change's
	// current one.
	owner := map[string]int{}
	for m, st := range s.State {
		for _, r := range st.Revisions {
			owner[r.GerritSHA] = m
		}
	}
	current := map[string]int{}
	for m, ch := range s.Changes {
		owner[ch.Revision] = m
		if ch.Status == "NEW" {
			current[ch.Revision] = m
		}
	}
	ours := func(n int) bool {
		ch := s.Changes[n]
		return ch != nil && ch.Status == "NEW" && !ch.Private && !s.githubBorn(n)
	}
	merged := func(m int) bool {
		if ch := s.Changes[m]; ch != nil && ch.Status == "MERGED" {
			return true
		}
		st := s.State[m]
		return st != nil && st.State.Lifecycle == "MERGED"
	}
	// moved reports whether n stands where the bridge's restack would
	// move it on from: on a merged change's patch set, or on the one the
	// bridge rebased an open change away from alone (not held now).
	moved := func(n int) bool {
		p := s.Changes[n].Parent
		if s.OnBranch[p] {
			return false
		}
		m, ok := owner[p]
		if !ok || m == n {
			return false
		}
		if merged(m) {
			return true
		}
		below, st := s.Changes[m], s.State[m]
		return below != nil && below.Status == "NEW" && st != nil && st.State.RestackedFrom == p && !c.Holds.Held(m)
	}
	// Above each change, the open changes on its current patch set.
	children := map[int][]int{}
	for _, n := range sortedKeys(s.Changes) {
		if ch := s.Changes[n]; ch.Status == "NEW" {
			if m, ok := current[ch.Parent]; ok && m != n {
				children[m] = append(children[m], n)
			}
		}
	}
	// tops are the tops of the chains of Gerrit-born changes above n
	// (n itself if none).
	var tops func(n int, seen map[int]bool) []int
	tops = func(n int, seen map[int]bool) []int {
		if seen[n] {
			return nil
		}
		seen[n] = true
		var out []int
		for _, k := range children[n] {
			if ours(k) {
				out = append(out, tops(k, seen)...)
			}
		}
		if len(out) == 0 {
			out = []int{n}
		}
		return out
	}
	did := false
	for _, n := range sortedKeys(s.Changes) {
		if !ours(n) || !moved(n) {
			continue
		}
		ch := s.Changes[n]
		var calls []string
		if c.Holds.Held(n) {
			calls = []string{fmt.Sprintf("changes/%d/rebase", n)}
		} else {
			for _, top := range tops(n, map[int]bool{}) {
				calls = append(calls, fmt.Sprintf("changes/%d/rebase:chain", top))
			}
		}
		for _, call := range calls {
			err := c.Gerrit.Do(ctx, http.MethodPost, call, map[string]any{"on_behalf_of_uploader": true}, nil)
			var ge *gerrit.Error
			switch {
			case err == nil:
				c.Logger.Info("rebased in Gerrit what stood on a merged change", "change", n, "call", call)
				did = true
				if c.Holds.Held(n) {
					if err := c.updateState(ctx, n, "rebased alone for /submit", func(st *state.Change) { st.State.RestackedFrom = ch.Revision }); err != nil {
						return did, err
					}
				}
			case errors.As(err, &ge) && ge.Status == http.StatusConflict && strings.Contains(ge.Body, "up to date"):
				// Done already (by Gerrit's Rebase button, say).
			case errors.As(err, &ge) && ge.Status >= 400 && ge.Status < 500:
				c.Logger.Warn("Gerrit would not rebase what stood on a merged change (the bridge's group needs Rebase on refs/heads/*); left as it is",
					"change", n, "call", call, "err", err)
				if st := s.State[n]; st == nil || st.State.RestackNotice != ch.PatchSet {
					msg := "The change below this one merged, and Gerrit would not rebase this one onto it for you: rebase it in Gerrit."
					if ge.Status == http.StatusConflict {
						msg = "The change below this one merged, and rebasing this one onto it conflicts: rebase it in Gerrit."
					}
					if c.notice(ctx, n, ch, forGerrit(msg)) {
						if err := c.updateState(ctx, n, "restack notice", func(st *state.Change) { st.State.RestackNotice = ch.PatchSet }); err != nil {
							return did, err
						}
					}
				}
			default:
				return did, fmt.Errorf("rebasing change %d (%s): %w", n, call, err)
			}
		}
	}
	return did, nil
}

// heldBelow reports whether a change standing on parent stands on an
// older patch set of a change a climb holds: rule 2 leaves its PR where
// it is, for the climb (the held change's new patch set descends on
// GitHub from the head it is based on, so its diff stays its own).
func (s *Snapshot) heldBelow(parent string) bool {
	for m := range s.Held {
		if st := s.State[m]; st != nil && slices.ContainsFunc(st.Revisions, func(r state.Revision) bool { return r.GerritSHA == parent }) {
			return true
		}
	}
	return false
}
