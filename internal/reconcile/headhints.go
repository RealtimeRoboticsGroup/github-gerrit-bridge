package reconcile

import (
	"sync"
	"time"
)

// HeadHints are PR heads GitHub's branch has that its PR does not show
// yet. GitHub moves the branch of every PR above a merge in a stack
// within seconds, and its PR (head, mergeability, events, CI) usually
// follows within seconds more, but at times only 20 minutes or more
// later (seen 2026-11-28), its activity log lagging too. A /submit
// waiting on such a PR asks the importer to look (Look); the importer
// reads the branch from git, which has it, and records where it is
// (Set); it then imports that as the PR's head, with all its usual
// checks, and the /submit merges there (For), while the PR still shows
// the head before.
type HeadHints struct {
	mu    sync.Mutex
	hints map[int]headHint
}

type headHint struct {
	from  string // the head the PR shows
	to    string // its branch's head, once looked at ("" until)
	at    time.Time
	asked time.Time // when a look was last asked for
	found time.Time // when to was found
	// ran is whether CI was run on to (Run): once, however long it waits.
	ran bool
}

// headHintAge is how long a hint is kept: GitHub catches up in far less.
const headHintAge = 2 * time.Hour

// lookAgain is how soon a look that found nothing is asked for again.
const lookAgain = 2 * time.Minute

func (h *HeadHints) get(pr int, shown string, now time.Time) (headHint, bool) {
	hint, ok := h.hints[pr]
	if ok && (hint.from != shown || now.Sub(hint.at) > headHintAge) {
		// Caught up, or moved on again: the PR shows the truth.
		delete(h.hints, pr)
		ok = false
	}
	return hint, ok
}

// Look asks the importer to look at PR pr's branch, the PR showing head
// shown. ask is whether to have it look now: not if it was asked within
// lookAgain, nor once it found the branch moved on.
func (h *HeadHints) Look(pr int, shown string, now time.Time) (ask bool) {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.hints == nil {
		h.hints = map[int]headHint{}
	}
	hint, ok := h.get(pr, shown, now)
	switch {
	case !ok:
		hint = headHint{from: shown, at: now}
	case hint.to != "" || now.Sub(hint.asked) < lookAgain:
		return false
	}
	hint.asked = now
	h.hints[pr] = hint
	return true
}

// Looking reports whether PR pr, showing shown, is to be looked at.
func (h *HeadHints) Looking(pr int, shown string, now time.Time) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.get(pr, shown, now)
	return ok
}

// Set records that PR pr, showing shown, has its branch at to.
func (h *HeadHints) Set(pr int, shown, to string, now time.Time) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.hints == nil {
		h.hints = map[int]headHint{}
	}
	hint, ok := h.get(pr, shown, now)
	if !ok {
		hint = headHint{from: shown, at: now}
	}
	if hint.to != to {
		hint.to, hint.found, hint.ran = to, now, false
	}
	h.hints[pr] = hint
}

// ciGrace is how long CI has to start on its own on a head found on a
// lagging PR's branch before the bridge runs it (Run): GitHub starts it
// within seconds of a push it makes itself, but only as its PR catches
// up after a restack it lags on.
const ciGrace = 30 * time.Second

// Run reports whether to run CI now on the head PR pr's branch was found
// at, the PR showing shown: once per head, ciGrace after it was found.
func (h *HeadHints) Run(pr int, shown string, now time.Time) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	hint, ok := h.get(pr, shown, now)
	if !ok || hint.to == "" || hint.to == shown || hint.ran || now.Sub(hint.found) < ciGrace {
		return false
	}
	hint.ran = true
	h.hints[pr] = hint
	return true
}

// For is the head PR pr's branch is at, if the PR shows shown and its
// branch was found moved on from there.
func (h *HeadHints) For(pr int, shown string, now time.Time) (string, bool) {
	if h == nil {
		return "", false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	hint, ok := h.get(pr, shown, now)
	return hint.to, ok && hint.to != "" && hint.to != shown
}
