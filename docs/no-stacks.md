# Proposal: relation chains without GitHub stacks

Status: proposed 2026-11-28, for review. Nothing here is built yet.

## Summary

The bridge stops putting Gerrit-born relation chains into GitHub's native
stacks. Each PR still has the branch of the change below it as its base,
so every diff stays the change's own (rule 2, design §5.4). When a PR
merges on GitHub, the bridge rebases the chain above it in Gerrit, which
the ordinary export then pushes to the PRs. GitHub no longer rewrites a
bridge branch behind the bridge's back: Gerrit decides the chain, the
bridge does every push, and GitHub only merges.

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
  `CreateStack` / `AddToStack` churn on every PR's timeline), and the
  base changes dismiss approvals (e2fbae7 approves again). bc923b8 had to
  move `Unstack` before the push for this.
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
open Gerrit-born change standing on a patch set of the merged change, with
the chain above each:

1. `POST /changes/{top}/rebase:chain` on the top of each such chain, with
   `on_behalf_of_uploader: true`: each change is rebased onto its parent's
   current patch set, the bottom onto the branch, and each new patch set
   is its uploader's, as GitHub's restack was imported as. A rebase that
   changes no code is `TRIVIAL_REBASE`, and the copy conditions keep the
   votes, as for the import of GitHub's restack today.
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
set does it, however the merge happened (the merge button, `/submit`, a
merge commit), so a restart or a missed event only delays it.

GitHub-born PRs are not rebased: their branches are their authors', and
GitHub restacks their own stacks as before (the rule that the bridge never
changes a GitHub-born PR nobody touched in Gerrit). A Gerrit-born change
above a GitHub-born one is rebased once GitHub's restack of the one below
is imported.

### `/submit` up a chain

The layers are found by the PRs' bases instead of `GetStack`: from the
commented PR down, each base that is another of the bridge's PR heads is
the layer below, until the target branch. Then, as now, bottom first, one
at a time, each at the code the commenter saw or a pure rebase since:

1. merge the bottom (`PUT /pulls/{n}/merge`, pinned to its head: no stack,
   so the synchronous API works);
2. wait for the rebase of the next layer (above), its export and its
   checks;
3. merge it, and so on.

Step 2 is the bridge's own work, so the climb waits on Gerrit and on its
own push, not on GitHub's restack. Whether `HeadHints` and `runCI` are
still needed is for the experiment to say.

### Where Gerrit owns the branch (AOS)

Stacks are only a view there: nothing merges on GitHub, and replication
writes the target branch. Without them, the swap-and-retarget at submit
(design §6.7) no longer unstacks first. Proposed for both owners, so there
is one shape; it could be done for GitHub-owned first and AOS after, if
the owner prefers.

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
- Likely, depending on the experiment: `HeadHints`, `lookPastPR`,
  `runCI` and `ci.github_workflow`, `climbLag`.

What stays: rule 1 and rule 2, frozen bases, `parkBeforePush` (a PR's
base must never come to hold its head; that is not about stacks), the
relation chain block, approvals copied again after the bridge's base
changes (e2fbae7), and everything about GitHub-born stacks.

## What it costs

- **The bridge takes over the restack.** One `rebase:chain` call per
  chain after a merge, through Gerrit, which already decides whether the
  rebase is clean.
- **No stack view on GitHub** for Gerrit-born chains, and no "merge stack"
  button. `/submit` on the top still merges the chain.
- **A Gerrit permission:** the bridge's group needs Rebase on
  `refs/heads/*`, and each uploader may have to be allowed to upload, for
  the rebase on their behalf (to check on 3.14, below).

## Open questions

1. **Rebase what?** Only the chain up to a `/submit`'s PR, or every
   Gerrit-born change standing on the merged one? GitHub's restack today
   moves every layer above, so this proposes all of them.
2. **Permissions for `on_behalf_of_uploader`** on 3.14: what the bridge
   needs, what the uploader needs, and what a refusal looks like (then:
   a notice, the chain left as it is).
3. **Base changes dismiss approvals.** Moving the bottom PR's base to the
   target branch dismisses its approvals, as GitHub's restack does now;
   e2fbae7 approves again. Unchanged, but worth watching in the
   experiment.
4. **Mixed chains** (Gerrit-born on GitHub-born): the Gerrit-born part
   waits for GitHub's restack of the GitHub-born layer, as now. Rare.
5. **team1868's existing stacks** are dissolved by the switch. That is a
   change on a production repository, made once.

## Experiment first

Behind a setting (`github.stacks: false`; default unchanged):

1. Build the shape and the rebase after a merge; leave the climb's waits
   as they are.
2. Check on the test Gerrit what `rebase:chain` does on 3.14 (that,
   called on a chain's top, it rebases the top and every ancestor up to
   the merged one) and the permissions (question 2).
3. Run the GitHub-owned rehearsal's stack steps with stacks off, as many
   times as the 50 merges the lag numbers came from, and compare: how
   long until the PR shows the new head, and until its CI starts, after
   each merge.
4. If the PRs keep up, make it the default, run the full rehearsal, then
   delete what goes away, one commit at a time, each with its tests.

If PRs lag without stacks too, the rebase still makes the bridge the only
writer of its branches, and `HeadHints` and `runCI` stay.
