# gerrit-github-bridge: Design

Status: draft, 2026-10-03. Target: Gerrit 3.14.4. Build: Bazel (bzlmod) + rules_go + gazelle.

## 1. Goal

One git repository, two review front-ends. A developer can upload and review
code through Gerrit or through GitHub, and everyone sees the same changes, the
same comments (on the same lines) and the same review state, whichever tool
they use.

Not goals (for v1):
- Multiple repos per change (Gerrit topics across repos).
- Fork-based GitHub PRs. GitHub stacks only work within one repo.
- Running CI on GitHub. Gerrit's CI is the only CI. Every GitHub push turns
  into a Gerrit patch set, so Gerrit's CI runs on it, and the results are
  mirrored back to the PR as check runs (§6.5).

## 2. Core model

| Concept              | Gerrit                                   | GitHub                                         |
|----------------------|------------------------------------------|------------------------------------------------|
| Unit of review       | Change (`Change-Id`, number)             | Pull request                                   |
| Revision             | Patch set N (commit SHA)                 | Head commit after each push/force-push         |
| Dependency chain     | Relation chain (parent commits)          | **Stack** (each PR's base = previous PR's head)|
| Per-unit diff        | Patch set vs. its parent commit          | PR head vs. base branch (= parent PR's head)   |
| Line comment         | `(ps, path, side, line \| range)`        | `(commit_id, path, side, line, start_line)`    |
| File comment         | comment with no line                     | review comment, `subject_type=file`            |
| Top-level comment    | patch-set message / `/PATCHSET_LEVEL`    | issue comment or review body                   |
| Threading            | `in_reply_to`                            | `in_reply_to` (review comments only)           |
| Resolution           | `unresolved` flag on latest comment      | review thread `isResolved` (GraphQL)           |
| Approval             | `Code-Review` label                      | Review `APPROVE` / `REQUEST_CHANGES`           |
| Verification         | `Verified` label                         | Check runs / commit statuses                   |
| Suggested edit       | `fix_suggestions`                        | ```` ```suggestion ```` block                  |
| WIP                  | Work-in-progress flag                    | Draft PR                                       |
| Abandon / restore    | Abandon / Restore                        | Close / Reopen                                 |
| Reviewer ask         | Reviewers + attention set                | Requested reviewers                            |

**Why stacks make this work.** Without stacks, a GitHub PR for change #3 in a
chain would either show the diff of #1+#2+#3, or target a branch that nobody
keeps current. In a GitHub stack, PR *k* targets PR *k-1*'s head branch, so
its diff is exactly Gerrit's patch set vs. its parent. Because the diffs are
the same, line numbers in comments carry over as-is in the common case.

**Same trees on both sides.** What has to match for comments to carry over
is the *diff*, not the commit. Each Gerrit patch set is tied to one GitHub
head commit, with these invariants:

- `tree(patchset) == tree(gh_head)`
- `tree(parent(patchset)) == tree(gh_base_head)`

So both sides show byte-identical diffs, even when the SHAs differ.

- Changes that start in **Gerrit** are pushed to GitHub as-is, so the SHAs
  match too. This is the simple case.
- Changes that start in **GitHub** are squashed on import (§5.2). The SHAs
  differ, the trees match, and a `revision_map` row links the two SHAs.

Anchoring always goes through `revision_map`. It never assumes the SHAs are
equal.

## 3. Source of truth

`branch_owner` says which side owns the target branches. `gerrit`, the
default and AOS's, is described here; `github` turns it around (§3.1).

**Gerrit owns refs.** Gerrit is the only writer of protected branches
(`main`, release branches). The GitHub repo is a replica:

- Protected branches are copied Gerrit → GitHub (replication plugin or the
  bridge). On GitHub, branch protection lets only the bridge's App push there.
- Submit always happens in Gerrit. Pressing "Merge" on GitHub, including
  merging a stack through the async merge API, is turned into a Gerrit
  submit (§6.7). It is never a GitHub-side merge.

This removes the hardest problem: two systems both trying to advance `main`.
Review *conversation* is fully bidirectional. *Code* moves both ways, but it
only lands one way.

### 3.1 GitHub-owned branches (`branch_owner: github`, built 2026-11-20)

For a repository whose merges must stay on GitHub (team1868/software: a
private repository, GitHub's reviews and checks gate merges, mostly squash
merges, subtrees pulled in with `git subtree --squash` and merged with a
merge commit). It is still one writer per branch, only the other one:
GitHub merges, and Gerrit's branch follows. Review conversation is as
bidirectional as ever. The setting can be switched later; see the
checklist.

- **Following.** Before each reconcile of a branch Gerrit has, the bridge
  copies GitHub's copy of it into Gerrit (`Code.Follow`): a forced push,
  leased on what Gerrit had, so a force-push of GitHub's default branch
  is followed (the owner's decision). Other branches are followed only
  forward: anyone with write access can make a branch on GitHub, and one
  named like a branch only Gerrit had must not replace it. GitHub's `push` webhooks queue `pushed/<branch>`,
  which reconciles the branch if Gerrit has it; PR events and the
  periodic resync reach it too. Branches are never created or deleted in
  Gerrit, and the bridge's own `gerrit/*` branches are never followed.
- **Merged in Gerrit.** Gerrit closes an open change as merged when a
  direct push brings a commit with its Change-Id (checked on 3.14:
  `TestGitHubOwnedOnGerrit`); the commit becomes its last patch set.
  GitHub has no hook that edits a merge's message, but with the
  repository's default squash and merge commit messages set to the PR's
  title and description, the description is the message, and the bridge
  writes descriptions: each ends with `Change-Id: I…`, after the links
  block, the bridge's part (never read as an edit). The bridge warns at
  startup about merge settings that leave it out.
- **The fallback.** Gerrit reads the Change-Id only from the commit's
  last paragraph, and GitHub's merge commit may not have it there:
  someone edited it out in the merge dialog, or GitHub's squash added its
  own paragraph after it: the PR's commits' `Signed-off-by:` lines, and
  `Co-authored-by:` for their authors, even those the description has
  already (checked 2026-11-20; on 3.14 the change stays open). Every
  squash of signed-off commits with the button takes this path, so where
  sign-offs are the rule, the fallback is the usual way, and Maintain
  Server is required in this mode (`/submit` writes its own message).
  Once the merge commit is on Gerrit's branch, the bridge marks the
  change merged at it with Gerrit's check-and-fix (`POST
  /changes/N/check`, `expect_merged_as`), which needs Maintain Server and
  inserts it as the last patch set, and says who merged it, in which PR.
  If Gerrit refuses anyway (the capability revoked since startup), or for
  a PR merged into another branch (a stacked PR into the one below, whose
  change then carries the code), the change is abandoned with that note
  (the owner's fallback).
  A merged PR is never reopened or edited meanwhile. A PR in a native
  stack (the bridge's own, of a relation chain, or one made on GitHub)
  merges only through GitHub's asynchronous merge (checked 2026-11-20:
  the other endpoint answers 403), which `/submit` uses for it: based on
  the branch, the stack's bottom merges alone, directly, with no rule
  bypassed. GitHub keeps a stack's merged PRs in it, at its bottom
  (checked 2026-11-28, team1868 #200): the PR above them, at position 2
  or more, is the bottom all the same. Merging a stack's top with
  GitHub's button merges the PRs below it too, each as its own commit on
  the branch, with its description (links block and all) as message.
- **`/submit` up a stack.** On a PR above the bottom of its stack,
  `/submit` merges the open PRs below it first, from the bottom up, one
  at a time, each as a `/submit` of it alone would (squashed, its own
  clean message, as the commenter), as a Gerrit submit takes the changes
  below along. After each merge GitHub moves the next PR onto the branch
  and rebases it, which the bridge imports as a pure rebase, and its
  checks run again: the command stays unhandled and is run again every
  30 seconds, merging the next once GitHub has it on the branch, at the
  head that is its change's current patch set, with no check pending.
  GitHub may drop the last open PR from the stack (seen 2026-11-27): a
  `/submit` that has merged a PR below its own climbs on all the same
  (held in memory for 7 days: after a restart it is refused, newer than
  the comment, and is posted again). It waits at most an hour on any one
  PR for GitHub (to list it merged, move it, work out whether it can
  merge) or for the import of its rebase, then stops saying so; its
  checks may run as long as they take, but must all be there: every
  check the head the commenter saw had must have run on the head merged
  (CI starts on a new head only as GitHub gets to it).
- **GitHub's PR lagging its branch.** GitHub moves the branch of every
  PR above a merge within 6 seconds of it (50 rehearsal merges), and the
  PR follows within 11 in nearly all; but at times the PR (its head,
  mergeability, events, CI, even the branch's activity log) lags for 20
  minutes or more (100 seconds, 36 minutes and over 3 hours, seen
  2026-11-28). A `/submit` waiting a minute on such a PR, or told by
  GitHub that it is out of date with the branch (a lone `/submit` too,
  which then waits instead of failing), asks the importer to look past
  the PR (`HeadHints`): it reads the branch from git (`ls-remote`), which
  has GitHub's rebase, and imports that as the PR's head, through every
  usual check, as a pure rebase; the sync then leaves the branch as
  GitHub has it, though the PR shows the head before. The `/submit`
  merges there once its checks are there and pass, without waiting for
  GitHub's mergeability. GitHub may start CI on that head only as the
  PR catches up (45 minutes, seen 2026-11-28), while a push of its own
  starts it within seconds even then: with `ci.github_workflow` (a
  workflow with a `workflow_dispatch` trigger), a head whose checks are
  still missing 30 seconds after it was found gets that workflow run on
  the PR's branch, once (`runCI`). That merge is a try: whatever GitHub
  says to it, the command waits for the PR to catch up, as before,
  within the hour.
  Every layer, on every attempt, must be at the code the commenter saw:
  the patch set it had on GitHub a minute before the comment, or later
  ones Gerrit calls `TRIVIAL_REBASE` or `NO_CHANGE`. Anything else stops
  it with a reply, before anything more merges: a new patch set in any
  layer, a PR in the stack that is no change's, a PR below closed
  unmerged, GitHub's rebase conflicting (rebase it in Gerrit), GitHub
  refusing a merge (named), or 24 hours passing. Each merge needs what
  GitHub requires of it (an approval, on team1868: a Gerrit +2 is one),
  so a PR rebased under the top after the comment merges only if it
  could have been merged on its own, as a Gerrit submit would take it
  along. The PRs merged by then stay merged. One reply, and
  one thumbs up, when it is done or stopped.
- **Who reaches GitHub.** A pushed branch runs the repository's workflows
  with its secrets. A Gerrit-born change is mirrored only if everyone
  responsible for its current patch set (uploader, real uploader, and
  whoever made its code or chose its parent: `codeFrom`) has linked a
  GitHub account (§7.2) that may push to the repository (the collaborator
  permission API, checked against the linked account's id); owning the
  change is no pass. Others are withheld with a notice saying where to
  link. Its PR is opened as its owner, with their linked account
  (`Code.OpenAs`), never as the bot: GitHub then counts no approval of
  their own PR, which an approval of the bot's PR, dismissed only at the
  next sync, would be (nineteenth review). So a change with no PR yet is
  withheld until its owner, too, has linked an account that may push. The code below it counts too, as CI's `parentsTrusted` counts it
  (gerrit-buildkite's, ported: one rule, `Code.mayReach`, for every push
  of Gerrit code to GitHub, in both directions): every parent, merges'
  others included, must be in the branch, the commit a change merged as,
  the change's own commit GitHub already has on its branch, or a patch
  set (of any change, outdated, abandoned or private ones included) whose
  code passes the same rule, owning it no pass and the bridge's own
  uploads (an unlinked author's PR, imported) none either; or one a
  change's state records as on one of the repository's own branches
  (imported from it, or pushed there: it ran there with the secrets
  already; a fork's did not), where the walk stops. At most 50 commits
  are read, each once per look at a branch; a commit the bridge cannot
  see as anyone's is not known, and withholds, named in the notice, as
  is whatever else below is not trusted. So a change based on a withheld one, or on an
  unlinked user's old patch set, is withheld too. The same rule replaces CI's trusted group for
  Gerrit patch sets pushed to GitHub-born PRs' branches, where owning the
  change is no pass either unless the branch is the author's fork. The
  importer never restores ("Gerrit wins") a patch set the rule withholds. Nobody gets more through Gerrit
  than they have on GitHub. A change touching `.github/` or `CODEOWNERS` is still withheld,
  whoever made it (the owner's call, 2026-11-20: rarely hit); its notice
  says to push it to GitHub and open a PR there, since nothing merges in
  Gerrit.
- **Status in Gerrit.** GitHub's reviews come over as always (linked
  users' votes as theirs). Gerrit's Checks tab shows the patch set's
  GitHub check runs (each attempt, result, title, summary, link), its
  commit statuses, and for the PR's head whether GitHub would merge it now
  ("GitHub merge": ready, blocked, behind, conflicting, draft). The
  repository is private, so the checks are too: `/checks` answers only a
  request carrying a Gerrit session cookie, reading the change from
  Gerrit with that session on every request (`gerrit.Client.Viewer`,
  read-only, none of the bridge's credentials); only GitHub's part is
  cached, the answer is `private, no-store` with no CORS header, and
  `ci.checks_url` must be a path under `gerrit.url` so browsers send the
  session (Gerrit's cookie is for its own path).
  GitHub's part is kept current from webhooks (`gerritchecks.Live`):
  a commit's check runs and statuses are read once when it is first
  viewed, then updated by `check_run`, `workflow_job` (GitHub sends no
  `check_run` event when a check starts running) and `status`
  deliveries, and read again after ten minutes in case one was missed.
  A check run starting is delivered to nobody, so while one is
  unfinished that is not a GitHub Actions job a `workflow_job` delivery
  is about (another app's, or one a workflow makes itself), the check
  runs are read on each request. A read never sets a status back, nor,
  within a minute of a delivery, a check run (GitHub's API can lag its
  webhooks).
  An answer a delivery changes is built again from what is kept and
  the PR as last read, reading nothing: GitHub is read for a patch set
  at most once in 15 seconds, as without webhooks, however many
  deliveries and viewers. The PR is read each time, since nothing is
  delivered when whether it can merge changes. A kind of delivery not seen since the
  bridge started may not be subscribed to, so its part is read from
  GitHub on each request, as without webhooks. Only viewed commits are
  kept (2,000, and 64 MB of their checks' text, each clipped as shown;
  the least recently viewed are dropped first).
  No `gerrit/*` statuses are posted on GitHub, and Rerun is not offered
  (GitHub's CI does not take `retest`).
- **`/submit`** (optional; the merge button is the usual way) merges the
  PR on GitHub with the commenter's own linked token, so GitHub's branch
  protection decides as for their own button press; never with the
  bridge's. The bot gives the comment a thumbs up as it starts on it.
  Only at the head they could have seen, if it is the change's current
  patch set (as a Gerrit `/submit`). The message is the
  description, without the links block, ending with the Change-Id and,
  under it, the change's `Signed-off-by:` lines (its commit message's,
  which the description leaves out, and the description's own). A
  GitHub-born PR that pulls in a subtree (git subtree's commits, with
  `git-subtree-dir:`) gets a merge commit; everything else is squashed,
  whatever merges it has.
- **Not reshaped.** `PrepareSubmit` and the plan's swap-and-retarget for
  replication do nothing: nothing replicates. A change that merges while
  its PR is open (a commit with its Change-Id landed some other way) has
  its PR closed with a notice.

**Setup checklist** (and for switching an existing repository; the bridge
checks what it can):

1. GitHub: default commit message for squash merges and for merge
   commits: "Pull request title and description". Rebase merging off.
   Branch protection as the team wants it (required reviews, checks).
2. Gerrit, on the project's `refs/heads/*`, for the bridge's group: Push
   with force, Forge Author, Forge Committer, Push Merge Commits, Abandon;
   and the global Maintain Server capability, for marking changes merged
   whose merge commit lost its Change-Id footer (every squash of
   signed-off commits with GitHub's button). The bridge will not start in
   this mode without it; where Gerrit owns the branches it is never
   needed, and not asked for.
   Gerrit takes GitHub's commits as they are: no Signed-off-by
   requirement, no commit validators GitHub's squash commits would fail,
   and `receive.maxBatchCommits` above what one merge brings (a subtree
   without `--squash`). A refused copy is logged and retried; the rest of
   the branch is mirrored meanwhile.
   Nobody gets Submit (Gerrit's branch is GitHub's), and nobody but the
   bridge's group gets Push on `refs/heads/*`: a commit pushed straight to
   Gerrit's branch would be taken as on GitHub's, and Follow then refuses
   that branch. No replication of the project to GitHub. Read restricted
   to the team.
3. `github.user_app` (required): the linking App needs Contents read &
   write too, for `/submit` (a linked token can then push as its owner:
   leave `/submit` unused, and the App without it, if that is too much).
   The bot token needs Checks read for the Checks tab.
4. `ci.checks_url` under `gerrit.url`'s path (the proxy forwards
   `<gerrit>/<path>/checks/` to the bridge's `/checks/`), and the plugin
   written with `--checks_plugin`. No `ci.buildkite`.
   `ci.trusted_group` (default `Verified Users`) must still name a group
   the bridge can read and is not in: here it only marks whose activity
   is not rate-limited (the PR, text and status budgets).
5. Switching back to `gerrit` means the reverse: Submit granted, the
   bridge's push grants removed, replication on, GitHub's branch protected
   for replication only, and both branches equal first.

**Tradeoff: GitHub is trusted.** Whatever lands on GitHub's branch
lands on Gerrit's, and Gerrit acts on it as on any direct push. A PR
merged with a merge commit brings each of its commits; one whose last
paragraph carries the Change-Id of another open change of that branch
closes that change as merged, at that commit, and Gerrit cannot reopen
a merged change. The bridge does not hold the branch back to prevent
it: GitHub's branch is the truth, and who may merge what is for GitHub's
branch protection to decide (the owner's decision, 2026-11-20).
The description is the button's message too, and a GitHub-born PR's
author (a fork's, even) may edit it: one ending with another open
change's Change-Id, merged before the bridge rewrites it, closes that
change. `/submit` writes its own message, and makes a merge commit only
for a real subtree (a root commit naming its directory, merged in) none
of whose commits carries a Change-Id.
`/submit` squashes, but for subtree merges, so it brings only the PR's
own message.

**Stacks and squash merges.** When a stack's bottom is merged (squashed),
GitHub moves the PR above it onto the branch and rebases its commits onto
the squash itself, as whoever merged; the bridge imports that as a pure
rebase (Gerrit's copy conditions keep the votes). Until it has, the change
above still stands on the merged change's patch set: its PR is left where
GitHub put it, on the branch, not pinned to a frozen base, whose base
changes would dismiss its approvals and whose old commit would conflict
with the squash (checked 2026-11-25). A change on an outdated patch set of
the merged one, frozen already, stays frozen. GitHub rebases every layer
above at once, and the bridge imports them one at a time: a PR with a
push not yet imported keeps the base GitHub gave it until it is, and a
stack with one is left as GitHub has it (GitHub lists the merged bottom
in it still: the stack is the layers above) (dissolving it and making it
again fails for a PR with auto-merge on, which is then out of the stack
and not rebased by GitHub after the next merge).

**Known gaps.** A layer GitHub does not rebase (not in a native stack, or
its rebase conflicts) stands on a commit not on the branch until it is
rebased in Gerrit or by its author. The commit message GitHub writes includes
the description's links block. Nothing checks Gerrit's or GitHub's
settings beyond the merge messages; the checklist is the operator's.

## 4. Architecture

```
            ┌──────────── bridge (single Go binary) ─────────────┐
 Gerrit ──► │ gerrit/ingest  ─┐                                  │
 stream-    │                 ├─► work queue ─► reconciler ──────┼──► Gerrit REST
 events /   │ github/ingest  ─┘   (keyed by      │   │           │
 webhooks   │  (App webhooks)      change)       │   └──────────┼──► GitHub REST/GraphQL
 GitHub ──► │                                    ▼               │
            │ poller (periodic full resync)   state (refs/bridge)│
            │                                 gitmirror (bare)  ─┼──► git fetch/push
            └────────────────────────────────────────────────────┘
```

### 4.1 Level-triggered reconciliation (the key design rule)

Events are only *hints*. Every event reduces to "reconcile the target
branch that change C is on". The whole branch is the unit, not one change
or one stack: a rebase can move a change between chains, so stacks can only
be planned with every chain on the branch in view. It costs one Gerrit
query and a few GitHub list calls per reconcile, and bursts of events
collapse into one reconcile. The reconciler then:

1. Fetches the current full state of C (and the rest of its chain) from
   **both** systems.
2. Loads the mapping state from `refs/bridge/changes/...`.
3. Works out the actions needed to make the two sides match, and applies them
   idempotently.
4. Records the new mappings in the same transaction it uses to mark the
   actions done.

This survives dropped webhooks, restarts, races and bridge downtime. A
periodic poller re-queues every open change, so missed events are
self-healing. The queue is de-duplicated per branch, and only one worker
handles a given branch at a time, so there are no concurrent edits to one
chain. (Routing a change's own `ref-updated` events to a per-change key
broke this in testing: two reconciles of one branch raced and each posted
the Gerrit link message. Change refs are now ignored; the change events
that accompany them carry the branch.)

Each reconcile plans (a pure function from a snapshot of both sides to an
ordered action list), applies, and re-plans until the plan is empty. New
PRs need one pass to get numbers before the next can stack them and fill
in the chain links, so it usually takes two or three passes.

### 4.2 Gerrit event stream

This is based on `AustinSchuh/gerrit-buildkite`, which already reads
`stream-events` for the same Gerrit. It runs
`ssh -o ServerAliveInterval=10 -o ServerAliveCountMax=3 … gerrit stream-events`
in a loop and decodes each line into an `EventInfo` struct. The bridge
keeps that shape, and fixes problems that would hurt a long-lived sync
service:

| gerrit-buildkite | Problem | Bridge |
|---|---|---|
| `json.Decoder.DisallowUnknownFields()` | Any new field Gerrit adds (it has added many in 3.x) makes the whole event fail to parse, and it is silently dropped. | Lenient decode. Read `type` first, then only the fields we use. Keep the raw JSON for debug logs. |
| `bufio.Scanner` with a 1 MiB limit | A big commit message or comment ends the scan with `ErrTooLong`, which kills the stream until it reconnects. | `bufio.Reader.ReadBytes('\n')` with no fixed limit (plus a large sanity cap that logs and skips). |
| Handles events inline on the read goroutine. A failed build trigger retries every 30 s **while blocking the read**. | Gerrit's per-client queue fills, and it sends `dropped-output` and discards events. | The read loop only parses and enqueues a key (the change's target branch) into the de-duplicating work queue. It never blocks on the network. |
| Reconnects right away in a tight loop | If Gerrit is down, the loop spins hot. | Exponential backoff with jitter, capped at 1 min. |
| No catch-up after a disconnect | Events sent while disconnected are lost. | Every (re)connect, and every `dropped-output` event, queues a full resync of open changes. Reconciliation is level-triggered, so that is all the recovery needed. |
| Subscribes to every event type | Volume. | `stream-events -s patchset-created -s comment-added -s change-abandoned -s change-restored -s change-merged -s change-deleted -s wip-state-changed -s private-state-changed -s reviewer-added -s reviewer-deleted -s vote-deleted -s hashtags-changed -s topic-changed -s ref-updated -s dropped-output`. |
| Shells out to `ssh` | Fine, and it reuses `~/.ssh/config`. | `golang.org/x/crypto/ssh` with `knownhosts`, protocol-level keepalives, and context cancellation. That keeps it one static binary with no subprocess to babysit. The same client runs `suexec` (§5.2) and `gerrit ls-members`. |

There is also a watchdog. If no event (including keepalives) arrives for N
minutes, the bridge reconnects and resyncs. A metric records the time since
the last event.

### 4.3 Packages

```
cmd/bridge/            main, flags, config loading
internal/config/       YAML config: repo pairs, label mapping, identity map
internal/gerrit/       REST client (changes, revisions, comments, review, submit),
                       event ingest (SSH `gerrit stream-events`)
internal/github/       GitHub App auth, REST (pulls, reviews, comments, stacks,
                       checks), GraphQL (threads, resolve/unresolve), webhook receiver
internal/gitmirror/    bare repo, shells out to `git` (fetch refs/changes/*, push PR branches)
internal/state/        per-change state in refs/bridge/* (read/CAS-write via gitmirror);
                       optional rebuildable cache
internal/model/        neutral types: Change, Revision, Thread, Comment, Anchor, Vote
internal/anchor/       comment position translation + porting across revisions
internal/markup/       Gerrit-markdown ⇄ GitHub-markdown, suggestion ⇄ fix_suggestion
internal/reconcile/    the diff/apply engine, split into sub-reconcilers:
                         code.go (revisions/branches/stack), comments.go,
                         votes.go, state.go (WIP/abandon/submit)
internal/queue/        keyed, de-duplicating work queue with retry/backoff
```

The sub-reconcilers work on `internal/model` types, not on Gerrit or GitHub
types. That way they can be tested against in-memory fakes of both sides.
Tests are mostly table-driven "given state A on Gerrit and B on GitHub,
expect actions X".

### 4.4 State storage: in the Gerrit repo, NoteDb-style

Goal: **nothing extra to back up**. If Gerrit's repos are backed up, the
bridge's state is too.

**Why not write into NoteDb itself.** NoteDb is the `refs/changes/XX/N/meta`
history that Gerrit owns. Gerrit caches what it parses from those refs, and
it validates the commit format. If anything else writes there, Gerrit ends
up with stale caches or a corrupted change. Data we put *through Gerrit's
API* (review messages, comment tags, hashtags) does land in NoteDb, but that
data is too coarse to rebuild the comment-ID mapping from.

**What we do instead.** Use the same mechanism, git refs inside the
project's own repository, under a namespace the bridge owns:

```
refs/bridge/changes/<NN>/<change-num>     one ref per change (sharded like NoteDb)
    state.json      change ↔ PR, branch, stack number, lifecycle state
    revisions.json  patchset ↔ gh head sha (+ tree hash for sanity checks)
    threads.json    gerrit root comment id ↔ gh thread node id / root comment id
    comments.json   gerrit comment id ↔ gh comment id, kind, origin, body_hash
    votes.json      account/label/value ↔ gh review id
refs/bridge/config                         identity map, label mapping overrides
```

- Each reconcile that changes a change's state makes one commit on that
  change's ref, pushed with `--force-with-lease`-style compare-and-swap. The
  history doubles as an audit log of what the bridge did and why.
- One ref per change means no write contention, and git's ref
  advertisement keeps lookups cheap. The same design reasons apply as for
  NoteDb.
- Gerrit ACL: the bridge account gets `Read`, `Push` and `Create Reference`
  on `refs/bridge/*`, all three exclusive. Everyone else gets nothing, so
  it stays hidden from users and from `git clone`, and a grant of Push or
  Create on `refs/*` added later lets nobody else write it (seventh
  audit).
- **Exclude `refs/bridge/*` from replication to GitHub.** It holds identity
  data.

**As built: the store caches in memory (2026-10-19).** A reconcile loads
the state of every change the bridge ever tracked on the branch (the
planner maps merged and abandoned changes' commits too), which on the
test instance was ~2,900 git commands, 3 of a reconcile's 4 seconds,
and would grow with history. Each change's state commit is kept in
memory from startup (`Fetch`) and moved by every save, including after a
conflict; files are cached by commit, which never changes. A load of a
change already seen runs no git command. So state must not be edited by
hand while the bridge runs (restart it after).

**SQLite (or nothing) as a disposable cache.** The work queue and webhook
dedup can live in memory. Reconciliation is level-triggered, so on startup
the bridge just re-queues every open change. If a local cache is useful for
speed (e.g. a GitHub comment id → change reverse index), it is rebuilt
from `refs/bridge/*` and can be deleted at any time.

**Secrets are the exception.** Per-user GitHub OAuth tokens (§7) must not
live in git. The options are encrypting them in `refs/bridge/config` with a
key from the bridge's environment, or keeping them in an external secret
store. If they are lost, users only have to re-link their accounts. No
mapping state is lost.

**Echo loops.** The bridge never mirrors a comment it wrote itself. It
checks both `origin` in `comments.json` and whether the author is the
bridge identity. As a backup, Gerrit reviews are tagged
`autogenerated:github-bridge` and GitHub bodies carry a hidden
`<!-- bridge:gerrit/12345/abcd -->` marker. Those markers also let the
mapping be partly rebuilt if `refs/bridge/*` is ever lost.

## 5. Code flow

### 5.1 Gerrit → GitHub

For each open, non-private change in a chain, bottom to top:

1. Fetch the current patch set into `gitmirror`.
2. Push it to `refs/heads/gerrit/<Change-Id>` on GitHub. The first patch
   set is Gerrit's commit itself. Later ones go on top of the PR's history
   (§5.2.1), so the PR keeps every patch set. This branch
   is bridge-owned, and the name stays the same across patch sets. One
   Change-Id can exist on several target branches (for example
   cherry-picks), so changes that target anything other than the default
   branch use `gerrit/<target-branch>/<Change-Id>`.
3. Make sure a PR exists with `head=gerrit/<Change-Id>` and
   `base=gerrit/<parent Change-Id>` (or the target branch for the bottom
   change).
   Title and body come from the commit message, without its `Change-Id`
   and `Signed-off-by` trailers. The PR body links back to Gerrit.
4. Make sure a GitHub stack exists (only for 2+ layers; see §5.4 for the
   API's quirks):
   `POST /repos/{o}/{r}/stacks {pull_requests:[bottom..top]}`. If the chain
   grew, use `/stacks/{n}/add`. If it was reordered or shrank, use
   `/unstack` and recreate it.
5. Record `revision_map` rows.

The push order is all branches first, then the PR/stack edits. Only one stack
is in flight at a time per chain.

**Non-linear chains.** Gerrit allows trees (two changes with the same
parent). GitHub stacks are linear, and a PR can belong to only one stack.
Rule: the bridge takes the longest linear path as the stack. Other branches
become PRs whose base branch is their parent's branch, but they are not
stack members. The bridge comments on them to explain this.

### 5.2 GitHub → Gerrit (squash on import)

A GitHub user builds a stack with `gh stack` or the UI, on branches in the
main repo. Each layer may contain any number of commits. The user never needs
a `Change-Id` or a commit-msg hook. The bridge turns each **layer into
exactly one Gerrit change**:

1. **Walk the stack bottom → top.** For layer *k*, with head commit `H_k`,
   find the layer's **real parent** `P_k`. Walk back through `H_k`'s first
   parents until reaching a commit that is either a known GitHub head of
   change k-1 (any patch set) or, for layer 0, a commit already on the
   target branch. (Not `merge-base(base, head)`: if the lower layer was
   force-pushed and this one wasn't restacked, the merge-base drops further
   down and would fold the lower layer's old patch set into this layer.)
   Then build one synthetic commit `S_k`:
   - `tree = tree(H_k)`
   - `parent` = the Gerrit patch set that maps to `P_k` (or `P_k` itself
     for layer 0). If that is an *older* patch set of change k-1, Gerrit
     shows "needs rebase", and the GitHub side is fixed up by the
     base-branch rule in §5.4.
   - If nothing matches (the base moved to a commit Gerrit has never seen),
     don't upload. Set check `gerrit/sync` to pending with "restack needed"
     and retry on the next push.
   - message: PR title + body, plus a `GitHub-PR: <url>` trailer and
     a `Change-Id` trailer, picked in this order:
     1. The Change-Id already recorded for this PR in `refs/bridge`. Once a
        PR is linked to a change, the link never changes.
     2. A `Change-Id` trailer already on the layer's commits. This is what
        happens when the GitHub user has Gerrit's commit-msg hook installed,
        which we recommend (see §5.4). If the commits carry different
        Change-Ids, use the bottom commit's ID and warn in the
        `gerrit/sync` check.
     3. Otherwise, `I<HMAC-SHA256(key, repo, PR node id)>`, cut to 40 hex
        digits. This is deterministic, and nobody can work it out ahead of
        the bridge to claim it first: the key comes from the webhook
        secret. With no key the bridge derives none.
     If that Change-Id already belongs to a *different* PR or to a change
     the bridge didn't create, refuse and explain in `gerrit/sync`. That
     prevents two PRs from fighting over one change.
   - author: the Gerrit account the push runs as (step 2), when that is a
     user: nobody uploads a commit as someone else's (AOS's rule: "you
     can push to someone else's change, but you can't pretend to be
     them"; Forge Author is a few accounts'), and the email GitHub has
     (a noreply one, say) need not be theirs in Gerrit. The commits'
     sign-offs, others' included, stay in the message. When the bridge
     uploads, the author is the GitHub account that pushed all of the
     branch (every push since it was made, or was at code the target
     has, as §7.1's pusher rule follows them), as GitHub knows them
     (`<id>+<login>@users.noreply.github.com`, which GitHub credits to
     that account whatever its login becomes; the bridge has Forge
     Author), and the bridge itself if no one account did. Not `H_k`'s:
     anyone can write any author into a commit, a Gerrit user's
     included, and the bridge cannot tell whose an email is (Gerrit shows
     it only accounts' preferred emails: fifth and sixth audits); nor the
     PR's author, or whoever clicked "Update branch", if someone else
     pushed: the github plugin may make a noreply address a Gerrit
     account's email, and their amend of the upload would then be their
     own commit to CI (seventh audit).
     Committer: the Gerrit account the push runs as. Gerrit rejects a
     push whose committer email is not one of the uploader's emails
     unless the uploader has Forge Committer, and with `suexec` the
     uploader is the user, not the bridge.
   - author/committer dates: taken from `H_k`. **Squashing is deterministic.**
     The same GitHub state always produces the same `S_k` SHA, so retries
     never create extra patch sets ("no new changes" is a no-op for Gerrit).
2. **Push the chain in one go, as the right owner.** The bridge runs
   `git push gerrit S_top:refs/for/<target>` with `%topic=`, `%wip`/`%ready`
   and reviewer options. Gerrit creates or updates one change per `S_k`,
   and the relation chain matches the stack.

   The account that uploads the first patch set becomes the change's
   **owner**, and Gerrit has no REST endpoint to change the owner later. So
   the push must be done *as the GitHub user's mapped Gerrit account*:
   - Gerrit's SSH `suexec` command runs `git-receive-pack` as another user.
     It is only open to keys listed in `$site_path/etc/peer_keys`, so the
     bridge gets one of those. The bridge then runs
     `git push --receive-pack='suexec --as <account> -- git-receive-pack'
     'ssh://Gerrit%20Code%20Review@gerrit:29418/<project>' …`.
     **Verified on 3.14.4** (`integration/gerrit_test.go`,
     `TestSuexecPushOwnership`): the change's owner and uploader are
     `<account>`. Details that matter:
     - The SSH user name must be exactly `Gerrit Code Review`.
     - `peer_keys` is not `authorized_keys` format. Each line is the
       base64 key blob plus an optional *one-word* comment, with no key
       type. A line with more fields makes Gerrit silently ignore the
       whole file. Gerrit picks up changes to the file without a restart.
     - The peer user can do nothing except `suexec`. A plain fetch as
       the peer hangs instead of failing, so fetches go through `suexec`
       too, or use the bridge's own account.
     - `suexec` can act as *any* account, administrators included. The
       peer key is the most sensitive secret the bridge holds, so use a
       separate key from the bridge account's SSH key.
   - The patch set uploader is that user too. Later patch sets imported
     from GitHub are pushed as whoever pushed to GitHub (the `sender` of the
     push event, mapped).
   - If the GitHub user has no Gerrit account: the bridge account owns the
     change, the author is still the real person, and the PR author is added
     as a CC once a mapping exists. The `gerrit/sync` check says that
     linking an account would fix ownership.
3. **Record** `revisions.json`: `(patchset, S_k)` ↔ `H_k`, with
   `tree(S_k) == tree(H_k)` checked before every write.

**Gerrit → GitHub for a GitHub-born change.** Someone uploads a new patch set
in Gerrit (an edit, "Apply fix", or a rebase):

- **Same parent state** (content changed only): append a commit to the
  user's branch with `tree = tree(new PS)` and message
  "Patchset N". This is a fast-forward, so the user's
  local branch history is preserved and `git pull` just works.
- **Parent changed** (rebased in Gerrit): append a merge commit "Patchset
  N, rebased" of the branch and the new parent's GitHub
  commit, with the patch set's tree, as for Gerrit-born changes (§5.2.1).
  Still a fast-forward, so the history and `git pull` keep working. (Until
  2026-10-18 this force-pushed the Gerrit commit itself.)

**Changes that start in Gerrit** keep the simple path from §5.1. The SHAs
are identical and nothing is squashed.

### 5.2.1 What a force-push does to GitHub comments

Every new Gerrit patch set ends up as a push to the PR branch. That push is
usually a force-push: Gerrit patch sets are amends, not commits added on
top. GitHub does not drop comments when this happens. Each comment keeps
`original_commit_id`/`original_line`, and GitHub re-maps it onto the new
head when it can. When the code under a comment changes, the thread is
marked **outdated**. It is then still shown in the Conversation tab, but
hidden from Files changed. Gerrit does the same thing: comments stay on
the old patch set and are "ported" forward.

**Measured on 2026-10-03** with `experiments/force_push_comments.sh`, on a
native stack of two PRs (`AustinSchuh/bridge-scratch`):

| Case | What was pushed | Result |
|------|-----------------|--------|
| A | New PS for layer 2, commented lines untouched | Nothing outdated. The comments' `commit` moved to the new head; `line` unchanged. |
| B | New PS for layer 2 that edits commented line 32 | Only that thread went `isOutdated`, with `line=null`, and it stays pinned to the last commit where it was valid. The line-31 comment followed the head. |
| C | New PS for layer 1, layer 2 rebased onto it (layer 2's diff unchanged) | Nothing outdated in either PR. The layer-1 comment followed the new layer-1 head too. |
| D | Comment posted with `commit_id` of a force-pushed-away commit (single-comment and review APIs) | **Accepted.** GitHub re-mapped the comments onto the current head right away and did not mark them outdated (that line was unchanged). A commit/line that is not in the PR's diff is rejected with `422 pull_request_review_thread.line could not be resolved`. |

Conclusions:
- A force-push only outdates comments on lines that actually changed. That
  matches what Gerrit does when it ports comments, and it is the same as a
  native restack. The bridge does not have to do anything special.
- A pure rebase of a stack layer does not disturb comments, so restacking
  after a lower layer changes is free.
- A Gerrit comment on an old patch set can be posted to GitHub against
  that patch set's commit, so §6.1 step 5 needs no porting fallback in the
  common case. Porting is still needed when the anchor is not in the old
  commit's diff hunks; the bridge falls back to file-level then.
- Not yet tested: posting against an old commit whose line *has* since
  changed (it is expected to show up as outdated straight away).

Appending a commit instead of force-pushing (§5.2) changes nothing about
where comments land, because GitHub re-maps against the PR diff either
way. It keeps the history, though, and that is what reviewers on GitHub
use: "changes since your last review", the per-commit views, and the
commits their comments were written against. So since 2026-10-17 every
new patch set of a Gerrit-born change goes on top of its PR's head too:

- **Same parent** (an amend): a commit "Patchset N" with the
  patch set's tree, on top of the head. Its body links the patchset
  (`…/+/<change>/<N>`), not just the change.
- **New parent** (rebased in Gerrit, or the change below has a new patch
  set): a merge commit "Patchset N, rebased" of the head and
  the new parent's GitHub commit, with the patch set's tree. The PR's diff
  against its base is still exactly the patch set's own change.
- **Same tree and parent** (say, a commit-message edit): nothing is pushed.

The new parent's GitHub commit is the one on the parent PR's branch,
even when that is made in the same push: a stack rebased in Gerrit at
once, or a new change put on GitHub on top of a change with a new patch
set. The commits are made bottom first, each on the one made below it.
Merging in the parent's Gerrit commit instead (it was, until 2026-11-28)
leaves the upper PR's branch not descending from the lower's: the two
meet at two merge bases, and GitHub diffs the upper PR from the older
one, showing everything merged since (team1868 #203 showed MuJoCo).

The GitHub commits then differ from Gerrit's, as for GitHub-born changes,
and `revisions.json` maps them. At submit the bridge swaps each PR's head
for Gerrit's commit (§6.7), so GitHub can still show it merged.

### 5.2.2 Pushes to a Gerrit-born PR

It should not matter where a change started. Anyone may push to a
Gerrit-born PR's `gerrit/<Change-Id>` branch, by hand or with GitHub's
buttons ("Rebase stack", "Update branch", committed suggestions). The bridge
imports the push like one to a GitHub-born PR (§5.2): one squashed patch set
of the existing change, uploaded as §7.1 says (the pusher if they
uploaded the current patch set, its uploader for a pure rebase, otherwise
the bridge). The change keeps its
owner, Change-Id, commit message and WIP state, which belong to Gerrit. A
layer that merged its base ("Update branch") is squashed onto what it
merged, so its diff stays its own. A stack rebase imports each layer in
order. Until the push is imported, the bridge never pushes over it; if it
cannot be imported, `gerrit/sync` says why.

### 5.3 Conflicts in code

For each change, the stored state includes the last synced `(patchset, gh
head)` pair. On reconcile:

- Only GitHub moved → import (§5.2).
- Only Gerrit moved → export (§5.1, or the append/force-push rule above).
- **Both moved** → Gerrit wins. The new GitHub head is imported as an
  extra patch set *first* (so nothing is lost and it stays visible in
  Gerrit's history), then Gerrit's newest patch set is pushed back. A notice
  is posted on both sides. This should be rare, and the rule has to be
  deterministic, not clever.

### 5.4 Round trips, partial pushes and reparenting

Everything here follows from two rules:

**Rule 1: sameness means the same tree and the same parent tree, not the same
SHA.** When the reconciler compares a Gerrit patch set with a GitHub head,
it counts them as the same revision if `tree` and `tree(parent)` both
match. It then only records the mapping and pushes nothing. Without this, a
commit that reached both sides by different routes would bounce back and
forth forever.

**Rule 2: on GitHub, a PR is always diffed against the same commit Gerrit
diffs it against, even if that means taking it out of the stack.**

The problem, as an example. Gerrit has a chain A ← B ← C, and GitHub
mirrors it as a stack. Each PR's base is the branch of the PR below it:

```
Gerrit                         GitHub (stack)
  C   parent = B1                PR-C   base: gerrit/B
  B1  parent = A                 PR-B   base: gerrit/A
  A   parent = main              PR-A   base: main
```

Now someone amends B into B2 and pushes **only B** (not C). Gerrit is
fine with that:
- C keeps its parent B1, and Gerrit shows "needs rebase".
- Gerrit still diffs C against B1, so reviewers see only C's own edits.

The bridge moves branch `gerrit/B` to B2. On GitHub, PR-C's base is
`gerrit/B` (now B2), and GitHub diffs a PR against
`merge-base(base, head)`. B2 and C only share history back at A, so
**PR-C now shows B1's changes as well as C's**:
- Reviewers on GitHub see a different diff than reviewers on Gerrit.
- Comments on the B1 lines inside PR-C have no place to go in Gerrit.
- Native GitHub behaves the same way when a lower layer is pushed without
  restacking. The difference is that the bridge has to keep both diffs
  equal.

The fix. The bridge creates a branch `gerrit-base/<C's Change-Id>`
pointing **at B1**, and changes PR-C's base to it:

```
Gerrit                         GitHub
  C   parent = B1                PR-C   base: gerrit-base/C (= B1)  ← own stack
  B2  parent = A                 PR-B   base: gerrit/A    ┐ stack
  A   parent = main              PR-A   base: main        ┘
```

- GitHub now diffs PR-C against B1, exactly as Gerrit does.
- The cost: PR-C has to **leave the stack**. GitHub only allows PRs in one
  stack when each PR's base is the head branch of the PR below it, and
  `gerrit-base/C` isn't PR-B's head branch. So the stack becomes [A, B],
  and C, with anything above it, forms its own stack.
- The bridge comments on PR-C: "Based on an outdated version of PR-B.
  Rebase in Gerrit or run `gh stack rebase`."
- When someone rebases C onto B2, from either side, PR-C's base goes back
  to `gerrit/B`, the stack becomes [A, B, C] again, and `gerrit-base/C` is
  deleted.

**What splitting or rejoining a stack costs** (measured 2026-10-03 on
`bridge-scratch`: unstack, retarget a PR's base, and recreate the stack):
- **Kept:** all review comments and threads, their resolved state, their
  outdated state and line anchors, review history, and the PRs themselves.
  None of that belongs to the stack.
- **Changed:** the stack gets a **new number**. Stack #5 became #6, and
  links to the old stack stop working. The bridge never treats a stack
  number as an identity. It stores it only to know which stack to unstack,
  and the cross-link block (§6.0) shows the current one.
- **Timeline noise:** each affected PR gets `removed_from_stack`,
  `base_ref_changed` and `added_to_stack` entries. These are timeline events
  only. They are not comments and don't email reviewers.
- **Approvals (the real cost):** GitHub's "dismiss stale approvals" rule
  dismisses an approval whenever a PR's *merge base* changes. Splitting
  changes PR-C's merge base, and so does the earlier push of B2. So
  GitHub-side approvals on the affected PR are dismissed. The design
  absorbs this:
  - GitHub approvals don't gate anything. Gerrit votes do, and they reach
    GitHub as the `gerrit/submittable` check (§6.7). So the mirrored repo
    should **not** enable GitHub's required reviews or "dismiss stale
    approvals". `gerrit/submittable` is the only required gate.
  - If dismissal is enabled anyway, the bridge ignores dismissals made by
    GitHub itself (`review_dismissed` with a `dismissal_commit_id`, on a
    push) or by a bot. It does not remove the matching Gerrit vote.
    Gerrit's own `copyCondition` decides whether a vote survives a rebase.
  - Where GitHub owns the branches (its approvals are the gate), an
    approval mirrored either way that GitHub dismissed on a push is
    approved again, as its reviewer (their link), on the new head, if
    Gerrit kept their vote across that patch set (a trivial rebase), once
    per dismissed approval; not their own change, nor after a person's
    or a bot's dismissal. GitHub dismisses approvals on a change of the
    PR's base too, as whoever changed it, naming no commit: the bridge,
    moving a PR onto the branch once the PR below it merged (team1868
    #204). That dismissal, by the bridge's account with GitHub's own
    message ("The base branch was changed."), is approved again the
    same way; one with any other message (the bridge's own) or by anyone
    else is not.

The general form: for every PR, if its head's parent is the current head
of the PR below it, the PR stays in the stack. Otherwise it gets a frozen
`gerrit-base/…` branch at its real parent and starts a new stack. Where
GitHub owns the branch (§3.1), it and the PRs above it are in no stack:
GitHub offers a stack's bottom for merging, and merged it lands on the
frozen base, not the branch (team1868 #209). Nor is a PR frozen while
GitHub restacks it: one still in a stack on the branch of the change
below, whose change sits on an older patch set of that change, whose
newer one is GitHub's restack imported, keeps its base and stack for
GitHub to restack it next.

Frozen bases are not named `gerrit/<Change-Id>/base`: git refs cannot be
both a file and a directory, so that branch could never coexist with
`gerrit/<Change-Id>`.

**Verified live (2026-10-04)** with a 3-change chain mirrored from the test
Gerrit to `bridge-scratch` (PRs #7, #8, #9): amending only the middle change
moved PR #9 to `gerrit-base/…` (diff still only its own file) and the
stack became [#7, #8]; rebasing it rejoined the stack through
`/stacks/{n}/add` and deleted the frozen branch; abandoning the middle
change closed its PR with one comment and froze the layer above;
restoring it reopened the PR and rebuilt the stack; WIP toggled draft; a
fourth layer was added to the existing stack.

The alternative would be to leave PR-C in the stack and accept the bloated
diff, as native GitHub does. That is rejected because comments made on the
extra lines could not be mirrored to Gerrit.

- Verified on 2026-10-03:
  - `/unstack` takes no body and **dissolves the whole stack**
    (`204`). Splitting a stack therefore means unstacking it and creating
    the two halves again.
  - A stack needs **at least 2 PRs**. A single layer left on its own is a
    plain PR with no stack.
  - A stack's bottom PR may target any branch, including a frozen base:
    `[PR2 → frozen-base, PR4 → layer2]` was accepted.

The scenarios:

- **Push to GitHub → sync → fetch from Gerrit → amend → push to Gerrit.**
  The fetched commit carries the change's Change-Id (from the squash
  message or the user's own trailer), so Gerrit treats the push as a new
  patch set of the same change. The bridge sees that only Gerrit moved and
  exports it to the PR branch (fast-forward or force-push, §5.2). If the
  user pushed something Rule 1 counts as the same revision, nothing
  happens.
- **Push to Gerrit → sync → pull the GitHub branch → amend → push to
  GitHub.**
  - To the same branch (`gerrit/<Change-Id>`, which collaborators may push
    to, or the user's own branch): GitHub moved, so the bridge imports a
    new patch set, with the bridge's own message (it never uploads the
    PR's commit itself, so the SHAs differ even for one commit with a
    Change-Id).
  - To a *new* branch with a new PR carrying the same Change-Id: the
    Change-Id is already linked to another PR, so the bridge refuses and
    points at the existing PR (§5.2 step 1).
  - **Recommendation:** everyone installs Gerrit's commit-msg hook. Then
    every commit has its Change-Id from the start, so a commit has the same
    identity whichever way it travelled, and most of these cases become
    no-ops.
- **Both moved between two reconciles:** see §5.3. Gerrit wins, and the
  GitHub revision is kept as an extra patch set.
- **Partial chain push in Gerrit** (amend change 2 of 4, push only up to 2):
  changes 3 and 4 are still on patch set 1 of change 2, which Gerrit shows
  as "needs rebase".
  - GitHub: PR2's branch moves to patch set 2.
  - PR3 moves to a frozen base `gerrit-base/<C3>` (pointing at C2 patch
    set 1) under Rule 2, so its diff stays exactly C3.
  - The stack splits into [PR1, PR2] and [PR3, PR4].
  - The bridge does **not** rebase anything on its own. Gerrit users
    expect "needs rebase" to stay until they act.
- **Partial push on GitHub** (force-push layer 2 without restacking): the
  mirror image. The bridge imports patch set 2 of C2. Under §5.2's
  real-parent walk, C3's parent is still patch set 1, Gerrit shows "needs
  rebase", and Rule 2 splits the GitHub stack to match.
- **Reparenting or reordering** (in Gerrit via rebase/"edit parent", or on
  GitHub via `gh stack` reorder): reconciliation is level-triggered, so the
  bridge recomputes the linear stacks from the current patch sets' parents
  and applies the difference in a fixed order:
  1. push the head branches and frozen base branches;
  2. `/unstack` the stacks that changed;
  3. retarget PR bases (`PATCH /pulls/{n} {base}`);
  4. create the new stacks;
  5. delete frozen branches nothing uses any more.
  A change that is moved out of a chain (rebased onto the target branch)
  becomes a stack of its own. A change moved between chains joins the
  other chain's stack.
- **Abandoning a change in the middle of a chain:** Gerrit leaves its
  children on the abandoned commit. Rule 2 handles this: the children move
  to a frozen base, and the closed PR leaves the stack.

## 6. Review flow

### 6.0 Cross-links

Each side always links to the other, so users can find it.

- **GitHub PR body:** a block the bridge owns, between
  `<!-- bridge:links -->` markers. It holds the Gerrit relation chain, top
  first as in Gerrit and shown even for a single change. Each entry links
  to its Gerrit change and its PR, and this PR's own entry links to the
  current patch set. The PR links go through `redirect.github.com`
  (`[#N](https://redirect.github.com/<owner>/<repo>/pull/N)`): a bare
  `#N`, or a github.com link, is a reference, which GitHub notes in the
  linked PR's timeline ("mentioned this pull request"), and every PR's
  chain lists the others' and is rewritten as the chain changes, so the
  timelines filled with them (team1868, 2026-11-28).
- **PR title and description = the commit message, both ways, wherever
  the change started.** The title is the subject, and the description
  (above the block) is the rest, without the `Change-Id`, `Signed-off-by`
  and `GitHub-PR` trailers. Whichever side changed since they last agreed
  (`synced_text`) wins: a GitHub edit becomes a new patch set with that
  commit message (`PUT /changes/N/message`, same files), made as the
  editor through Run-As, or as the bridge for someone without a Gerrit
  account, as pushes are; the trailers are kept. If Gerrit refuses, or
  both sides changed, a notice says so and Gerrit's version goes back on
  the PR. A `Signed-off-by` written in the description is added to the
  commit message's sign-offs (alone, it is an edit too); the description
  never shows them, so one cannot be removed from GitHub. Draft and WIP work the same way (`synced_wip`): toggling either
  sets the other, as the person who did it. Later imported patch sets keep
  the change's commit message, adding the new commits' sign-offs.
- **GitHub checks:** every `gerrit/*` check run's `details_url` points at
  the Gerrit change, so it is one click from the merge box.
- **Gerrit change:**
  - When a PR is first linked (or re-linked), the bridge posts a change
    message, "GitHub: <PR url> (stack #S)". It is tagged
    `autogenerated:github-bridge:link`, so the change log shows it but it
    can be filtered out.
  - GitHub-born changes also carry the `GitHub-PR: <url>` commit-message
    trailer, and the project's `commentlink` config turns it into a link.
  - Later: a small Gerrit UI plugin that shows a "GitHub PR" chip in the
    change header, fed by the bridge's `GET /links/<change>` endpoint. That
    way Gerrit-born changes get a permanent link too, without a commit
    message edit.
- **Each mirrored comment** ends with a small "view on Gerrit / view on
  GitHub" link that goes to the original comment.

### 6.1 Anchoring comments (`internal/anchor`)

Translating a Gerrit comment `(patchset P, path, side, range)` into GitHub:

1. `commit_id = revisions[P].gh_head`. For Gerrit-born changes this is
   the same SHA. For GitHub-born changes it is the squashed-from head. In
   both cases the trees match, so the line numbers do too.
2. `side`: Gerrit `REVISION` → `RIGHT`; Gerrit `PARENT` → `LEFT`.
3. Range: `start_line = range.start_line`, `line = range.end_line`. GitHub
   has no column precision, so a range covering part of a line covers the
   whole line there; Gerrit has the exact range, for whoever cares.
4. **Diff-hunk constraint.** GitHub only accepts line comments on lines that
   appear in the PR's diff (changed lines plus context). Gerrit accepts
   comments on any line. If the line is outside the hunks, post a
   *file-level* comment (`subject_type=file`) that starts with
   `` `path:L120-L124` `` and a quoted snippet. The mapping remembers the true
   anchor, so a reply from GitHub goes back onto the right Gerrit line.
5. **Old revisions.** If P is no longer the PR head, post with
   `commit_id = old sha`. GitHub accepts force-pushed-away commits and
   re-maps the comment onto the head if the line still exists (verified in
   §5.2.1, case D). Only if that fails with a 422, port the anchor to the
   latest revision (step 6) and add "(from patch set P)".
6. **Porting.** Line mapping between two revisions of the same file uses a
   diff of the two blobs, the same approach as Gerrit's "ported comments". If
   the line was deleted, fall back to a file-level comment.
7. `/COMMIT_MSG` comments become PR-level comments that quote the commit
   message lines. GitHub has no commit-message anchor.
8. `/PATCHSET_LEVEL` comments become a review body (if they came with a vote)
   or an issue comment.

Going GitHub → Gerrit is the same process in reverse. `commit_id` → patch
set; `LEFT` → `PARENT`; GitHub's `original_commit_id`/`original_line` is used
for outdated comments, so the comment lands on the patch set it was written
against.

**Comments on intermediate commits** (GitHub-born, multi-commit layers):
a reviewer may comment in GitHub's per-commit view on a commit `C` that is
not a layer head. Gerrit never saw `C`, so the anchor is *ported* (step 6)
from `C`'s blob to the patch set built from the nearest later head that
contains `C`. If the line doesn't survive, the comment falls back to
file-level and gets a note "(on commit abc1234)".

### 6.2 Threads, replies, resolution

- Each GitHub review thread maps to one Gerrit comment thread (the root plus
  its `in_reply_to` chain). Replies are mirrored as replies.
- Gerrit has no thread object. "Resolved" is the `unresolved` flag of the
  last comment. GitHub has an explicit `resolveReviewThread` mutation. The
  rules:
  - Gerrit reply with `unresolved=false` → GitHub `resolveReviewThread`.
  - GitHub resolve → Gerrit reply "Done" (empty or short body) with
    `unresolved=false`, authored as that user if possible.
  - The two unresolve cases mirror these.
- PR issue comments have no threads. A top-level Gerrit message is posted as
  an issue comment, and an issue comment becomes a patch-set-level comment.

### 6.3 Batching

Gerrit publishes a reply as one atomic `SetReview` (message, comments and
votes together). GitHub has the same shape: a *review* (body, comments and
event). The bridge keeps them as single units:
Gerrit `SetReview` ⇄ GitHub `POST /pulls/{n}/reviews` with all comments
attached. One notification per side instead of N.

Exception: a standalone GitHub reply in an existing thread
(`POST /pulls/{n}/comments/{id}/replies`) becomes a one-comment `SetReview`.

**Attribution and the comment map (GitHub → Gerrit).** A comment posted
as its author (Run-As) is just their text: Gerrit already shows who wrote
it. One the bridge posts under its own account (an unlinked user, an
edited comment, or Run-As refused) starts with `**@login**
([GitHub](<comment URL>)):`. Either way the bridge then finds its Gerrit
copy by what it posted: a comment by the bridge (or by the user, tagged
`github-bridge:mirror`), not mapped yet, at the same patch set, file, line,
range, side and parent, with the same text; identical comments pair up
oldest first. That is how a new comment enters `comments.json`, and why a
crash between posting and saving it does not post it twice, so
`omit_duplicate_comments` is not used (it would drop a second, separate
"Done"). The header's link is also read back, but only from the bridge's
own posts: a user's text may imitate the header.

### 6.4 Votes

Configurable per label. The default:

| Gerrit                 | GitHub                                               |
|------------------------|------------------------------------------------------|
| Code-Review +2         | Review `APPROVE` (by a mapped user with write access)|
| Code-Review +1         | Review `COMMENT` with "+1" (GitHub has no weak approve)|
| Code-Review -1         | Review `COMMENT` with "-1"                           |
| Code-Review -2         | Review `REQUEST_CHANGES`                             |
| Vote removed           | Dismiss review                                       |

GitHub → Gerrit: `APPROVE` → +2 if the user has the right in Gerrit,
otherwise +1. `REQUEST_CHANGES` → -1 (configurable to -2). A review the
bridge gets to after its author voted Code-Review in Gerrit themselves
(voted, reset or removed their vote: their own change messages, not the
bridge's) is mirrored as text, saying it was not counted: an approval
mirrored late, the bridge busy or down, must not undo a veto given since,
nor a change request a +2 (seventh audit). A person's
dismissal of an approval → the reviewer's positive Code-Review vote on the
current patch set reset to 0, as them, unless they voted Code-Review up in
Gerrit themselves since (the owner's call, 2026-10-19). Whoever may
dismiss reviews on GitHub may so withdraw a reviewer's approval. Whether
they voted again is read from their own change messages, not the vote's
date: Gerrit dates a vote it copies to a new patch set by that patch set,
so a patch set uploaded (by anyone) between the dismissal and the bridge
seeing it would otherwise keep the vote (sixth audit). The review need not
have been mapped (one dismissed while being mirrored never is, though its
vote was cast). If Gerrit refuses the reset (anyone can fill a change up
to its message limits), the bridge deletes the vote instead; if it cannot
(Gerrit refuses that too, or the reviewer's login no longer maps to the
account the review was mirrored as), it says so, once, on the PR and the
change.

A GitHub approval on a stack layer applies only to that layer's Gerrit
change. This matches the semantics on both sides.

GitHub shows what Gerrit counts: when a reviewer's Code-Review vote no
longer agrees with their GitHub approval or change request (they changed
it in Gerrit, a new patch set reset it, or it was never cast), the bridge
dismisses the review, saying what the vote is now. Only reviews already
mirrored are checked, and only for reviewers with a Gerrit account; a
change request that cast no vote (on a commit Gerrit lacks, or only just
pushed) stays, though it disagrees with the reviewer's older +2: Gerrit
has its text, saying it was not counted (seventh audit).

### 6.5 CI

**GitHub follows Gerrit.** Gerrit's CI is the only CI.

- Every GitHub push becomes a Gerrit patch set (§5.2). Gerrit's CI triggers
  on that patch set exactly as it would for a `git push` to Gerrit. Nothing
  on the GitHub side starts CI.
- The bridge mirrors the results back to the PR head commit as GitHub check
  runs. It uses `revisions.json`, so this works for squashed GitHub-born
  revisions too.
  - Each CI label (`Verified`, plus any configured extras) becomes a check
    run `gerrit/<Label>`. Its state comes from the vote: queued/in-progress
    while there is no vote on the current patch set, success for +1, and
    failure for -1. `details_url` points at the Gerrit change.
  - Messages from the CI account (by `tag`, e.g. `autogenerated:ci`) become
    the check run's summary text, with its links.
  - The overall submit requirement result becomes check run
    `gerrit/submittable` (§6.7).
- GitHub branch protection marks `gerrit/Verified` and `gerrit/submittable`
  as required. That way the GitHub merge box shows the same gate Gerrit
  enforces.
- GitHub Actions workflows that gate code should be turned off in the
  mirrored repo, or treated as advisory only. Their results are **not**
  copied to Gerrit.
- **Trust reuses gerrit-buildkite's model, unchanged.** gerrit-buildkite
  starts a build on `patchset-created` only if the event's **uploader** is
  in the Gerrit group `Verified Users` (`ls-members --recursive`). A
  `comment-added` whose body has a line that is exactly `retest` also
  starts a build, but only if its **author** is in that group. The bridge
  works with this rather than around it:
  - Imports are pushed *as the mapped Gerrit user* (`suexec`, §5.2 step 2),
    so the uploader in `patchset-created` is the real person.
    gerrit-buildkite's check then applies to GitHub users exactly as it
    does to Gerrit users. No CI-side changes are needed.
  - **The bridge account must not be in `Verified Users`.** When a GitHub
    user has no Gerrit mapping, the bridge uploads as itself. Leaving it
    out of the group means unrecognized pushes never start CI.
  - A recognized user can start or retry CI from GitHub by commenting
    `retest`. The comment is mirrored with Run-As (§7), on the patch set
    GitHub had when they wrote it (§7.1), so Gerrit sees them as the
    author and gerrit-buildkite builds that patch set. Posted as its author,
    the comment is just their text, so `retest` stays a line of its own.
  - The bridge reads the same group (REST
    `GET /groups/{id}/members?recursive`, cached briefly) so GitHub can
    explain what's going on. When the uploader isn't recognized,
    `gerrit/Verified` stays *queued* with the summary "CI not started:
    uploader is not in Verified Users. A trusted reviewer can comment
    `retest`."
  - The group name is a config value (`ci.trusted_group`, default
    `Verified Users`, which gerrit-buildkite hard-codes; it may not be
    empty). The bridge refuses to start if its own account is in it, or
    if it cannot tell, and stops if its account joins it (directly or
    through an included group) while it runs: CI would then build
    everything the bridge uploads or posts as itself (fifth and sixth
    audits). The watch reads the group afresh each minute, and stops the
    bridge too if it cannot read it for ten minutes running (seventh
    audit). Set it to the group gerrit-buildkite reads, which it names
    itself: the bridge cannot check that.
- **CI results come from Buildkite, not from CI's messages**
  (`ci.buildkite`; `internal/buildkite`). gerrit-buildkite builds a patch
  set with `commit` = the Gerrit revision, so the bridge lists the
  pipeline's builds of that commit (`GET …/builds?commit=`, a read_builds
  token). It reads them whenever it syncs a change, which CI's own
  "Build Started" and vote messages trigger.
  - `gerrit/Verified` on GitHub: while there is no vote, the newest
    build's state ("CI running", "CI failed; waiting for the vote"), with
    `target_url` = the build. The vote still decides success or failure.
  - **Gerrit's Checks tab** (`internal/gerritchecks`). A small UI plugin,
    `plugins/bridge-checks.js` (`bridge --checks_plugin` writes it), is a
    ChecksProvider: for each patch set it fetches
    `GET <ci.checks_url>/checks/<change>/<patch set>` from the bridge,
    which answers with Gerrit `CheckRun`s: one per Buildkite job (or per
    build before it has jobs), each retry of the build a new attempt,
    running/scheduled/completed, with a result (passed, failed with exit
    status, canceled, not run) linking the job. Its **Rerun** action posts
    `retest` as the signed-in user, so gerrit-buildkite's own trust check
    decides, exactly as if they had typed it. The plugin polls every 30s.
  - The browser cannot call Buildkite (that needs the token), hence the
    bridge in the middle. `/checks` is public: it shows only changes in
    the bridge's project that anonymous users can see (it reads the change
    without credentials), caches each answer 15s, and computes at most 4
    at once. It sends CORS headers for Gerrit's origin, for when the
    bridge is not proxied under Gerrit's host.
- Without `ci.buildkite`, the older fallback applies: messages from
  `ci.account` matching `ci.message_pattern` ("Build
  Started|Succeeded|Failed: <url>") give `gerrit/Verified`'s text and link,
  and there is no Checks tab.

### 6.6 Lifecycle

| Event                     | Mirror                                          |
|---------------------------|-------------------------------------------------|
| WIP on/off                | Draft / ready for review, both ways (§6.0)      |
| Abandon / Restore         | Close / Reopen (stack: `/unstack` that layer); and back: closing or reopening the PR abandons or restores the change as whoever did it, if Gerrit lets them (else the PR is put back, with a notice). Administrate Server does not carry through Run-As, so administrators need an explicit Abandon grant (`refs/*`, All-Projects) to abandon others' changes this way |
| Private change            | **Never mirrored**                              |
| Reviewer added / attention| Where GitHub owns the branches: Gerrit's attention set and GitHub's pending review requests are both "whose turn it is", and what changes on either side since the bridge last looked is carried to the other. Gerrit → GitHub, only what a person in CI's trusted group does (Gerrit names who, by the message, or the reviewer update about that reviewer, made in the same second; not if two people acted in that second; what the bridge did, as itself, as someone (Run-As) or by importing a push, and what nobody is named for, is not carried, nor what CI does, trusted or not (where its account is configured): so turns handed or taken with the hovercard, or by a reply with no text, votes or comments, which Gerrit records no one for, are not carried, but those of a reply with any are; nor are a CC's, until they are a reviewer; nor anyone's whose Gerrit account has no username. Anyone who acts in the same second as a trusted person's reply may have it taken for theirs; and a Gerrit plugin that adds reviewers on upload, as its uploader, would have them asked. When the trusted group cannot be read, it waits for the next sync): a reviewer put in the attention set is asked to review the PR (a turn for someone asked already is seen as it is, whoever gave it; again, if they have; not if they reviewed after it, when they are taken out of it instead: a review the bridge posted for a Gerrit reply is nobody answering); taken out of it (removed, or they replied: their own doing is carried even if they are not trusted, as it only withdraws their own request) the request is withdrawn, but not when Gerrit clears the set (WIP, abandoned, submitted), nor a reviewer removed while out of it (as on a WIP change); the newest patch set a trusted person uploaded asks again whoever last requested changes on GitHub, once each (recorded per person: a withdrawal after stands; Gerrit hands nobody the turn on an upload), unless they uploaded it, reviewed it or a later patch set's commit on GitHub, were taken out of the attention set at or after it (not by Gerrit clearing it), or were last removed as a reviewer after their review (the bridge's own taking their turn, for a request that ended, is not a removal; a review of a GitHub commit recorded as no older patch set, such as a push not yet imported, counts as reviewing a later one); while a newer one's uploader's trust cannot be told, it waits; a patch set counts as its uploader's only once the bridge has recorded exporting it from Gerrit (its export, or Gerrit's own commit as the PR's head; never one also recorded as imported, nor a GitHub push with its tree), as an import looks like its author's upload; a turn given or taken with a patch set recorded neither way waits for the record while that patch set is current, and is nobody's once a later one is (so a %r= with a patch set withheld from GitHub is not carried); one whose export record was lost is found later as Gerrit's own commit on GitHub, and counts as its uploader's where the change was born in Gerrit; on a PR from GitHub it stays recorded neither way, so its turns and asks are missed; a patch set never recorded (withheld from GitHub) holds back only itself. Who is trusted is read afresh each sync. A Gerrit reviewer with no GitHub account is not asked, nor later once they link one. Requests for teams are not carried. GitHub → Gerrit: someone asked becomes a Gerrit reviewer, or is put in the attention set (a request carried late, made while a draft or whose Gerrit side failed, not if they were removed as a reviewer, or taken out of the attention set by someone, after it was first seen); a request that ends (withdrawn or reviewed) takes them out of it, whoever gave the turn, if given before the end (a request made while a draft too): a turn the bridge had not seen, if given by the last look that saw them asked; one it had, if seen by the first look that saw the end (so not one given while an end waits on a lookup); and a turn given before a request ended is not asked for after. Each request is kept, from when it was first seen, until the turn it was for is settled (taken, gone, or found to be a new one): a turn not yet seen when it ended (a CC's, a draft's, one whose lookup failed) is taken once it is; a PR reopened gives back the turns its abandon took, once for each abandon (tried again while it fails, the request kept), but not to whoever was removed as a reviewer since (what the bridge does on GitHub's behalf, such as marking a change ready, may still give turns in Gerrit nobody is asked for on GitHub); someone with no Gerrit account yet is said so on the change once per request (asked again after a withdrawal, said again; not bots; a note that hands nobody the turn; said again if the state could not be saved after), and added once they have one. The turns the bridge gives are recorded as it gives them, and each turn seen is kept with when Gerrit says it was made (one made again later is new); someone it asks again on GitHub for a new patch set gets the turn in Gerrit too, and someone whose request it withdrew is not asked again in the same sync. A PR worked on GitHub alone so never has the bridge write to GitHub for its reviewers. Not while a draft, either way, but for withdrawals (a turn handed while a draft to someone asked before it was one is seen, so its end withdraws the request): once ready (which queues the comment sync); comments that fail or do not settle do not hold reviewers up; a change linked to another PR starts again; a PR from before the reviewer sync first ran (refs/bridge/reviewers-since, recorded once) is taken as it is. A Gerrit account's GitHub account: its link, else the directory's, else an override's login or its username as the mapping matches them, only if the mapping maps it back (checked as for anyone, but writing no identity pin: these lookups are for whoever a reviewer or request names, not for anyone who acted); a lookup that cannot answer for now is tried again next sync (a request whose end waits on one, asked again meanwhile, is a new request, even before anything was done in Gerrit; a turn waiting on one, taken meanwhile by someone trusted, withdraws the request it was for; someone asked for the Gerrit turn they hold needs no lookup), and a refusal Gerrit or GitHub gives for good (a 4xx but a conflict, a rate limit or, from GitHub, a 401) is not. Not where Gerrit owns the branches |
| Hashtags                  | Labels (optional)                               |
| Commit message edit (new PS) | PR title/body updated, and back: a PR edit is a commit message edit (§6.0) |

### 6.7 Submit and merge

- **Gerrit submit** (single change or the whole chain): Gerrit updates
  `main`, and replication copies it to GitHub. If submit used
  fast-forward/merge, GitHub sees the PR head SHAs in `main` and
  auto-detects the merge. Otherwise the PR heads are not the merged commits
  (rebase/cherry-pick submits, and PRs with patch-set history). For
  Gerrit-born PRs the bridge swaps the heads in (next point). Other PRs are
  closed with "Merged in Gerrit as change N.". The `gerrit/<Change-Id>`
  branches are then deleted, and GitHub retargets the remaining stack
  layers.
- **Showing the PRs as merged (measured 2026-10-11).** GitHub marks a PR
  merged only when its head commit arrives on the PR's **base** branch. A
  stacked PR is based on the layer below, so a pushed-in chain leaves every
  layer but the bottom open (native stacks do not retarget on push merges,
  even after a minute), and once the commits are in, the PR can no longer
  be retargeted ("no new commits"). So when Gerrit reports a change merged
  and the PR's head is exactly the merged commit, the bridge immediately
  takes the PR out of its stack and retargets it to the target branch.
  A PR whose head is not the merged commit first has its head swapped for
  it, a force-push of the same files: a Gerrit-born PR's patch-set history
  (§5.2.1), a GitHub-born PR's commits that Gerrit squashed (the author's
  branch; a fork only if it allows maintainer edits), and submits that
  rebased the commit. `/submit` does both before submitting.
  Replication then lands the commits and GitHub shows it merged. The
  bridge hears the merge event within a second, while replication waits
  `replicationDelay` (default 15 s; AOS uses the default). A full
  reconcile of the branch can take longer than that (many open PRs,
  comment syncs queued by a resync), so a `change-merged` event queues a
  `merged/N` key that does only the swap and retarget (`PrepareSubmit`),
  goes to a worker that takes only such keys (so it never waits for a
  busy one; third audit), and takes the branch lock ahead of anyone else
  waiting for it; the full reconcile follows (audit follow-up
  2026-10-19; slow or late reconciles are logged). It still waits for
  whoever holds the branch lock (comment syncs already running, say), so under
  heavy load replication can win. If replication wins anyway, or the
  submit rewrote the commit (rebase, cherry-pick, any GitHub-born squash
  that is not a no-op), the PR is closed with a "Merged in Gerrit" notice.
  That happens when replication wins, or for a fork without maintainer
  edits.
  A PR's head branch is never deleted while the PR is open (that would
  close it unmerged). Verified with `tools/testenv/rehearsal.sh`.
- **GitHub merge button**: branch protection lets only the bridge App push
  to `main`, so a GitHub merge cannot happen directly. Without it, anyone
  with write access could merge on GitHub; Gerrit would never see it, and
  replication (`force`) would then erase it from `main` while the PR stays
  "merged". The test instance does it with a ruleset on `main` (no updates,
  force pushes or deletion; `gerrit/submittable` required) that only
  replication's deploy key bypasses (`docs/test-instance.md`). For AOS
  (an organization's public repo) the same ruleset can name the
  replication account or App as its only bypass. Instead:
  - A required check `gerrit/submittable` reports Gerrit's submit
    requirements, so GitHub's merge box reflects whether Gerrit would allow
    the submit.
  - A user who wants to land code from GitHub comments `/submit` (or adds a
    `submit` label). The bridge calls Gerrit
    `POST /changes/{id}/submit` as that user (or on their behalf), which
    submits the whole chain up to that layer.
  - **Implemented** (`internal/reconcile/commands.go`): `/submit` on a
    line of its own in a PR conversation comment submits the change, and
    with it the changes below it, **as the commenter's mapped Gerrit
    account** through `X-Gerrit-RunAs` (the bridge account needs the global
    Run As capability). Gerrit's permissions and submit rules decide;
    a refusal is quoted back on the PR, and unmapped users are told why
    nothing happened. Each command runs once: the reply carries
    `<!-- bridge:cmd/<comment id> -->`, so no state is needed. After the
    merge, Gerrit's events close the PRs, and the bridge deletes its own
    `gerrit/<Change-Id>` branches once no open PR is based on them
    (GitHub-born branches belong to their authors and are kept).
    Verified live on `bridge-scratch`: `/submit` on the top of a two-layer
    GitHub-born stack first quoted Gerrit's refusal (the layer below had a
    newer patch set), then after a restack on GitHub submitted both changes
    as alice; the same on a Gerrit-born chain retargeted the remaining
    layer to `main`.
  - **The native merge button (investigated 2026-10-04).** GitHub merges
    stacks itself: bottom-up, through the merge queue or the asynchronous
    merge API, which is the only merge API that supports stacks
    ([docs](https://docs.github.com/en/pull-requests/get-started/about-stacked-prs)).
    Either way GitHub writes `main`, which Gerrit owns, so the button
    cannot simply be allowed. Options:
    1. **Block it (recommended now).** Protect `main` so only the
       replication account may push; the merge box then says merging is
       blocked, `gerrit/submittable` shows why, and people use `/submit`.
    2. **Treat "add to merge queue" as `/submit`.** With a required merge
       queue, enqueueing fires a `merge_group` `checks_requested` webhook
       and the queue waits for required checks. The bridge could submit
       the PR's change in Gerrit and then fail its check on the merge
       group, so GitHub never merges; replication lands the commits, and
       GitHub marks the PRs merged if their head SHAs reach `main`
       (fast-forward or merge-if-necessary submits only). The queue would
       show the entry as failed, which is confusing, and merge queues need
       an organization-owned repository, so this cannot be tried on
       `bridge-scratch`. Worth an experiment on an org repo.
    3. Letting GitHub merge and replaying into Gerrit would make GitHub the
       source of truth for `main`, contradicting §3.

## 7. Identity

**As built (2026-10-10).** GitHub logins map to the Gerrit account with
the same username, which is how Gerrit's github plugin names the accounts it
creates (AOS uses it); `identity.github_to_gerrit` overrides exceptions.
Everything a mapped GitHub user does reaches Gerrit **as that user** via
Run-As (`X-Gerrit-RunAs`; the bridge needs the global Run As capability):
comments, replies, edits, resolutions (as whoever resolved the thread on
GitHub), uploads (`suexec`), `/submit`, and votes from GitHub reviews
(approve = Code-Review +2, stepped down to +1 if the user may not give +2;
request changes = -1). Gerrit records the bridge as `real_author` and
shows "Performed by … on behalf of …". Because these posts are authored by
the user, the bridge recognizes its own by tag instead (`github-bridge:mirror`
for posts as a user, `autogenerated:github-bridge` for its own), and votes
it cast for a GitHub review are not announced back on the PR. Unmapped
users are posted by the bridge account with their name in the text, and
never vote. A Run-As refusal falls back to the bridge account, minus any
vote: the bridge never votes as itself. Verified live: a `retest` posted on
GitHub by a trusted user started gerrit-buildkite.

**An LDAP directory of GitHub accounts (`identity.ldap`, built
2026-11-20).** Where Gerrit signs people in with LDAP (`auth.type =
LDAP`), usernames are LDAP uids, not GitHub logins, and matching them is
wrong both ways: GitHub's `AustinSchuh` is not Gerrit's `austin`, and
whoever owns the GitHub login `james` is not our james (an older GitHub
account would even pass the pin's age check). Such a deployment lists
GitHub accounts in LDAP instead, and the directory is then the only
mapping: entries
of an auxiliary class (`githubAccount`, with `githubLogin` and the
numeric `githubId`) under a base DN, whose `uid` is the Gerrit username.
Only the directory's administrators write them, so an entry is as
trusted as an `identity.github_to_gerrit` override:
- The bridge reads them over LDAPS, anonymously, verifying the server
  against a CA file (never without verifying), the whole set every
  `refresh_interval` (5 minutes), and looks people up in that read: by
  the numeric id GitHub says the actor with, never the login, which a
  rename frees (a renamed user stays theirs; the new holder of the old
  login is nobody). An actor GitHub gives no id (a mannequin, say) is
  nobody. The read binds anonymously first, logs how many entries it
  found, and warns when it finds none (an ACL that keeps anonymous binds
  from reading succeeds with nothing).
- It is the only mapping: everyone the bridge acts as must be in it,
  under their Gerrit username (the owner's call, 2026-11-21). Whoever it
  does not list is nobody; nothing falls back to overrides or username
  matching, and the config refuses `github_to_gerrit` or
  `match_usernames: true` beside it.
- What an entry names is checked as an override's is: an active account
  (asked every time, never reused: one deactivated just now is not acted
  as), a username Gerrit reads as itself, not the bridge's own, acted as
  by Gerrit's own spelling of it; and as for an override,
  `never_groups` do not apply: the entry names the account outright, so
  an administrator listed in LDAP is acted as (and the config refuses
  `never_groups` beside it, where it would do nothing). The bridge's
  own GitHub login maps to nobody, whatever any entry says.
- Fail closed: an entry that is not valid (a value missing or given twice,
  a login GitHub would not allow, which slapd does not check, an id that
  is not a positive number) is left out; every entry in a clash (one id,
  login or uid in several entries, whatever slapd's unique overlay says)
  is left out with all the others in it; and while the directory cannot
  be read (a failed read, a referral or size limit, which leave the
  answer partial, a read with no account the bridge can use, as an ACL
  hiding them from anonymous binds gives, or no read for two intervals),
  nothing runs: every reconcile waits and is tried again
  (`Dispatcher.Ready`), since everyone would look unmapped, and some of
  what the bridge does for an unmapped person is for good (a comment
  posted as the bot, a PR imported as the bridge's). That includes the
  time from startup to the first read. A lookup that cannot answer once
  a reconcile is under way (the directory failing then, or Gerrit not
  saying whether the account it names is active) is unknown, not
  nobody (`IdentityUnknown`): its caller stops before acting on it, and
  the work waits as above; a `/submit` stays unanswered and unhandled,
  and a link page says to try later. Pins cannot make a lookup unknown:
  the directory decides, and a pin that cannot be written is logged.
  Each is logged. Every value of every entry counts toward a
  clash, valid entry or not, so a half-written second entry for someone
  leaves the first out too. Removing someone from LDAP stops them being
  acted as within one interval (at most an hour; every read replaces
  the last whole).
- Pins (§7.1) follow the directory, which wins: a Gerrit user is pinned
  to the GitHub account it gives them, replacing an older pin (an
  administrator moved them to a new account), and another Gerrit user's
  pin to that account is removed; each change is logged and committed.

**v1: the bot does everything** (except for people who link their GitHub
account, §7.2).
- On GitHub, a GitHub App posts all mirrored content, with an attribution
  header: **Jane Doe** (via Gerrit).
- On Gerrit, a service account posts with an attribution line, or as the
  real user via `X-Gerrit-RunAs` / `on_behalf_of`. Run-As needs no per-user
  secrets, so Gerrit votes from GitHub users can be real votes from day one.
- The identity map (Gerrit account ↔ GitHub login) comes from the
  account's `github:` or `external:` external IDs, which the github plugin
  writes at login, plus overrides in `refs/bridge/config`.

**Later: post to GitHub as the real user, using the github plugin's tokens.**
The plugin (`plugins/github`, master) does persist each user's OAuth token:

- `OAuthWebFilter` encrypts it (AES/ECB with the key file named by
  `github-key.<id>.passwordDevice`) and writes it as an external ID:
  `external:github_oauth:<keyId>:<ciphertext>`, in
  All-Users `refs/meta/external-ids`.
- `IdentifiedUserGitHubLoginProvider` reads it back. No refresh token is
  stored and the tokens don't expire (a classic OAuth App).

So the bridge *can* get a user's token. That needs two things: read access to
external IDs (`GET /accounts/{id}/external.ids` with Access Database, or a
fetch of `refs/meta/external-ids`), and a copy of the plugin's key file.

Caveats:
- The tokens only carry the scopes listed in `github.scopes`. Posting
  reviews needs `repo` or `public_repo`.
- The token is re-issued and re-encrypted at every login.
- The Apache-licensed plugin is deprecated. GerritForge continues it under
  BSL, and storage may differ there.
- The bridge would need the key file from the Gerrit host.

This lives behind an `identity.TokenSource` interface. When there is no
token, the bridge falls back to the bot.

**Posting as the user: built (2026-10-25) as §7.2,** with the bridge's
own link page rather than the github plugin's tokens, which on AOS only
carry `USER_EMAIL` and would need the plugin's key file and Access
Database. Moving to the plugin's tokens later is a second token source:
point the plugin at the same GitHub App, and links made at
`/github/link` keep working.

**Tabled (2026-10-22): a personal mode, reviewing someone else's GitHub
repository in one's own Gerrit.** One person bridges a repository they
don't own (at work, say) to a Gerrit only they use, with their own GitHub
token, so the bridge's posts are theirs. What stands in the way:

1. **The token owner's own GitHub posts (the one to get right first).**
   Everything recognizes the bridge's posts by author: `mine` and
   `byBridge` compare the login with `BridgeLogin`, the bridge's own login
   never maps to a Gerrit account, and an edit to the bridge's copy of a
   Gerrit comment is undone. With the person's token, all of that turns
   on them: what they write on GitHub is taken for the bridge's own and
   never reaches Gerrit, and editing it may be "repaired". Staying out of
   GitHub would be a rule to remember, so make it structural instead:
   - **The bridge's posts are the ones it recorded.** The comment map
     (`comments.json`) already holds every GitHub comment the bridge
     posted, with `Origin: gerrit`; add the hash of the GitHub body as
     written (today's `BodyHash` is the source text's). In this mode, a
     comment by the token's login is the bridge's only if it is in the
     map as Gerrit-born, and it is the bridge's untouched copy only while
     its body has that hash. Notices and other posts outside the map need
     recording the same way.
     The `<!-- bridge:... -->` marker stays a hint for recovery (a lost
     `refs/bridge`), never proof on its own.
   - **Anything else by that login is the person's.** Mirror it to Gerrit
     as their account (Run-As, as for anyone mapped), and map the login to
     that account instead of to nobody.
   - **Undo only edits to the bridge's own copies,** found by the body
     hash rather than by who edited (GitHub's edit history names the same
     login for both). Their own comments are left as they wrote them.
   - **Echoes stay prevented** by the existing `github-bridge:mirror` tag
     on what reaches Gerrit from GitHub.
   - **Forgery is not a risk:** only the person can post as themselves,
     and the worst a stray marker can do is keep their own comment out of
     Gerrit until the map says otherwise.
2. **GitHub owns the default branch.** Built as `branch_owner: github`
   (§3.1).
3. **Attribution headers.** Posts name their Gerrit author at the top;
   when that author is the token owner, drop the header, since the post is
   theirs.
4. **Repository access.** Exports push `gerrit/<Change-Id>` branches and
   open PRs, so the token needs push access. Webhooks need repository
   admin; without them the bridge relies on `resync_interval` polling.

   *Note:* a work repository may have ~1000 open PRs, too many to mirror
   or to poll one by one. Neither is needed:
   - **Mirror only the person's PRs:** those they wrote or are asked to
     review, and perhaps ones opted in with a label. The search
     `is:pr is:open involves:@me` (or `review-requested:@me`) lists them,
     tens rather than a thousand. Today the importer lists every open PR,
     so this is a new filter.
   - **Poll notifications instead of webhooks.** `GET /notifications`
     needs only the person's own token, already covers the threads they
     are involved in (review requests, mentions, comments and pushes on
     their PRs), takes `If-Modified-Since` (a `304` does not count against
     the rate limit) and says how often to ask (`X-Poll-Interval`, usually
     60 s). Re-sync the PRs it names, and run the `involves:@me` search now
     and then for anything it missed (a PR one starts reviewing unasked).
   - **About a minute of latency** instead of seconds, which is fine for
     one person. This is no time-window reuse: polling only decides when
     to look, and each sync still reads fresh.
5. **Policy.** It copies the repository to a Gerrit the person runs and
   automates with a personal token. Check that the employer allows both,
   and host the Gerrit where they approve.

**Watch out:** the github plugin's *pull request import* creates Gerrit
changes from GitHub PRs. That overlaps with §5.2 and would create duplicate
changes, so it must stay off for the bridged repo.

### 7.1 Trust and abuse (reviewed 2026-10-11)

Gerrit stays the gate: everything the bridge does as a user goes through
Run-As or suexec with that user's own permissions, so submit requirements,
label permissions and Verified-from-a-non-uploader still apply. What the
bridge must not do is let someone on GitHub borrow a trusted person's
identity, or make a reviewer's vote count for code they did not see. The
defenses, by threat:

- **Votes on unseen code.** A GitHub review votes only if it was made on
  the commit of Gerrit's current patch set. A review of a commit Gerrit
  does not have (a push not imported yet, or one that cannot be imported)
  is mirrored as text, saying it was not counted; so is one made less
  than a minute after its commit became the PR's head, which GitHub's
  API and `gh pr review` name by default whatever the reviewer read
  (sixth audit): its text goes where a comment's would (below), so a
  `retest` in it does not start CI on that commit either. "Became the
  head" is from the PR's heads (`heads.json`): every commit the bridge
  has seen the branch at, or put it at, from when, a branch that went
  back to an older patch set's commit included. A revision is recorded
  once, when it first reached GitHub, so it cannot say the head came
  back to it just now (seventh audit).
- **Comments on no commit.** An issue comment, or a review (comment) of a
  commit Gerrit never had, goes on the patch set whose commit was the
  PR's head from a minute before it was written until the bridge reads
  the PR, after listing its comments; not on whatever is current when
  the bridge gets to it: otherwise a trusted reviewer's `retest`,
  followed at once by someone's new patch set, started CI on code nobody
  had seen (third audit, confirmed live). A head is only seen once it is
  there, so one seen after the comment may have been there when it was
  written: then, as when the branch went back to an older patch set's
  commit or on to one never imported (seventh audit), and when it had
  none for a minute, the comment is posted by the bridge, on the current
  patch set. `/submit` is refused alike.
- **Edited comments.** Anyone with write access can edit anyone's GitHub
  comment. GraphQL's `lastEditedAt` and `editor` say whether and by whom
  (`updated_at` does not: GitHub moves it without an edit). A comment last
  edited by someone other than its author is posted by the bridge account
  when first mirrored (so a `retest` edited into a maintainer's comment
  does not start CI), and `/submit` does not run from it; later edits are
  always mirrored by the bridge account. The same goes for review bodies,
  and such a review never votes. GraphQL may say so only a little after
  REST shows the edit, so a `/submit`, or a comment with a `retest` line
  posted as its author, waits until it has been unchanged (REST
  `updated_at`, or its creation) for 30 seconds (sixth audit); its sync
  comes back for it then. A review body has no `updated_at`: one is
  timed from when the bridge first saw it as it is. A `retest` line is
  matched in any case and with spaces around it, which Gerrit's own
  matching may not take but the bridge trims (seventh audit).
  Other comments, edits and PR descriptions get no such wait: one edited
  by someone else within moments of being posted could, if GraphQL had
  not yet caught up, be mirrored as its author. **Accepted** (ninth
  audit): a live probe saw no lag, and such a comment can neither run CI
  nor submit. A PR description wrongly credited to a trusted user does
  make a message-only patch set as them, which CI builds (61d1b95), but
  of code that already counted as trusted: its tree and parents cannot
  change (tenth audit).
- **Edits to the bridge's own GitHub comments.** A Gerrit comment's GitHub
  copy can be edited by anyone with write access, which would put words in
  a Gerrit reviewer's mouth or change its `bridge:gerrit/…` marker. Gerrit
  comments only change in Gerrit, so when a copy was last edited by anyone
  but the bridge, the bridge rewrites it (saying so), and its marker is not
  trusted meanwhile.
- **Who uploaded.** CI trusts the uploader, so nobody is made the
  uploader of code they did not write or vouch for, however casually they
  clicked a GitHub button on someone else's PR (audit 2026-10-18). The
  first upload is the PR author's, if GitHub says they pushed its head,
  and every push to its branch before it since the branch was made or
  was at code the target branch already has (anyone may open a PR from
  someone else's branch, and a branch may move before the bridge sees
  the PR; third audit; or someone else may have pushed to it first:
  seventh audit), and nobody else has edited its title or description,
  which are the first patch set's message (tenth audit); for its first ten
  minutes a PR whose pusher GitHub does not name yet waits, since a
  fork's push sends no webhook and the activity log can lag. A later push builds on the patch set
  GitHub last had (not a newer one only Gerrit has, such as someone
  else's that never reached the PR), and is uploaded as its pusher
  only if that patch set's code is their own, as gerrit-buildkite walks
  it (every patch set that chose its parent or made its diff uploaded by
  them, none on their behalf, a merge's other parents chosen by them
  too, and its REWORK their own commit, author = committer = them: not
  their message edit, rebase, web edit or cherry-pick of someone else's,
  nor someone else's commit they pushed as it is; sixth and seventh
  audits; matched by account id, not username), and only if they pushed everything
  since GitHub had that patch set: following each push back to the one
  it built on, every push from that commit to the head is theirs, by
  GitHub id. A commit someone else pushed in between, which the bridge
  did not get to or could not import ("Restack needed"), would otherwise
  ride on their next push or Update branch as their code (seventh
  audit). A push that moves the code onto a new parent too is theirs only
  on a parent a pure rebase of it could be on (below): not their Update
  branch onto someone else's newer patch set of the change below
  (seventh audit). A force push that replaces what its branch had counts
  only for what the head keeps of it; a commit in the head that someone
  else pushed to the branch is theirs, though a reset hid their push from
  the walk. Uploaded as anyone, a push may bring in no commits from beside
  its own first-parent line but the target branch's and the version of
  the layer below it is put on (an Update branch whose layer below moved
  before the import merged a stranger's push in), and the squash's parent
  must hold every parent of the patch set it builds on, or be a newer
  patch set of that parent's change: else an abandoned or retargeted
  change below, or a merge's other parent, is folded into its diff
  (eighth audit). Someone else's commits that never went to this branch
  (a co-worker's, fetched from their own and built on) are the pusher's:
  pushing them is vouching for them (the owner's call, 2026-10-20).
  Who pushed is only as GitHub
  says: the activity log of the PR's branch (`GET /repos/{repo}/activity`,
  the fork's for a fork PR), which outlives the bridge's restarts and
  covers webhooks it missed; or, for a push the log does not list yet, the
  webhook (`synchronize` or `push` senders; the latest push of a commit
  wins, as in the activity log; reopening is not pushing). A pure rebase of the current patch set
  (GitHub's Rebase or Update branch: `git merge-tree` of it onto the new
  parent gives the pushed tree, without conflicts) is uploaded on behalf
  of its uploader, as Gerrit's own rebase is, but only onto a parent on
  the target branch no older than the branch commit it was on, or onto
  the current patch set of a change whose code is that uploader's own
  (as above): the parent's code is built too (second and third audits),
  and an older base or patch set below is a combination nobody vouched
  for (sixth audit). A head that is one of the change's own patch sets (the
  bridge's export of an older one, say) is nobody's push: it is recorded
  and never uploaded again (third audit, seen live: a quick second patch
  set was reverted by the bridge's re-upload of the first). Anything else, and anything no webhook
  explains, is uploaded by the bridge, which CI does not trust;
  a trusted reviewer starts CI. The log is only searched back a few
  hundred entries per branch. The commit's committer email is never
  used, since anyone can write any email.
- **Patch sets someone else uploads in Gerrit.** Gerrit lets anyone with
  Add Patch Set (Registered Users, by default) upload a patch set to any
  change, or edit its commit message. A GitHub-born PR's branch is its
  author's, in their fork or the repository, where on GitHub only they
  and maintainers may push. So a Gerrit patch set reaches it only if its
  uploader, and whoever uploaded it on their behalf, is the change's
  owner, the bridge or in CI's trusted group: anyone else's stays in
  Gerrit, with a notice there once per patch set, and the PR keeps its
  code, base, title and description (third audit, confirmed live: it
  had pushed a Gerrit user's code into a fork). The PR's head is then an
  older patch set's: its vote, CI and submittability statuses turn
  pending, "Out of date: Gerrit's patch set N is not on GitHub", and
  gerrit/sync names both patch sets, so the PR never shows votes Gerrit
  has moved past.
- **PR edits.** A title or description edit makes a new patch set in
  Gerrit, so it is made only as the current patch set's uploader, the
  change's owner or a member of CI's trusted group; anyone else is told
  to edit in Gerrit. The new patch set changes only the message, and CI
  and the bridge judge its code by whoever wrote it, past such patch
  sets, so a trusted editor does not vouch for someone else's code; but
  anyone else's patch set would be neither built nor pushed to the
  author's branch. Draft toggles and close/reopen run as
  whoever did them. Someone without a Gerrit account (or an edit GitHub
  does not attribute) changes nothing, except on their own PR's
  bridge-owned change, which the bridge edits for them.
- **Accounts the bridge never acts as by matching usernames.** Its own,
  and members of `identity.never_groups` (default Service Users and
  Administrators), which the bridge must be able to see (it refuses to
  start otherwise, and any error looking one up excludes the user: Gerrit
  answers 404 for a group the caller may not see, e.g. Administrators
  unless it is visible to all, audit 2026-10-19), with every group they
  include (Gerrit's member list leaves out the members of included groups
  the caller may not see, and of external groups such as LDAP's or the
  github plugin's teams, which it cannot list: the bridge refuses to
  start with those too; third audit), whatever GitHub login matches
  them; an administrator's login must be listed in
  `identity.github_to_gerrit`. The bridge's own GitHub login never maps to
  anyone. A login matching several accounts (by case) matches none.
- **Names Gerrit reads as other accounts.** Wherever Gerrit takes an
  account (`X-Gerrit-RunAs`, `suexec --as`, `accounts/…`), it tries
  `self`/`me` and numeric account ids before usernames, so a user named
  `1000000` stands for account 1000000. Such usernames are never matched or
  acted as (audit 2026-10-18); the REST client and suexec refuse them too.
  Nor is an inactive account, which Gerrit may resolve by other means
  (full names, say): username matches and `identity.github_to_gerrit`
  overrides must name an active account, and a patch set's inactive
  uploader is never uploaded on behalf of (third audit).
- **Logins that change hands.** GitHub frees a login when its owner
  renames, and anyone may take it. Each Gerrit account is pinned to the
  numeric GitHub id it was first matched to (`refs/bridge/identities`,
  `identities.json`, a commit per pin); the bridge looks up who holds a
  login now (`GET /users/{login}`, cached 2 minutes) and acts as the Gerrit
  account only if the ids match. Whoever did something is taken with the
  id GitHub says it with (REST's user and actor, a webhook's sender,
  GraphQL's `databaseId` for editors, resolvers and timeline actors), and
  that id must be the one checked against the pin, looked up afresh
  otherwise: within the cache's two minutes, whoever took a renamed
  user's login would act as them (sixth audit; pushes, PR edits, closes,
  draft toggles and resolutions still went by login alone until the
  seventh). Where no id is said, the login is looked up afresh, never
  from the cache. Before the first pin of a username
  match, the GitHub account must be older than the Gerrit account
  (`created_at` against `registered_on`): a newer one cannot be the account
  Gerrit's was registered with, so it is someone who took the login of an
  account the bridge had not seen yet (`admin`, an LDAP account, someone
  who renamed). A renamed owner keeps their account
  through an `identity.github_to_gerrit` override, since their id is
  unchanged. Where Gerrit's accounts are LDAP's, `identity.ldap` (§7)
  closes this gap: the directory names each account's GitHub id, so the
  pin is the directory's from the start, not first sight's, and the
  directory wins over a pin that disagrees. (Gerrit's github plugin matches logins at sign-in, so the
  same takeover may work there; the pin only protects the bridge.)
- **Branches Gerrit owns.** The importer refuses a PR whose head is the
  default branch or any branch Gerrit has, and the applier refuses to push
  to the target, the default or any branch Gerrit has. Fork heads are keyed
  `owner/repo:branch` and cannot collide with the repository's branches.
- **What gets uploaded.** A GitHub-born PR's squash must sit on a commit
  already on Gerrit's branch (an unrelated history would bring all its
  ancestors along as changes), and PRs of more than 1000 commits are
  refused, as are PRs bringing a file over 25 MB or over 100 MB in all
  (Gerrit keeps every patch set's objects for good; set its
  `receive.maxObjectSizeLimit` too). Everything fetched from GitHub is
  checked by git as it arrives (`fetch.fsckObjects`), so malformed trees
  and `.gitmodules` tricks never reach the mirror or Gerrit; a PR that
  fails is refused on its own (the others still import), and a head
  refused for its objects or size is not fetched again; nor is one that
  took more than two minutes to fetch, since git has no fetch-side size
  limit and the limits apply once a head is in (keyed by PR as
  well, since anyone can open a PR listing someone else's head and then
  move it). An import that fails or waits does not hold back exporting
  the branch's Gerrit changes (third audit). A stack's upper
  layer is sized without its lower layers. Closed PRs'
  heads are pruned from the mirror, and fetched branches
  (`refs/remotes/github/heads/…`) and fork PR heads
  (`refs/remotes/github/pull/N`) cannot collide. A Change-Id that belongs to another change is refused (§5.2),
  unless that change is this PR's own upload whose link was never saved
  (a crash, a refused state push): nobody linked to it, its first patch
  set carries this PR's `GitHub-PR:` footer, and the bridge or the PR's
  author uploaded it. Then it is linked, and the upload recorded; until
  then the export leaves alone a change with no PR whose message has a
  `GitHub-PR:` footer for this repository, instead of taking it for a
  Gerrit-born change and opening a second PR (seen on the test site).
  The bridge reads a PR commit's Change-Id only in its canonical form (one
  `Change-Id: I<40 hex>` footer in the last paragraph) and refuses commits
  with any other line that might name a change (other spellings or
  spacing, more Change-Id lines, a `Link: …/id/I…` footer, which Gerrit
  also reads). And it never uploads a PR's own commit: the upload always
  carries the bridge's message with exactly one Change-Id, so Gerrit
  files it under the change the bridge checked (second audit,
  2026-10-19). A PR whose commits name no Change-Id gets one derived
  with a key (from the webhook secret), so nobody can work it out from
  the PR and upload a change with it first to keep the PR out (third
  audit). Since anyone can see those Change-Ids, a guessable secret could
  be found from them offline: it must be at least 32 characters
  (`openssl rand -hex 32`; ninth audit).
- **Bridge markers.** `<!-- bridge:… -->` markers mark state (handled
  commands, comment mappings) only in comments by the bridge's own GitHub
  login that nobody else has edited, and only at the end, where the
  bridge writes them. Handled commands are also kept in state, so an
  edited reply neither runs its command again nor keeps another from
  running (third audit). Text it copies
  from the other side (Gerrit comments, messages, commit messages, Gerrit's
  error text, quoted code) has its markers broken first (§8), so a Gerrit
  reply cannot mark someone's `/submit` handled or a commit message cut its
  PR description short; the PR description is split at the *last* links
  marker. A marker edited into someone else's GitHub comment does not keep
  it out of Gerrit.
- **Repository configuration from Gerrit.** A change that has files
  under `.github/`, `CODEOWNERS` or `docs/CODEOWNERS` that the target
  branch's tip does not have as they are (so an old base that would bring
  back what the branch has changed counts too), or one with any commit
  not on the branch that changes them (a change below it, even one
  changed back above), is not mirrored: no branch or PR for it, nothing
  more pushed to its PR if it has one, and one notice per patch set in
  Gerrit. The push itself, and the swap before `/submit`, also refuse
  to put such files at a branch's tip (forks excepted: their workflows
  run with their own secrets), whatever the plan says; a change whose
  push is refused is withheld, the rest of the branch pushed. The push
  checks only the files at its tips, which is what GitHub uses: the
  history it brings is Gerrit's, which the first rule checks, or
  GitHub's own (a PR's commits below a change on top of it, the
  bridge's merge for a rebase onto a branch whose workflows changed
  since), which used to make it refuse the branch's whole push, every
  time (fourth audit). GitHub runs workflows from any branch
  pushed to the repository, with its secrets (second audit, confirmed
  live), and reads code owners from a PR's base, which for a stacked PR
  is a branch the bridge pushed (third audit, confirmed live: a Gerrit
  user's CODEOWNERS requested reviews). A change that cannot be checked
  (no merge base, say) is withheld too, and a notice Gerrit will not
  take is dropped: neither stops the branch (third audit).
- **CI status.** Comes from Buildkite's API (§6.5), so no comment can fake
  it. Without Buildkite, only messages by `ci.account` (and never ones
  mirrored from GitHub) drive `gerrit/Verified`'s link and text; with
  `ci.account` unset, no message does.
- **The public `/checks` endpoint** reads changes as the bridge, since
  AOS lets no anonymous user read them (to cut crawler egress, not to
  keep changes private: the bridge publishes them as PRs anyway), and answers only for the
  project's changes that are not private: those the bridge publishes as
  GitHub PRs anyway (the bridge could be made a private change's
  reviewer). Answers are cached briefly,
  failures are not (and a client hanging up does not cause one), at most 4
  are computed at once, and anonymous requests cause at most 300 Gerrit
  reads and 60 Buildkite calls a minute, so they cannot exhaust the rate limit the bridge needs
  for `gerrit/Verified`; one client (by the address a trusted proxy
  names) gets at most 30 uncached answers a minute, so it alone cannot
  spend those for everyone (third audit). Its plugin's Rerun posts as the user, so it
  grants nothing.
- **Webhooks.** HMAC-checked; at most 32 read at once and 4 from any one
  address, each body within 10 seconds, so a few slow senders cannot
  refuse GitHub's deliveries; `github.webhook_allowed_networks` limits
  them to GitHub's hook ranges, and should be set on the internet (§9.1):
  bodies are read, up to 25 MB, before their signature can be checked. Behind a reverse proxy, list it in
  `github.webhook_trusted_proxies`: its `X-Forwarded-For` then names the
  sender (the nearest hop that is not a trusted proxy), so the allowlist
  and the per-address limits see who sent a delivery, not the proxy; and
  have the proxy buffer request bodies. Anything refused heals at the next resync
  (`resync_interval`, default 30m). Payloads are only hints: actors and
  content are re-read from the API.
- **The server.** Listens on `127.0.0.1:8080` by default, plain HTTP: a
  TLS proxy in front should expose only `/webhook`, `/checks/` and, with
  linked accounts (§7.2), `/github/link` and `/github/link/callback`.
  `/healthz` (rate budget, queue depth) is for probes and monitoring
  inside the deployment, not for the proxy to expose. The bridge's HTTP
  clients never follow redirects (credentials go only where it sent
  them; nor does git, in the mirror), the GitHub token goes only to
  GitHub's API host (even for a Link header's URL), `ci.buildkite.api_url`
  must be https too, the peer key's paths are quoted for the shell that
  runs `GIT_SSH_COMMAND`, which also ignores the system's known hosts,
  and it warns at startup about secret files others can read,
  Buildkite's token included. `gerrit.url` must be https unless it is a loopback
  address, since every request carries the bridge's password. Responses
  from Gerrit and GitHub are read only up to a bound.
- **PRs GitHub will not take.** A description is cut to fit GitHub's
  65,536-character limit (saying the rest is in Gerrit), chain titles in
  the links block are bounded and have Markdown and HTML escaped, and an
  action GitHub still refuses for one change's PR (a 4xx other than auth
  and rate limits) leaves that change out of the rest of the reconcile
  instead of stopping the branch: anyone registered on Gerrit could
  otherwise stop every PR's updates with one long commit message (third
  audit, confirmed live).
- **Edits over and over.** A PR's edits, draft toggles, closes and
  reopens are mirrored to Gerrit at most once per reconcile; newer ones
  wait for the next, and the plan leaves that PR's text, draft and open
  state alone meanwhile, so someone editing their PR every few seconds
  cannot keep the branch from converging (third audit).
- **Spam from Gerrit.** Anyone can register on Gerrit, and every change
  and comment there costs the bridge's GitHub token writes (a new PR
  about 15), which GitHub stalls past about 80 a minute. So a change
  owner outside CI's trusted group gets at most 20 new PRs an hour (the
  rest wait, `Snapshot.Deferred`), and an author outside it at most 120
  comments and messages mirrored an hour (the rest wait for a later
  sync). Set `receive.maxBatchChanges` too (third audit). Outside the
  group, an account's votes and uploads change at most 120 statuses an
  hour (charged to the newest vote on the status's label, or the upload
  if newer; CI's are free), its commit messages at most 60 PR titles
  and descriptions, and each PR's relation chain is rewritten at most
  12 times an hour, since anyone's upload in a chain rewrites it; the
  rest wait for a later sync or resync (fourth audit). `/submit` is
  answered at most 20 times an hour per commenter.
- **API budget.** One key (a PR, a change's comments, a branch) runs at
  most every 10 seconds however many events arrive for it, during or
  after a run, from either side (anyone can sign up on both); only a
  merge's `merged/N` key is not held back, since it races replication, and events on PRs
  opened before `import_created_after` cost one lookup, not a reconcile.
- **Submit swaps.** Before `/submit`, a PR's head is swapped for Gerrit's
  commit only if it is the bridge's record of the patch set being
  submitted; a push not imported yet is never overwritten.
- **Comments GitHub will not take.** Gerrit comments and messages are
  cut to fit GitHub's 65,536 characters (defusing makes them longer),
  quoted lines are bounded, and one GitHub refuses anyway is recorded as
  refused and not retried, so a Gerrit user cannot stop a change's sync
  either (third audit).
- **Comments Gerrit will not take.** A GitHub comment over 12 KiB is
  shortened, with a link to the rest (Gerrit's limit is 16 KiB). One Gerrit
  still refuses (a change's comment-count or total-size limit) is recorded
  as refused and not retried, so a stranger's comment cannot stop a
  change's sync, `/submit` and votes (second audit). A review whose text
  Gerrit refuses still casts its vote alone, and is not dismissed on
  GitHub for lacking one; on a closed change, where Gerrit takes no
  votes, its text still goes in; a GitHub edit Gerrit refuses is dropped
  too (third audit).
- **Public text.** Import errors keep their details in the log, not in the
  public status, and so do `/submit` errors that are not Gerrit's own
  refusals. Mirrored Gerrit comments, messages and `gerrit/<Label>`
  statuses show the username beside the (free-form) full name, with
  Markdown in names escaped.
- **Stalls.** A run has a 30-minute deadline, after which it fails and
  is retried; uploads' ssh drops a connection silent for a minute, and
  git gives up a transfer slower than 1 KB/s for a minute, so a stalled
  connection never holds a worker for good (tenth audit).
- **Ids and refs from GitHub.** A PR whose head is not a full commit id,
  or whose branch name git could read as an option, a range or a second
  ref, is not imported, and a push whose ids are not full commit ids is
  not followed (so it is the bridge's): GitHub never sends either, but
  nothing else would stop one reaching git (tenth audit).
- **Mentions.** Gerrit text posted on GitHub under the bridge's name, and
  GitHub text the bridge posts in Gerrit as itself, has its `@mentions`
  broken (§8), so nobody can make the bridge notify people or teams.
- **Attachments.** Files uploaded to GitHub with a comment or a PR
  description (images, videos, logs; any `user-attachments`,
  `user-images`, `<owner>/<repo>/assets|files` or asset-storage URL, in
  Markdown, HTML or bare) are neither copied to Gerrit nor linked from
  it. In comments each becomes a link to the comment on GitHub; in a
  commit message, which is history for good, a note with no link, its
  name plain text. The PR keeps its own description while that differs
  from the commit message only by those notes, so its screenshots stay
  on GitHub, and texts are compared cleaned on both sides, so neither
  reads as an edit (tenth audit).
- `/submit` first asks Gerrit whether the user may submit, and only then
  reshapes PRs (§6.7). It submits the patch set its author saw: one
  uploaded after the comment, or a comment more than a day old (the
  bridge was down, say), or one not on GitHub yet (uploaded in Gerrit
  moments before), is refused with a request to post it again, and
  the revision checked is the one submitted (Gerrit refuses if it is no
  longer current).

Known gaps:

- **First sight is trusted, if the GitHub account is old enough.** A
  login that changed hands to an account older than the Gerrit account
  would still pin. To pin an account up front, write its entry in
  `refs/bridge/identities` by hand, or give it an override: the Gerrit
  account an override names is pinned to the override's GitHub account
  before anyone matching its username can be (fifth audit: whoever
  registered the username on GitHub first took it).
- **Spam from forks.** Every fork PR becomes a Gerrit change, uploaded by
  the bridge if its author has no account, and every event on it costs
  GitHub API calls. Each PR is rate-limited, but not each author: someone
  opening and commenting on many PRs can still use up the bridge's GitHub
  budget (5000 calls an hour for a token) and stall it until the hour
  resets. Block them on GitHub; a GitHub App would have a larger budget.
- **Visibility.** The bridge mirrors whatever its account can see on the
  target branches except private changes; it must not be able to read
  restricted branches or changes.
- **References to other repositories.** Text copied to GitHub can name
  other repositories' issues (`owner/repo#12`, or their URLs), which then
  show the bot's PR or comment in their timelines. GitHub links URLs
  either way, so this is not defused; the budgets above bound how much
  one account can do (third audit). Mentions in PR titles are not
  defused either: GitHub does not render them as mentions, and the
  third audit saw no notification from one (not confirmed either way).
- **Gerrit-side tags.** A Gerrit user can tag their own message
  `github-bridge:mirror` and so keep it from being mirrored to GitHub;
  likewise a GitHub user who writes `<!-- bridge:` in their own comment
  keeps it (and any `/submit` in it) out of Gerrit. Nobody can do either
  to someone else's: a marker edited into another's comment does not
  count (fourth audit).
- **Sign-offs.** `Signed-off-by` lines in a PR description are kept as
  written; AOS's requirement only checks that the words appear.
- **A `retest` on GitHub names no patch set.** An issue comment goes on
  the patch set that had been the PR's head for a minute when it was
  written, and still is: a maintainer who had the PR open since before
  the author last pushed, and commented over a minute after that push,
  starts CI on it (sixth audit). GitHub shows new commits on the open page as they come; a
  `retest` in a review, or in Gerrit, names its patch set.
- **A stranger can make a trusted user's later patch sets need a
  retest.** Whoever chose a patch set's parents is the lowest patch set
  below with the same parents; a stranger who uploads a patch set on the
  parent a trusted user later moves to (say main's next tip) becomes
  that chooser, so the trusted user's patch sets there are not their
  own code to CI and to the bridge (it uploads their pushes as itself,
  and does not export to the author's branch). Only trust is denied;
  a rework onto another parent ends it (seventh audit).
- **Dismissals are read from every page of a PR's issue events**, which
  its author can add to (renames, draft toggles); GraphQL's
  `timelineItems` filtered by type would cost less (sixth audit).

### 7.2 Posting as linked users (built 2026-10-25)

Someone who links their GitHub account has their Gerrit comments,
replies, change messages, Code-Review votes and thread resolutions
posted on GitHub as themselves, without the attribution header or any
note of which patch set they were on (GitHub has no patch sets to speak
of; Gerrit is a click away). Everyone
else's are the bot's, as before. Discovery is this doc and the deploy
notes; nothing on GitHub advertises the link.

- **The App.** A GitHub App with Pull requests: read & write and Issues:
  read & write, nothing else, installed on the bridged repository. Its
  user tokens act as the user, limited to what both the App and the user
  may do, only where the App is installed; GitHub shows the user's avatar
  with the App's badge. Expiring tokens stay on: 8 hours, with a 6-month
  refresh token that GitHub voids on use.
- **Linking** (`internal/usertokens`). `GET /github/link` only says what
  linking does: GitHub skips its consent screen for anyone who authorized
  the App before, so following a link must not link by itself. Its button
  (`POST`, refused unless the browser says it came from the bridge's own
  page, by `Sec-Fetch-Site` or `Origin`, so a form on another site can't
  press it: tenth audit) starts GitHub's web flow with a random state, also set as an
  HttpOnly cookie on `/github/link`, and PKCE. The callback, once per
  state and within 10 minutes, needs the cookie to match, trades the code
  for a token, asks GitHub whom it acts as (`GET /user`), and keeps it for
  the Gerrit account the identity mapping (§7, pins included; the LDAP
  directory where there is one) gives that GitHub account then. Nothing is kept for someone without one. Whoever
  links, the token is their own, and only their own Gerrit account's words
  are posted with it: someone tricked into following another's link links
  their own account, and nobody can link anyone else's. A link being made
  is kept only by the browser: the state carries its start time, signed
  with a key the bridge makes at start-up, and the PKCE verifier is
  derived from it, so starting links (which anyone can) costs the bridge
  nothing; only states GitHub authorized are remembered, to use once
  (tenth audit: a table of 1,000 pending links could be kept full).
- **Keeping tokens.** One file, AES-256-GCM, keyed by a separate key file;
  written atomically, 0600. One GitHub account per Gerrit account, the one
  linked last. A token is renewed when it is within 5 minutes of expiry,
  one renewal at a time (a new link waits for one in flight, which would
  write the link it renewed back over it), and the new refresh token is saved before the
  token is used. A link is dropped when GitHub stops taking its refresh
  token or answers 401 to its token (the App was revoked), when the token
  acts as another account, or when its refresh token expires. A link is
  used only while the identity mapping still maps its GitHub account to
  its Gerrit account, so an account excluded, deactivated or re-pinned
  since stops posting as them; with `identity.ldap`, while the directory
  still gives that GitHub account that user (removed, or given to
  someone else, it stops within one refresh, and while the directory
  cannot be read, no link is used). People unlink by revoking the App in
  GitHub's settings.
- **Posting.** Each sync asks once per Gerrit author. Their content goes
  with their token. If GitHub refuses it (401, 403, 404: the App not
  installed, say), the bot posts it, with the header, and does the
  author's remaining posts for the rest of that sync. Not being able to
  renew a token is an error, and the sync waits rather than posting as
  the bot for good. Each copy records whose token posted it
  (`comments.json` `as`). A link to the bot's own login is ignored.
- **Recognizing its own posts.** A copy posted as a user is the bridge's
  by its record in the comment map, so it is never mirrored back to
  Gerrit as their GitHub comment. It also carries the hidden marker, which
  keeps it out of Gerrit even unmapped, as for any comment whose author
  wrote a marker. A sync that posted as a user and stopped before saving
  finds its copies again by marker, but only in that user's own comments,
  as they wrote them (not edited by anyone else), naming their own Gerrit
  comment or message. Anyone may write a marker in their own comment;
  this way it can only stand for their own words.
- **Edits.** A copy posted as its author is theirs to edit on GitHub.
  Anyone else's edit is put back, as for the bot's copies, in the
  author's style (no header). That includes copies of change messages
  and the text of a vote's review (tenth audit: only inline comments'
  copies were put back); if GitHub won't let the bot, it is logged.
- **Votes as reviews.** A linked user's change message with Code-Review
  +2 becomes their GitHub approval, and a negative vote their change
  request. It goes on the GitHub commit of the patch set it was given on,
  with the message's words, if any, as the body. If that patch set never
  reached GitHub (Gerrit is ahead of a fork's branch, or it is a
  stranger's), there is no review: on another commit it would be their
  approval of code they never saw there (tenth audit). Its words go as a
  comment headed with the vote and "on patch set N, which is not on
  GitHub". Nor is there an approval while that commit is not the PR's
  head (sixteenth review), nor, where GitHub owns the branches, from
  the change's owner (seventeenth review): GitHub's required reviews are
  the gate there, and a PR opened as the bridge would hide that it is
  their approval of their own change. Who uploaded its patch sets since
  is ignored, as Gerrit's rule against self-approval reads it (the
  owner's call, 2026-11-21: bob may push a fix to alice's change and
  approve it). A
  reply posted on someone's behalf (real_author) is never their review.
  The other way too (eighteenth review): an approval made on GitHub by
  the change's owner casts no Gerrit vote and is dismissed.
  A +1, or a vote of
  another label, stays a PR comment if it has words, and the statuses show
  it either way. Excluded: votes the bridge cast itself (a GitHub approval
  mirrored into Gerrit, tagged `github-bridge:mirror`, which would echo),
  Gerrit's and CI's. When the vote changes in Gerrit, `dismissStale`
  dismisses the review that no longer agrees, as for any review.
  Such an approval stands only while their vote is +2: lowered (to +1,
  say), it is dismissed (tenth audit). Dismissing such a review, by anyone, withdraws nothing: its vote was
  given in Gerrit, not cast from GitHub (`mirroredVoteSince`). GitHub
  refusing the review (approving one's own PR) leaves the words a PR
  comment, as the user; a vote without words is recorded as refused, so
  it is not asked for again on every pass.
- **Resolutions** are made as the author of the thread's last Gerrit
  comment, which resolved it, and by the bot if GitHub won't let them
  (resolving takes write access, or authoring the PR or thread), or if
  that comment is the bridge's own copy of a GitHub comment (tenth
  audit: its author resolved nothing in Gerrit). A resolution is recorded as
  soon as it is made, even if a later one fails, so one the bridge made
  with someone's token never reads later as theirs on GitHub (tenth
  audit). Known gap: if a thread's record is lost outright
  (`refs/bridge` wiped), such a resolution would read as theirs.
- **Exposure.** `/github/link` and its callback join `/webhook` and
  `/checks/` as the bridge's public routes. The callback's code is
  single-use and bound to the PKCE verifier. The pages send `no-store`,
  `no-referrer` and a CSP that forbids scripts and framing.
- **Costs** (as tabled). A secret per linked user, encrypted at rest with
  a key kept apart from backups of the file. A post can go out under the
  wrong person's token only if the identity mapping is wrong, which would
  already be wrong for Run-As in the other direction.

## 8. Content conversion (`internal/markup`)

- Gerrit renders a subset of Markdown, and GitHub renders GFM, so most
  content passes through unchanged.
- **As built (2026-10-18, revised after the second audit): copied text is
  defused.** Whatever the bridge posts on one side with words from the
  other (`internal/reconcile/text.go`) has every `@` (literal, as an HTML
  character reference, full-width or small), and `<!-- bridge:` markers,
  broken with a zero-width joiner, which renders as nothing, code
  included: an approximation of what GitHub renders as code was fooled
  four ways. Suggestion blocks stay exact, inside a fence longer than any
  run of backticks in them, so nothing in them is ever outside code.
  Names in bold have Markdown and `&` escaped, and so do commit
  subjects in a PR's links block; quoted file lines and paths are code,
  in fences and spans they cannot close (third audit). The text itself
  stays Markdown: someone can still write a line that looks like a
  header, below the true one. The bridge's account
  must not notify whoever the author named, and must not carry markers it
  would read back as its own state. Where PR descriptions flow back into
  commit messages, the joiners are taken out again, so round trips are
  exact. Text posted in Gerrit as its own author (Run-As) is left alone;
  if Run-As is refused and the bridge posts it after all, it is defused
  and marked as posted by the bridge, never in the attribution form the
  bridge reads back as its own copy, and so are GitHub edits the bridge
  mirrors. A suggestion's fix is taken from the raw text, so Gerrit's
  "Apply fix" gets the author's exact code (third audit).
  Rewriting mentions to the mapped user on the other side is not done.
  Closing keywords (`Fixes #12`) are left alone: the commit lands on the
  default branch with them anyway.
- GitHub ```` ```suggestion ```` ⇄ Gerrit `fix_suggestions`
  (`replacements` on the same range). Gerrit's "Apply fix" and GitHub's
  "Commit suggestion" both create a new revision, which then flows through
  §5.
- Edits: a GitHub comment edit becomes a Gerrit reply "edited: …" (Gerrit
  published comments are immutable). The edit is detected by `body_hash`.
  GitHub deletion → nothing on the Gerrit side (log it). Reactions are
  ignored.
- Drafts and pending reviews are never mirrored. Only published content is.

## 9. Operations

- One static binary plus config. An HTTP listener receives GitHub webhooks
  (HMAC verified). For Gerrit, an SSH client runs `gerrit stream-events`,
  which the site's other tooling already uses. It reconnects with backoff.
  `stream-events` cannot replay events missed while it was disconnected,
  so every reconnect queues a full resync of open changes. Because
  reconciliation is level-triggered, that is enough. A resync's keys wait
  behind those events queue, but for one key in every four handed out,
  and an event for one of them moves it up: a resync of every open PR
  takes minutes, and in the rehearsal (seventh audit) each one held back
  the reviews, closes and comments that came after it as long.
- `/healthz`. (Planned, not built: `/metrics` for Prometheus, with queue
  depth, reconcile latency, API errors and GitHub's rate-limit budget;
  the status page shows most of that now.)
- A status page (`status_listen`, off by default; loopback addresses
  only, since it tells when the bridge is starved; it answers only GET
  and HEAD, but for its optional "Force resync" button (`status_resync`,
  off by default: a POST to /resync queues a full resync, refused when
  the browser says it came from another site), and only to a loopback Host, so a page that rebinds its own
  name to 127.0.0.1 can't read it from the operator's browser): what each worker is
  running and for how long, what waits in the order workers take it
  (resync keys marked), then what waits for its own run to finish or for
  the throttle (each saying which, and when), what is failing with its last error, and the last 100 runs
  with how long each waited and took. It refreshes every 5 s. Each
  running or recent run links a timeline: every Gerrit and GitHub
  request (method, path, query and status; never headers), git command
  (its arguments; credentials are in config and the environment), lock
  wait and phase (import, observe, apply, each PR imported, each comment
  sync pass), nested and drawn to scale, with totals of where the time
  went. Only those runs' traces are kept, at most 1000 spans each.
- What resyncs catch, to tell whether `resync_interval` can be longer:
  every run only a resync asked for (no event asked for that key too) is
  counted by why (`periodic`, `connected`, `dropped-output`, …) and kind
  of key (branch, comments), and counted as a catch if it changed
  something: a Gerrit or GitHub REST write that succeeded, a GraphQL
  mutation, a push to GitHub or an upload to Gerrit. The bridge's own
  state is not one; a run with nothing to do writes nothing (tested).
  The status page sums them up at the top (runs, catches, how long since
  the last), linking `/resyncs`, which shows the counts since start and
  the last 50 catches
  with what each wrote; each catch is also logged (`resync caught
  something`), so the log keeps them across restarts. A catch can be a
  race, an event that was about to arrive, rather than a lost one.
- Rate limits: GitHub ETag conditional requests (as built 2026-10-19:
  every GET is revalidated with `If-None-Match`, and GitHub's 304s, which
  do not count against the rate limit, are answered from an in-memory
  cache of up to 4096 responses); GraphQL for bulk reads; a token bucket
  for each installation. Measured on the test instance: a comment sync
  is ~6 REST GETs and ~6 GraphQL queries per PR, so a resync of a few
  hundred open PRs every 30 minutes would spend most of the hourly
  GraphQL budget; GraphQL has no conditional requests. So GraphQL answers
  that REST can vouch for are reused while every page of the REST lists
  behind them comes back 304, once asked twice alike (GraphQL can lag
  REST a little, and the first answer after an edit would otherwise
  stand; fourth audit): who edited comments (the issue and review
  comment lists; an edit changes the comment's body and `updated_at`) and
  review bodies (the review list). Checked live on 2026-10-19: editing an
  issue comment, a review comment or a review body changes its list's
  ETag (and the PR's); resolving or unresolving a thread changes no list
  and only sometimes the PR, so threads are always asked for, except on a
  PR with no review comments, which has none. A steady PR then costs one
  GraphQL query per sync if it has review comments, else none.
- With `-v`, every Gerrit and GitHub request and git command is logged
  with its duration, and reconciles that wait or take more than 3s are
  always logged.
- A dry-run mode (`--dry_run`, the default: pass `--dry_run=false` to
  act) that only logs the actions it would take, essential for bringing
  the bridge up against a real repo. (Planned, not built: `bridge resync
  <change>` and `bridge resync --all`; a restart resyncs everything.)
- Deployment checklists, for a GitHub-owned site with LDAP and for
  upgrading a Gerrit-owned one: docs/deploying.md.

### 9.1 Deploying on the internet (audit 2026-10-18)

What the site must have before the bridge faces strangers; the test
instance (`internal/testgerrit`) is set up this way. Its access rules are
AOS's own (`internal/testgerrit/aos/`, read from realtimeroboticsgroup.org
on 2026-10-19), plus exactly the bridge's additions
(`testgerrit.BridgeAllProjects`, `BridgeProject`), which an integration test
checks: Run As and Stream Events for the bridge's group; on the project,
`refs/bridge/*` (exclusive Read, Push, Create) and Forge Author on
`refs/heads/*` (the branches only, as AOS's own grant is) for it, and
Abandon and Toggle Work In Progress for Administrators.

- **The bridge's Gerrit account:** global Run As and Stream Events through
  its own group. Not in Administrators, Service Users (which vote
  Verified on AOS), the CI trusted group, or any group with label, Submit,
  View Private Changes or Access Database rights. On the bridged project:
  Read on its branches, Push and Create on `refs/for/refs/heads/*`, Add
  Patch Set, Forge Author on `refs/heads/*`, and `refs/bridge/*` with
  Read, Push and Create, all exclusive. Forge Author lets its imports be
  authored by the GitHub noreply address of whoever pushed all of them,
  never by an author a commit names (§5.2): that could put a Gerrit
  user's name on code the bridge uploaded for someone else. Whatever the bridge's
  account may do, a GitHub user without a Gerrit account effectively may
  too.
- **Add Patch Set and Forge Author** are Registered Users' by default:
  anyone signed in may upload a patch set to anyone's change, with any
  author. The bridge keeps such patch sets off GitHub-born PRs (§7.1),
  but a Gerrit-born change's PR shows them, and GitHub credits a forged
  author's commits to whoever owns that email on GitHub. AOS already
  limits Forge Author (to Forge Author and Sudo); Add Patch Set stays
  Registered Users', the owner's choice (2026-10-19: everyone has been
  good so far). Granting it to maintainers (and the bridge) only remains
  an option: owners may always add patch sets to their own changes.
- **GitHub Actions.** The bridge pushes every open change, from anyone
  registered on Gerrit, to a branch of the repository and opens a PR from
  it, so any workflow that runs on pushes to non-default branches or on
  pull requests runs their code with the repository's (and
  organisation's) secrets and a token that may write. Turn Actions off
  for the bridged repository in its (or the organisation's) settings,
  not by editing workflows: the bridge mirrors every Gerrit branch, and
  an old release branch, or an `unreviewed/*` one pushed without review,
  keeps whatever workflows it has, which run on its changes' bridge
  branches and PRs. If Actions must stay on, every workflow on every
  branch must keep secrets and write tokens to the default branch, and
  none may run on `pull_request_target` or `workflow_run` (those run the
  default branch's workflow, with secrets, for every bridge PR).
  CodeQL's default setup needs Actions and builds every PR. The bridge
  withholds changes whose `.github/` or CODEOWNERS (in any case) differ
  from their target branch's or the default branch's (§7.1; eighth
  audit), and its token
  should lack the `workflow` scope (a fine-grained token or App without
  Workflows), so GitHub refuses such a push even if the bridge tried
  (second audit).
- **Other CI and preview apps** (CircleCI, Netlify, Vercel, Read the
  Docs, Cloud Build, Azure Pipelines, ...) read their configuration from
  outside `.github/` (`.circleci/`, `netlify.toml`, ...), which the bridge
  does not withhold: turn them off for the bridged repository, or limit
  them to the default branch.
- **Bots and apps that take commands in comments or PR descriptions**
  (`/deploy`, `/ok-to-test`, `bors r+`, ...) from collaborators must
  ignore the bridge's account: it posts anyone's Gerrit comments and
  commit messages as itself, a collaborator. The bridge breaks a slash
  command starting a line, and every mention (§8), but cannot know every
  bot's syntax (eighth audit). The same goes for Buildkite's own GitHub integration:
  if the pipeline gerrit-buildkite triggers is connected to the bridged
  repository, turn off its builds on pushes and pull requests (or limit
  them to the default branch), or Buildkite builds every bridge branch
  and fork PR with the pipeline's secrets without asking gerrit-buildkite
  (sixth audit).
- **Gerrit's github plugin**: its pull-request import stays off for the
  bridged repository (§7), and its webhook (`/plugins/github-plugin/webhook`)
  has a secret (`github.webhookSecret`); without one it accepts unsigned
  deliveries (seen on the test site).
- **The bridge's files**: its mirror (which holds `refs/bridge/*`, the
  identity pins included, and every change's code, private ones too) is
  made 0700; keep its logs, which name changes and accounts, as private
  (third audit).
- **The peer key** (`gerrit.ssh.peer_key_file`) can run any SSH command as
  any account, administrators included: a credential for the whole site.
  Keep it only on the bridge's host, mode 600, and rotate it if in doubt.
  The bridge will not start if it, the SSH key or the user-token key is
  readable by others (tenth audit); other secrets readable by others are
  warned about.
- **Submit for a submitter group**, not Registered Users (AOS already
  does). Submit also lets one rebase anyone's change on behalf of its
  uploader: with it, anyone could put their code under a trusted
  uploader's name. CI (gerrit-buildkite) must also check a patch set's
  *real* uploader, which Gerrit records for such rebases, not only the
  one it names (second audit, confirmed live), by account, not username;
  and a commit-message edit's editor must neither make a stranger's code
  trusted nor make a trusted change untrusted (the bridge's mirrored PR
  edits are on the user's behalf): its trust is the patch set below's
  (third audit). Whoever chose a patch set's parent must be trusted too
  (the lowest patch set below with the same parents: a REWORK that edits
  the patch set below, Gerrit's web editor say, keeps a parent someone
  rebased it onto; for a merge, likewise whoever chose its other
  parents, which Gerrit's Rebase of it keeps: seventh audit), and the
  REWORK whose diff it is must be its uploader's own commit, author =
  committer = the uploader's preferred email (Gerrit keeps the author
  when someone edits, applies a fix to, cherry-picks or rebases with
  conflicts someone else's change: sixth audit; and takes someone else's
  commit as it is from whoever may forge committers, which on AOS is
  Verified Users on their unreviewed branches: seventh). Its parents
  must be trusted code as well: on the change's branch, a merged
  change's commit, or another change's patch set trusted the same way
  (anyone may add a patch set to the change below a trusted user's,
  which their Rebase then puts under it: seventh audit). So a trusted
  user's rework of a change on the parent a stranger first chose, their
  amend of a stranger's commit, a commit with another of their emails,
  or anything on a stranger's patch set needs a `retest`. It now needs
  `-gerrit_url` (https) and `-http_password_file`, an HTTP password for
  its account (on AOS, `realtimeroboticsbot`), and will not start
  without them: it reads patch sets over REST only. Over
  SSH it could not see a commit's committer, so a stranger's commit
  naming a trusted user as its author, pushed as it is by someone who
  may forge committers, was trusted (eighth audit). It also needs
  `-webhook_token_file` (a forged webhook reporting a build as passed
  would be Verified) and `-token_file`, files rather than the old
  `-token`/`-webhook_token`, which it refuses: any local user can read a
  command line (ninth audit). `-api_url` must be https; the API token
  goes to no other host. And `-listen` on an address only Buildkite
  reaches.
- **Administrators' `abandon` and `toggleWipState`** on the bridged
  project's `refs/heads/*` (Administrate Server is not applied through
  Run-As), not on All-Projects.
- **`receive.maxObjectSizeLimit`** (say 25m) and
  **`receive.maxBatchChanges`** (say 50) in gerrit.config: one push
  cannot then bring hundreds of changes to mirror.
- **Administrators' GitHub logins** in `identity.github_to_gerrit`: they
  are not matched by username (`identity.never_groups`). Run As and
  `suexec --as` can act as administrators and Service Users (checked on
  3.14, eighth audit): `identity.never_groups` is what keeps the bridge
  from doing so for whoever matches them on GitHub, so every group with
  more than a contributor's rights belongs in it.
- **Groups the bridge must see**: AOS hides every group from
  non-members. Make Administrators and Service Users (the
  `identity.never_groups`; the bridge refuses to start unless it can see
  them) and Verified Users (CI's trusted group: whose Gerrit patch sets
  reach contributors' branches, and whose writes to GitHub are not
  limited) "visible to all registered users". The test site models AOS's
  groups (hidden; Verified Users includes Service Users) plus exactly
  this (`testgerrit.BridgeVisibleGroups`).
- **The bridge's own Gerrit account.** On AOS, `realtimeroboticsbot` is
  CI's account (Service Users, so trusted by CI and voting Verified).
  The bridge needs a separate one, in none of those groups, even if it
  uses the same GitHub bot login (whose GitHub actions are never mapped
  to any Gerrit account).
- **The github plugin's account page** (`/plugins/github-plugin/*.gh`,
  its `AccountController`) takes the username, full name and email from
  the form it posts, and links the email unverified: anyone signed in
  can give themselves the username of a GitHub user with no Gerrit
  account yet, and any email nobody has linked (seventh audit, by
  reading the plugin, v3.8.1-97). The bridge matches a GitHub login to
  the Gerrit account with that username: the claimer would then be
  that GitHub user to the bridge (owning their imported changes, their
  comments and votes posted as the claimer's), and the claimed email
  puts that person's name on the claimer's commits once on GitHub. Not
  CI's trust, nor a trusted user's account (their username and emails
  are taken). Patch the plugin to take only the GitHub login and
  GitHub-verified emails, or block posts to that page at the proxy if
  sign-up still works without it; and set
  `auth.userNameCaseInsensitive = true`, as the test site does, or a
  case variant of a trusted username makes the bridge unmap that user.
- **The bridge behind a TLS proxy** that forwards only `/webhook`,
  `/checks/` and (with linked accounts) `/github/link` and its callback,
  buffers request bodies, and is listed in
  `github.webhook_trusted_proxies`; `listen` stays on loopback.
  **`github.webhook_allowed_networks`** set to GitHub's hook ranges
  (`GET /meta`, `hooks`): otherwise anyone can make the bridge read
  unsigned bodies (third audit).
  `gerrit.url` is https.
- **Ninth audit, for the rollout:** gerrit-buildkite now takes
  `-token_file` and `-webhook_token_file` (it refuses `-token` and
  `-webhook_token`), needs an https `-api_url`, and builds only the
  commit whose patch set it judged; `gerrit.url`, `-gerrit_url` and the
  Buildkite URL accept loopback only as IP literals, and no credentials,
  query or fragment; the webhook secret must be 32+ characters; git runs
  without the bridge's inherited `GIT_*` variables; and
  `github.committer_email` (e.g. gerrit@realtimeroboticsgroup.org) sets
  the committer of the "Patchset N" commits.
- **A dedicated GitHub bot account** for the token, not a person's: the
  bridge's own login never maps to a Gerrit account, and a person's
  comments under it would never be mirrored.
- **GitHub's ruleset** lets only replication's deploy key update the
  default branch (§6.7), so nobody merges on GitHub behind Gerrit's back.
- `resync_interval` on (default 30m), and `import_created_after` set when
  the bridge is first turned on.

## 10. Testing

- `internal/reconcile` is tested against in-memory fakes of the Gerrit and
  GitHub interfaces (table tests over state pairs).
- `internal/anchor` has golden tests covering in-hunk lines, out-of-hunk
  lines, PARENT side, deleted lines, ranges and renames.
- Integration: `internal/testgerrit` runs a real Gerrit 3.14.4 from the
  release war, with a pinned JDK, both fetched by Bazel (no Docker). It
  listens on 127.0.0.1 only and uses dev-mode auth. `SetupBridge` creates
  the bridge account, a trusted CI group, users, the project, the
  `refs/bridge/*` ACLs and the Verified label. `//integration` tests use
  it (tagged `integration`, ~15 s); `bazel run //cmd/testgerrit` keeps
  one running in `~/tmp/gerrit-test` and writes a ready-to-use bridge
  config. GitHub: a scratch repo (behind a flag) or a recorded-HTTP fake.

## 11. Milestones

1. **Skeleton:** config, refs/bridge state, queue, Gerrit and GitHub clients, webhook
   ingest, dry-run reconciler. *Done.* GitHub auth is a personal token
   (`token_file` or `token_command: [gh, auth, token]`) behind a
   `TokenSource` interface; a GitHub App source comes once the bridge works.
2. **Gerrit → GitHub code:** branches, PRs, stacks, and lifecycle (read-only
   mirror). Useful on its own. *Done* (`internal/reconcile/plan.go` and
   `code.go`); verified live against `bridge-scratch` (§5.4). Pushes to
   `gerrit/*` branches on GitHub are overwritten until milestone 5, so
   protect them (or tell people not to push there) in the meantime.
3. **Comments both ways:** threads, anchoring, resolution, batching. *Done*
   (`internal/reconcile/comments.go`), verified live on PR #8 / change 4:
   a Gerrit reply became one GitHub review (line and multi-line range
   comments) plus an issue comment for the patch-set-level text; a GitHub
   reply landed in the right Gerrit thread, a GitHub review became one
   `SetReview`, and resolving or "Done" on either side resolved the other.
   How it is built:
   - Comment sync is keyed per change (`comment-added`, `patchset-created`,
     and review/comment webhooks). It holds the branch lock shared: comment
     syncs of different changes run side by side (one at a time per
     change), but never alongside the code mirror or a merge, which hold
     it alone, and a writer waiting goes ahead of new comment syncs. A
     `/submit` a comment sync finds runs once the sync has let go, with
     the branch held alone, reading everything again. (Until 2026-10-22
     every comment sync held the branch alone: with four workers, closing
     sixty PRs at once synced their comments one at a time.)
   - Mirrors are recognisable without state: GitHub bodies carry
     `<!-- bridge:gerrit/<change>/<id> -->`, bridge notices carry
     `<!-- bridge:notice -->`, and Gerrit mirrors are authored by the
     bridge account and link the GitHub original (`#discussion_r…`,
     `#issuecomment-…`, `#pullrequestreview-…`). Lost `refs/bridge` state
     is rebuilt from these without duplicates.
   - Resolution: `threads.json` stores the state both sides last agreed
     on; whichever side differs from it changed (Gerrit wins if both did).
     A GitHub resolve becomes a bridge reply "Resolved on GitHub." with
     `unresolved=false`.
   - Added later (2026-10-04), verified live on PR #9 / change 5:
     - **Suggestions ⇄ fixes** (§8). A Gerrit fix with one replacement in
       the commented file becomes a GitHub ```` ```suggestion ```` on the
       whole lines it touches (partial-line edits are expanded using the
       file). A GitHub suggestion becomes a Gerrit `fix_suggestion`
       ("Apply fix"). Gerrit 3.14 only accepts fix suggestions on human
       comments with `experiments.enabled =
       GerritBackendFeature__allow_fix_suggestions_in_comments`; without
       it the post fails with a 500, and the bridge re-posts the comment
       with the suggestion kept as text.
     - **Edits.** A GitHub edit becomes a reply "edited their comment" in
       the Gerrit thread (published Gerrit comments are immutable). The
       reply links the PR, not the comment, so it is never mistaken for a
       new comment. A Gerrit comment whose text changes (an admin deleting
       it) updates the bridge's GitHub copy. `body_hash` holds the source
       text's hash as last mirrored.
     - **Porting** (`internal/anchor`, an LCS line diff). A Gerrit comment
       GitHub refuses on its own patch set's commit is moved to the same
       unchanged lines of the current patch set ("Ported from patch set
       N"). A GitHub comment on a commit Gerrit never saw (an intermediate
       commit of a layer) is ported into the first patch set whose GitHub
       head contains it (compare API + file contents). Only when the lines
       changed does a comment fall back to file level.
     - Comments are posted against the *GitHub* commit of a patch set,
       which differs from Gerrit's for GitHub-born and re-parented
       revisions.
   - Not yet: GitHub review states other than as text (votes are
     milestone 4).
4. **Votes and CI:** labels ⇄ reviews and checks; identity mapping.
   *Done for Gerrit → GitHub, on a personal token* (decision 2026-10-04:
   no GitHub App yet). Consequences of the token:
   - Check runs need an App, so the bridge sets **commit statuses**
     `gerrit/<Label>` and `gerrit/submittable` on the PR head instead
     (`internal/reconcile/checks.go`). Same states and links as §6.5/§6.7:
     CI labels link to the build from gerrit-buildkite's "Build
     Started/Succeeded/Failed: <url>" messages (`ci.message_pattern`),
     an untrusted uploader gets "CI not started: uploader is not in
     Verified Users…", and `gerrit/submittable` lists the unsatisfied
     submit requirements. Branch protection can require these contexts.
   - GitHub won't let the token's user approve PRs it authored, so
     Gerrit votes are not GitHub reviews. They show in the
     `gerrit/<label>` statuses ("+2 Alice"), and on the mirrored Gerrit
     message they came with ("**Alice** on patch set 3, **Code-Review
     +2**: LGTM"). A vote with no message only updates the status. (Until
     2026-10-17 a separate "Votes in Gerrit" PR comment listed changes.)
   - GitHub approvals stay text in Gerrit ("Approved on GitHub." in the
     mirrored review body). The bridge does not vote on anyone's behalf
     until identity mapping (§7) exists.
   Verified live on PR #8 / change 4 (build started → running with the
   build link; CR+2 and Verified+1 → success; resolving the last thread on
   GitHub → `gerrit/submittable` success) and PR #14 (untrusted uploader).
   Note: replies posted through REST with only a `message` (bots, CLI) are
   change messages, not comments, so they are not mirrored; the web UI's
   reply text is a `/PATCHSET_LEVEL` comment and is.
5. **GitHub → Gerrit code:** deterministic squash and stack import to `refs/for`.
   *Done* (`internal/reconcile/importer.go`, `push.go`), verified live with
   PRs #15/#16 (stack) on `bridge-scratch`:
   - A two-commit layer became one change and the layer above it a second
     one parented on it, both owned and uploaded by the mapped user
     (`identity.github_to_gerrit`, pushed with `suexec`); author kept,
     committer the uploader.
   - Pushing layer 1 without restacking imported patch set 2; layer 2 went
     to a frozen base and the stack split. Restacking on GitHub imported
     layer 2 again and rejoined the stack.
   - A Gerrit edit of a GitHub-born change was appended to the user's
     branch as "Patchset N" (`git pull --ff-only` works); a
     rebase in Gerrit force-pushes instead.
   - Both sides moving: the GitHub push became a patch set, then Gerrit's
     version was re-uploaded on top and appended to GitHub, with a notice on
     both sides.
   Learned while building it:
   - **Same trees, different commits, everywhere.** Any change whose
     parent is GitHub-born must sit on the parent's *GitHub* commit on
     GitHub, or GitHub diffs it against the merge base: a Gerrit-born
     change on a GitHub-born one is re-parented (same tree, message and
     dates), and frozen bases point at the GitHub commit. Statuses go on
     the GitHub commit, and only once it exists.
   - The bridge never overwrites a user's branch at a commit it has not
     imported (e.g. one that needs a restack).
   - A PR the bridge moved to a frozen base is placed, for import, under
     the change its Gerrit parent belongs to.
   - `github.import_created_after` keeps the bridge from importing PRs
     that predate it. (Without it, the first live run imported the old
     experiment PRs #1/#2/#4; their bodies were restored by hand, but the
     pending `gerrit/*` statuses on their commits cannot be deleted.)
   - `resync_interval` re-queues everything periodically, for webhooks that
     cannot reach the bridge.
   Later patch sets are uploaded as whoever pushed them: the `sender` of
   the `pull_request` (opened/synchronize/reopened) or `push` webhook for
   that head commit, else the GitHub user of the head commit's committer
   (its author for web edits by `web-flow`). The first upload stays the PR
   author's, since it decides the owner.
   Added later (2026-10-04), verified live with PRs #22/#23:
   - **`gerrit/sync`** status on every GitHub-born PR head: success ("In
     sync with Gerrit change N, patch set P", noting when the bridge owns
     the change), pending ("Restack needed…", "Waiting for PR #X to
     import", "No commits of its own yet"), failure (a Change-Id that
     belongs to another change) or error. Set only when it changes, and
     import failures are logged only then.
   - **Draft toggles** without a push set Gerrit's WIP flag through
     `/wip` and `/ready`, as the change owner (Run-As), since a re-upload
     of the same commit is "no new changes". The PR text hash no longer
     includes the draft state, so a toggle never makes a patch set.
   - **Commit-message edits in Gerrit** become the PR's title and body
     (bridge trailers removed, links block kept). The new PR text is then
     recorded as already imported, so it does not come back as a patch
     set; a PR edit whose import is still pending is never marked
     imported.
   - **Rule 1 for GitHub-born changes**: a patch set with the same tree
     and parent tree as the GitHub head (a message-only edit) is recorded
     as that head; nothing is pushed.
   - **Signed-off-by.** Projects such as AOS require a `Signed-off-by`
     footer (a `message:"Signed-off-by"` submit requirement). The squash
     keeps every distinct sign-off from the layer's commits, oldest first,
     plus any in the PR description, before the bridge's own trailers;
     `gerrit/sync` notes when there is none. Sign-offs are trailers, so
     they are not copied into the PR text when a Gerrit message edit is
     mirrored back.
   Not yet: non-linear GitHub-born trees.
6. **Submit from GitHub:** `/submit`, plus a merge-queue investigation.
   *Done* (§6.7). Fixed on the way: GitHub refuses to retarget a stacked
   PR, so a stack whose members need a new base is now dissolved first;
   and branches of merged changes are cleaned up even when the merge was
   seen in an earlier reconcile.

## 12. Decisions

- Gerrit owns protected branches. Submit only happens in Gerrit.
- Identity: v1 uses the bot plus Gerrit Run-As. Real GitHub authorship
  through github-plugin tokens comes later (§7).
- Multi-commit GitHub layers are squashed on import, deterministically,
  with matching trees.
- One repo pair. State lives in `refs/bridge/*` in the Gerrit repo, with no
  separate database.
- Gerrit-born branches are named `gerrit/<Change-Id>`. Frozen bases are named
  `gerrit-base/<Change-Id>`.
- CI runs only in Gerrit. GitHub shows the mirrored `gerrit/*` check runs.
- Changes are owned by the real user (SSH `suexec` with a peer key). An
  existing Change-Id on GitHub commits is reused.
- Both sides always link to each other (§6.0).
- Gerrit events come from SSH `stream-events`, plus a resync after every
  reconnect. It is modelled on gerrit-buildkite, with the fixes in §4.2.
- CI trust is gerrit-buildkite's `Verified Users` check on the uploader.
  The bridge keeps it intact by uploading as the real user, and the bridge
  account stays out of the group.
- GitHub approvals and required reviews are not a gate. `gerrit/submittable`
  is the only one.
- Target Gerrit 3.14.4. Build with Bazel and rules_go.

## 13. Open questions

1. ~~Verify the SSH `suexec` peer-key flow for `git-receive-pack` on
   3.14.4.~~ Verified; see §5.2 step 2.
2. ~~Can the native stack merge button be routed to a Gerrit submit?~~
   Not directly; see §6.7 for the options. Option 2 (merge queue entry as
   `/submit`) needs an experiment on an organization-owned repo.
