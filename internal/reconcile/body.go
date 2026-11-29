package reconcile

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// The PR body is the commit message (minus its subject, which is the
// title) followed by a block the bridge owns (design §6.0). The block is
// rewritten on every reconcile; the part above it is rewritten only when
// the commit message changes, so edits made on GitHub survive until the
// next commit-message edit in Gerrit.
const (
	linksStart = "<!-- bridge:links -->"
	linksEnd   = "<!-- /bridge:links -->"
)

// messageBody is the commit message without its subject paragraph and
// the trailers the PR has no use for.
func messageBody(message string) string {
	message = strings.ReplaceAll(message, "\r\n", "\n")
	if i := strings.Index(message, "\n\n"); i >= 0 {
		// Change-Id and sign-offs are Gerrit's business, not the PR's.
		return strings.TrimSpace(bridgeTrailers.ReplaceAllString(message[i+2:], ""))
	}
	return ""
}

// splitBody splits a PR body into the part before the links block and
// whether a block was present.
func splitBody(body string) (user string, hasBlock bool) {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	// The bridge's block is the last thing in the body.
	i := strings.LastIndex(body, linksStart)
	if i < 0 {
		return strings.TrimSpace(body), false
	}
	return strings.TrimSpace(body[:i]), true
}

func hashString(s string) string {
	h := sha256.Sum256([]byte(s))
	return fmt.Sprintf("%x", h[:8])
}

// chainEntry is one line of the relation chain in the links block.
type chainEntry struct {
	Change   int
	PatchSet int
	URL      string
	PR       int
	Subject  string
	This     bool
}

// gerritLogo is Gerrit's favicon (the same file every Gerrit serves), from
// Gerrit's own review site; GitHub proxies it, so viewers do not load it
// from there. The test instance's Gerrit is not reachable from GitHub.
const gerritLogo = `<img src="https://gerrit-review.googlesource.com/favicon.ico" alt="Gerrit" height="16" align="absmiddle">`

// githubLogo is GitHub's favicon, marking the PR links.
const githubLogo = `<img src="https://github.githubassets.com/favicons/favicon.png" alt="GitHub" height="16" align="absmiddle">`

// linksBlock renders the bridge-owned block, for a PR of GitHub
// repository repo (owner/name).
func linksBlock(repo, changeURL string, number, patchSet int, chain []chainEntry, note string) string {
	var b strings.Builder
	b.WriteString(linksStart + "\n---\n")
	if len(chain) == 0 {
		chain = []chainEntry{{Change: number, PatchSet: patchSet, URL: changeURL, This: true}}
	}
	// The relation chain, top first as Gerrit lists it, even for a single
	// change: its own line is this PR's link to Gerrit.
	b.WriteString("**Relation chain**\n\n")
	var lines []string
	shown, below, above := chain, 0, 0
	if len(chain) > maxChainLinks {
		i := slices.IndexFunc(chain, func(e chainEntry) bool { return e.This })
		below = max(0, min(i-maxChainLinks/2, len(chain)-maxChainLinks))
		shown, above = chain[below:below+maxChainLinks], len(chain)-below-maxChainLinks
	}
	if above > 0 {
		lines = append(lines, fmt.Sprintf("… %d more above, in Gerrit", above))
	}
	for _, e := range slices.Backward(shown) {
		title := e.Subject
		if title == "" {
			title = fmt.Sprintf("change %d", e.Change)
		}
		line := fmt.Sprintf("[%s, patch set %d](%s/%d)", inlineName(shorten(title, maxLinkTitle)), e.PatchSet, e.URL, e.PatchSet)
		switch {
		case e.PR != 0:
			line += fmt.Sprintf(" (%s %s)", githubLogo, prLink(repo, e.PR))
		case !e.This:
			line += " (no PR yet)"
		}
		if e.This {
			line = "**" + line + "** ← this PR"
		}
		lines = append(lines, gerritLogo+" "+line)
	}
	if below > 0 {
		lines = append(lines, fmt.Sprintf("… %d more below, in Gerrit", below))
	}
	// GitHub keeps line breaks in PR bodies.
	b.WriteString(strings.Join(lines, "\n") + "\n")
	if note != "" {
		b.WriteString("\n" + note + "\n")
	}
	b.WriteString(linksEnd)
	return b.String()
}

// prLink links PR pr of repo as "#pr", by way of redirect.github.com:
// GitHub adds a "mentioned this" entry to the timeline of every PR a
// description references (#pr, or a github.com link), and each PR's
// chain lists every other's, rewritten as the chain changes, so the
// timelines filled with them. A link to GitHub's redirector is no
// reference, and still opens the PR.
func prLink(repo string, pr int) string {
	return fmt.Sprintf("[#%d](https://redirect.github.com/%s/pull/%d)", pr, repo, pr)
}

// composeBody returns the PR body for a commit message: its description
// (without its subject and the bridge's trailers) and the links block, and
// the description's hash.
func composeBody(message, block string) (body, hash string) {
	want := forGitHub(messageBody(message))
	hash = hashString(want)
	if want == "" {
		return block, hash
	}
	return fitForGitHub(want, maxPRBody-len(block)-2) + "\n\n" + block, hash
}

// maxPRBody bounds a PR description, in bytes: GitHub refuses one over
// 65,536 characters, and a PR it refuses must not stop its branch. Each
// chain link's title in the block is bounded too (maxLinkTitle runes).
const (
	maxPRBody    = 60000
	maxLinkTitle = 200
)

// maxChainLinks bounds the relation chain a PR shows to the changes
// nearest its own (fourth audit: anyone can stack changes on someone's,
// and each is a line in the description of every PR in the chain, which
// GitHub would refuse once long enough).
const maxChainLinks = 15

const tooLongForGitHub = "\n\n[… too long for GitHub; the rest is in Gerrit]"

// shorten cuts s to at most n runes, marking the cut.
func shorten(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}
