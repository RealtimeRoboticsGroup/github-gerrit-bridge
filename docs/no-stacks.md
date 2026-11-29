# Proposal: relation chains without GitHub stacks

Status: proposed 2026-11-28; the owner's decisions of 2026-11-28 are in.
Built behind `github.stacks: false` (default true): the shape for both
owners, the rebase after a merge, and the climb's one-layer rebase
(cf996ae through c532235). On 3.14 the rebase needs Rebase on
`refs/heads/*` for the bridge's group (integration's
`TestRebaseChainOnBehalfOfUploader`). The experiment on the test
instance is next; the votes part (GitHub's dismissal off, `gerrit/sync`
required) waits for it.

## Summary

The bridge stops putting Gerrit-born relation chains into GitHub's native
stacks. Each PR still has the branch of the change below it as its base,
so every diff stays the change's own (rule 2, design §5.4). When a PR
merges on GitHub, the bridge rebases what stood on it in Gerrit, which the
ordinary export then pushes to the PRs. GitHub no longer rewrites a
bridge branch behind the bridge's back: Gerrit decides the chain and the
votes, the bridge does every push, and GitHub only merges.

Stacks made on GitHub by people (GitHub-born PRs nobody touched in
Gerrit) are left exactly as they are.

## Why

A stack gives us two things: GitHub's restack of the layers above a merged
bottom, and GitHub's stack view and "merge stack" button. The relation
chain block in every description already shows the chain, and `/submit`
merges one layer at a time itself. So the restack is the one thing stacks
do for us, and it is the source of most of what went wrong:

- **The restack is asynchronous and one layer at a time.** The bridge
  sees the chain halfway through it, and has to tell that state from a
  real one: `pendingPush`, `movedByGitHub` and now `restackingOnto` (fix
  A, a4ba40e) exist only for this. Seeing it wrongly froze team1868 #209
  at 00:22:10 on 2026-11-29.
- **GitHub refuses to change a stacked PR's base.** Every reorder or
  freeze dissolves the stack and makes it again (the `Unstack` /
  `CreateStack` / `AddToStack` churn on every PR's timeline). bc923b8 had
  to move `Unstack` before the push for this.
- **GitHub's own quirks.** It keeps a merged bottom in the stack; making
  a stack again fails for a PR with auto-merge on, which GitHub then no
  longer restacks; a stacked PR merges only through the asynchronous merge
  API (the other answers 403); the stack's bottom is offered for merging
  whatever its base, so #209 merged into its frozen base (fix B,
  062573c).
- **The lag.** In the rehearsals, every lag of GitHub's PR records came
  right after a merge in a stack, as GitHub restacked: the branch moved
  within seconds, the PR and its CI 100 seconds to over 3 hours later
  (`HeadHints`, `lookPastPR`, `runCI`, `climbLag`). A push of the bridge's
  own starts CI within seconds even then. That stacks cause the lag is a
  reading of the evidence, not yet tested; the experiment below tests it.
- **Two writers of one branch.** The bridge pushes `gerrit/<Change-Id>`
  from Gerrit; GitHub's restack rewrites the same branches as whoever
  merged. The importer has to turn GitHub's rewrites back into patch sets
  (pure rebases), and the climb has to wait for both.

Without stacks the bridge is the only writer of its branches, and what
GitHub does on its own shrinks to merging and marking PRs merged.

## The design

### Shape on GitHub (both branch owners)

- A Gerrit-born change's PR is based on the branch of the change below it
  (its current patch set) or the target branch, as now, and is in no
  stack. Rule 2 and frozen bases are unchanged.
- The bridge makes no stacks, and dissolves the ones it made (once, on
  the first reconcile with the setting; `Unstack` of a stack whose PRs are
  all Gerrit-born). A stack holding a GitHub-born PR is left alone.
- The relation chain block stays, and is how a reader walks the chain.

### After a merge on GitHub (GitHub owns the branch)

Today: GitHub restacks the layers above; the bridge imports each as a pure
rebase.

Proposed: once Gerrit has the merge (Follow, then the change marked merged
at the merge commit, design §3.1), the bridge rebases, in Gerrit, every
open Gerrit-born change standing on a patch set of the merged change, and
everything above it (the owner's decision: everything, as GitHub's
restack moves every layer above today):

1. `POST /changes/{top}/rebase:chain` on the top of each chain standing on
   it, with `on_behalf_of_uploader: true`: each change is rebased onto its
   parent's current patch set, the bottom onto the branch, and each new
   patch set is its uploader's, as GitHub's restack was imported as. A
   rebase that changes no code is `TRIVIAL_REBASE`, and the copy
   conditions keep the votes, as for the import of GitHub's restack.
2. The ordinary export pushes each new patch set to its PR (a merge of the
   new parent onto the PR's history, design §5.2.1): a push of the
   bridge's own, so CI starts within seconds.
3. The plan moves the bottom PR's base to the target branch (its parent
   is on it now) before deleting the merged change's branch (bc923b8's
   order), and the layers above keep theirs.

A conflict leaves the chain where it is, and the change gets a notice to
rebase it in Gerrit, as GitHub's conflicting restack (`dirty`) does today.
`rebase:chain` is idempotent: a chain already rebased is answered "up to
date", which counts as done. The rule is level-triggered (design §4.1):
any reconcile that finds a Gerrit-born change on a merged change's patch
set does it, however the merge happened (the merge button, a merge
commit, a `/submit` no longer running), so a restart or a missed event
only delays it. A `/submit` holding the chain changes that, next.

### `/submit` up a chain: one rebase per layer

The layers are found by the PRs' bases instead of `GetStack`: from the
commented PR down, each base that is another of the bridge's PR heads is
the layer below, until the target branch.

Rebasing everything after each merge would rebase the layers still to
merge again and again: n merges, each rebasing the n−k layers left, each
rebase a new patch set and a CI run on every one of them, O(n²). So while
a `/submit` climbs, it holds its chain, and only the next layer moves
(the owner's suggestion):

1. merge the bottom (`PUT /pulls/{n}/merge`, pinned to its head: no stack,
   so the synchronous API works);
2. rebase only the next layer, alone (`POST /changes/{n}/rebase`, onto the
   branch, on behalf of its uploader), and wait for its export and its
   checks;
3. merge it, and so on up to the commented PR;
4. then, merged or stopped, let go of the chain: the rule above rebases
   whatever is left above, once.

Each layer is rebased once and built once: n patch sets and n CI runs. A
layer is still merged only at the code the commenter saw or a pure rebase
since, as now.

While the chain is held, the layers above the next one stand on an
outdated patch set of the one below, which rule 2 would freeze. They are
left where they are instead, held by the climb, which the bridge itself
records (not read from GitHub): the next layer's new patch set is pushed
onto its PR's history (§5.2.1), so it descends from the head the layer
above was based on, and that layer's diff on GitHub stays its own. The
hold lives with the climb (in memory, as the climb's own memo does): after
a restart the climb is refused, as now, and the rule above rebases the
rest.

Step 2 is the bridge's own work, so the climb waits on Gerrit and on its
own push, not on GitHub's restack. Whether `HeadHints` and `runCI` are
still needed is for the experiment to say.

### Mixed chains: Gerrit decides

The bridge rebases only Gerrit-born changes: a GitHub-born PR's branch is
its author's (the rule that the bridge never changes a GitHub-born PR
nobody touched in Gerrit). Where a chain mixes them, the bridge falls back
on Gerrit and does nothing clever (the owner's decision):

- A GitHub-born change standing on a merged one is not rebased. It stays
  on the merged change's patch set, as Gerrit has it (Gerrit shows that it
  needs a rebase), and the rule-2 frozen base keeps its diff its own, with
  the frozen PR's note to rebase it in Gerrit. Gerrit's Rebase button
  makes a patch set, which the bridge appends to the author's branch as
  for any Gerrit edit: that is a Gerrit interaction.
- Gerrit-born changes above it are left with it: the bridge rebases a
  chain only up to the first change it does not rebase.
- `/submit` climbing into such a layer stops there, saying to rebase it in
  Gerrit (or to merge it first), with the layers below it merged.

### Votes and approvals: Gerrit decides

Today GitHub dismisses approvals itself, on every push and on every base
change (team1868's ruleset has `dismiss_stale_reviews_on_push` on), and
the bridge approves again what Gerrit kept (e2fbae7, and the reapproval
before it): a dismissal and an approval on every rebase, for nothing.

Proposed (the owner's decision: keep Gerrit's behavior, no re-approval):
GitHub's own dismissal is turned off (`dismiss_stale_reviews_on_push:
false`; to check: that this stops the dismissal on a base change too), and
the bridge's vote sync, which already dismisses a GitHub approval whose
Gerrit vote is not on the current patch set, is the only dismissal. So a
vote carries over exactly when Gerrit's copy condition carries it, and the
reapproval code goes.

Without GitHub's dismissal, an approval of the old head stands on GitHub
until the bridge dismisses it, and the merge button could merge new code
on it meanwhile:

- **The bridge's own pushes:** the patch set is in Gerrit, its votes
  copied or not, before the push. The bridge dismisses the approvals
  Gerrit did not carry before it pushes the patch set.
- **Pushes made on GitHub** (to a GitHub-born PR, or anyone's to a
  bridge branch): the approval stands until the import and the vote sync.
  `gerrit/sync` is pending until then, so making it a required check on
  the target branch closes that window, if its success is posted only
  after the vote sync.

### Where Gerrit owns the branch (AOS), at the same time

Both owners change together (the owner's decision): one shape, one
setting, and no stack code left behind for one of them.

Stacks are only a view there: nothing merges on GitHub, and replication
writes the target branch. So the change there is the shape alone:

- No stacks, and the bridge's existing ones dissolved, as above.
- The swap-and-retarget at submit (design §6.7, `PrepareSubmit` and the
  plan's) no longer takes a PR out of its stack before retargeting it:
  there is none. The race it runs against replication is one call
  shorter.
- No rebase after a merge: Gerrit owns the chain and its submits, and a
  change above a submitted one stays where its owner left it, as in
  Gerrit (rule 2 freezes it if its parent is outdated, as now).
- When the bridge deletes a merged change's branch, the PR above has been
  retargeted already (its parent is on the branch); GitHub's automatic
  retarget, which a stack's layers relied on, is not needed.

Every AOS-mode behavior this changes gets its test in
`gerrit_owned_regression_test.go`.

## What goes away

- Plan: the stack section (paths, kept and claimed stacks, `Unstack`,
  `CreateStack`, `AddToStack`), `pendingPush`'s hold on stacks,
  `restackingOnto` (fix A), the frozen-path rule (fix B), and the early
  `Unstack` in `parkBeforePush`.
- Apply: the stack actions and `skips.stacks`.
- `/submit`: `GetStack` and the asynchronous merge for stacked PRs; the
  wait for "GitHub to move it onto the branch".
- Importer: imports of GitHub's restacks of the bridge's branches (they
  no longer happen; a push someone else makes is still imported as now).
- Votes: the reapproval after GitHub's dismissals, on a push or a base
  change (e2fbae7 and the one before it).
- Likely, depending on the experiment: `HeadHints`, `lookPastPR`,
  `runCI` and `ci.github_workflow`, `climbLag`.

What stays: rule 1 and rule 2, frozen bases, `parkBeforePush` (a PR's
base must never come to hold its head; that is not about stacks), the
relation chain block, the vote sync's own dismissals, and everything
about GitHub-born stacks.

## What it costs

- **The bridge takes over the restack:** one rebase per layer while a
  `/submit` climbs, one `rebase:chain` per chain otherwise, through
  Gerrit, which already decides whether a rebase is clean.
- **No stack view on GitHub** for Gerrit-born chains, and no "merge stack"
  button. `/submit` on the top still merges the chain.
- **Gerrit permissions:** whatever rebasing on the uploader's behalf
  needs on 3.14 (the owner's decision: what is needed today), found by
  the experiment and added to the setup checklist (design §3.1).
- **GitHub settings on team1868:** stale-review dismissal off, and
  `gerrit/sync` required.

## Decisions (2026-11-28)

1. Rebase everything standing on a merged change; while a `/submit`
   climbs, only the next layer, the rest once at the end.
2. Gerrit permissions: whatever is needed today.
3. Votes are Gerrit's: no re-approval of GitHub's dismissals; GitHub's
   own dismissal off.
4. Mixed chains fall back on Gerrit: the bridge rebases only Gerrit-born
   changes, and stops where it reaches one it does not.
5. The bridge's existing stacks on team1868 are dissolved.
6. Where Gerrit owns the branch (AOS), the same, at the same time: no
   stacks, the existing ones dissolved, no rebase after a submit.

## Still open

1. Whether `dismiss_stale_reviews_on_push: false` also stops GitHub's
   dismissal on a base change.
2. Whether `gerrit/sync` can wait for the vote sync before its success,
   and whether team1868 wants it required.
3. What `rebase:chain` and `on_behalf_of_uploader` need, and do, on 3.14.

## Experiment first

Behind a setting (`github.stacks: false`; default unchanged):

1. Build the shape, the rebase after a merge and the climb's one-layer
   rebase.
2. On the test instance: what `rebase:chain` does on 3.14 (that, called on
   a chain's top, it rebases the top and every ancestor up to the merged
   one), the permissions it needs, and whether a base change dismisses
   approvals with stale-review dismissal off (still open, 1 and 3).
3. Run the GitHub-owned rehearsal's stack steps with stacks off, as many
   times as the 50 merges the lag numbers came from, and compare: how
   long until the PR shows the new head, and until its CI starts, after
   each merge.
4. Run the Gerrit-owned rehearsal (`tools/testenv/rehearsal.sh`) with
   stacks off: chains, reorders, partial submits, abandons and restores.
5. If both hold, make it the default for both owners, run both full
   rehearsals, then delete what goes away, one commit at a time, each
   with its tests.

If PRs lag without stacks too, the rebase still makes the bridge the only
writer of its branches, and `HeadHints` and `runCI` stay.
