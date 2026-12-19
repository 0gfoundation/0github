# Pull requests

Status: agreed (§11: CLI merge first, shared numbers, anyone who may open issues, merge check needs git ≥ 2.38); plan steps 1–4 and 6 built, step 5 (CLI) next; §4–§6 state rules tightened after review (#126–#128) · 2026-12-19 · builds on issues (v0.1.x) and the compare view (v0.1.16)

## 1. Goals

1. **Propose, discuss, merge.** A pull request asks to bring one branch's
   commits into another. It has the issue's conversation, plus the commits
   and the diff the compare view already shows.
2. **Every ref update is still signed by whoever made it.** Merging is a
   push like any other: the merger's key signs it, the gateway checks it
   in the same transaction, and the refs page marks it *verified*. No
   shortcut lets the gateway move a branch for someone.
3. **Plain git works.** Merging with `git merge && git push`, from any
   client, marks the pull request merged. `0git` adds shortcuts but is not
   required.
4. **Nothing new to pay for or trust.** Pull requests are KV records beside
   the repository's issues. They are paid for by the organization like
   issues, and sealed in a private repository like issues. They add no
   0G files and no keys.

Not goals for the first version: pull requests from another repository
(forks, §8), line comments and required reviews (phase 2, §10), and a
merge button that creates a merge commit on the web (§5.3).

## 2. What the design must live with

| Fact | Consequence |
|---|---|
| The gateway uploads nothing. Each pack is uploaded by a member, with a storage key of the organization's account, and paid for by that account. | The gateway cannot create a merge commit, a squash or a rebase. Any new commit is made on a member's computer and pushed like other commits. |
| A ref update needs a statement signed by the pusher's key. The gateway accepts it only if the key is a linked storage key of the repository's organization (`checkUpdate`, `KeyOrg`). | A web merge needs a signature from such a key. Today those keys live only on computers paired with `0git login`. Browsers hold none (§5.3). |
| A branch's head commit is already in the repository once it has been pushed. | A **fast-forward** merge needs no new objects, only a signed statement setting base to head (`Pack: ""`). |
| Writers may push any unprotected branch. Below admin, a protected branch may only fast-forward. | Merging into a protected `main` is open to writers as long as it is a fast-forward or a merge commit on top, as today. Rewriting it stays admin-only. |
| Issues are records under `i/<repo>/`, numbered from one index, sealed in private repositories, and written in transactions that check the repository's rules. | Pull requests reuse this storage and these checks. |

## 3. The model

A pull request is an **issue with a `pr` part**. It shares the issue's
number sequence, so `#12` names one thing whichever it is, as on GitHub.
It also shares the issue's title, body, author, state, lock and timeline.

```go
type Issue struct {
	// ... as today ...
	PR *PullInfo `json:"pr,omitempty"`
}

type PullInfo struct {
	Base string `json:"base"` // full ref name, refs/heads/<name>
	Head string `json:"head"` // full ref name, refs/heads/<name>, in the same repository
	// What the two branches held when the pull request was last written
	// (opened, merged, closed, reopened). The page shows the live
	// branches. These keep a closed or merged pull request's commits
	// showable after its branches move or go.
	BaseOID string `json:"baseOid"`
	HeadOID string `json:"headOid"`
	Merged     int64  `json:"merged,omitempty"`     // unix seconds
	MergedBy   string `json:"mergedBy,omitempty"`   // user id of the pusher
	MergeOID   string `json:"mergeOid,omitempty"`   // base's value after the merging push
	Draft      bool   `json:"draft,omitempty"`
}
```

- **State.** It is open or closed, as for an issue. *Merged* is closed with
  `Merged` set. A merged pull request cannot be reopened.
- **Index.** `IssueIndex` gains `OpenPulls`, and `Open` stops counting
  them, so the Issues tab counts issues only. `Last` stays shared.
- **Timeline.** It has the issue kinds plus:
  - `merged` (body: the merge commit),
  - `head_pushed` (body: `old..new`, written when the gateway sees the
    head move, §6),
  - `base_changed` (the author or a writer retargeted it),
  - `head_deleted` and `head_restored`.

  In phase 2 it adds `review` (state approve, request changes or comment,
  plus the head commit reviewed).
- **One open pull request per (base, head).** Opening a second one is
  refused with a link to the first, inside the opening transaction. A small
  record `i/<repo>/pulls` maps `head → [n…]` for open pull requests. Pushes
  read it to find what a moved branch affects without scanning every issue.
- **Old gateways.** A gateway before this version ignores `pr` and shows a
  pull request as an issue, with a wrong open count. As with sealed values
  (how-it-works, "upgrade every gateway of a site together"), a site
  upgrades its gateways together.

## 4. Opening, closing, commenting

| Action | Who | Rule checked in the transaction |
|---|---|---|
| Open | anyone who may open issues on the repository | base and head are existing branches still at the commits the opener was shown (the compare form carries them); head ≠ base; head has commits base lacks; no open pull request for the pair; issues are on |
| Comment, edit, lock | as for issues | as for issues |
| Close, reopen | the author, or anyone who can push base | not merged (a close first applies a merge it finds, §5.1); to reopen, both branches exist and head still has commits base lacks |
| Retitle, edit body, mark draft or ready | the author, or admins | |
| Change base | the author, or anyone who can push base | the new base exists; no open pull request for the new pair |

- **Head is a branch of the same repository.** So the person who pushed it
  was a writer, but the person who opens the pull request need not be. On a
  public repository, anyone signed in may open one from an existing branch,
  as anyone may open an issue. Outsiders proposing their own changes need
  forks (§8).
- **Branches are read in the transaction.** Every write that judges a pull
  request's branches (opening, closing, reopening, and the writes of
  §5.1 and §6) reads them inside its own transaction. The store's
  transactions are serializable, so the write commits only if the branches
  still hold the values it judged; otherwise it runs again on the new
  values. A push that loses a race therefore cannot apply what it saw to a
  pull request opened, or a branch moved, after it.
- **Rate limits.** The issues' limits apply: people without a role post 20
  times an hour.

## 5. Merging

### 5.1 By pushing

A pull request is merged when its **head commit becomes reachable from its
base**, by whatever push did it: `git merge --no-ff`, a fast-forward, or
`0git pr merge`. It is then marked merged by the pusher, with base's new
value as the merge commit.

Squash and rebase merges make new commits, so head is never reachable from
base. For those, the client says which pull request it merged (§5.2).
Without that, the pull request stays open until someone closes it, as with
any branch merged by hand on GitHub.

The gateway notices merges in two places:

1. **After a push** that moves a branch some open pull request targets
   (`pulls` record), outside the push's transaction. For each such pull
   request, a transaction of its own reads base and head and writes
   `merged` if head's commit is in base. Doing this outside the push keeps
   pushes as cheap as today, and a failure here never fails a push.
2. **On reading.** The pull request's page and list check the same
   condition against the live refs, and write the change if step 1 was
   missed (a gateway restart between the push and the write).

**What this does not guarantee.** Both checks look at the branches as they
are now; there is no log of past ref values. If step 1's write is lost
*and* head moves on before anyone looks at the pull request, its old head
is no longer what head holds and the merge goes unseen: the pull request
stays open, showing only the new commits. A ref-change log would close
this gap, at the cost of a write per push; it is left out until it is
seen to matter. `0git pr merge` (§5.2) names the pull request in the push
itself, which closes the gap for merges made with it.

**Merge and close race.** A close reads the branches in its transaction and
first applies what it finds: if head is already in base, the pull request
is recorded as merged (by whoever set base) and the close does nothing. A
close that commits before the merging push stays closed, and the push then
leaves it alone, since only open pull requests are checked.

**The commits a merged pull request shows** are head against base as it
was just before the merging push: the value the push moved base from when
the gateway saw it; else, for a merge commit that brought head in through a
later parent, its first parent. A close keeps both branches' values as
they are at the close.

**The command the page shows** merges the reviewed commits by their ids:
head as the page showed it (not whatever the branch holds when the command
runs) into base as the page showed it (`git switch --detach <base commit>`,
so neither a local branch nor a ref named like `origin/<base>` can stand in
for it). The push is leased on that base commit
(`--force-with-lease=refs/heads/<base>:<base commit>`), so it fails if base
moved or was deleted meanwhile, rather than overwriting or recreating it.
A fast-forward is the same leased push of the head commit.

**Commits the mirror lacks.** A transaction can read a branch at a commit
another gateway pushed a moment ago, which this gateway's mirror does not
hold yet; ancestry cannot be judged without it. A close or reopen then
brings the mirror up to date and runs again (up to three times). The write
after a push skips the pull request instead, leaving it to the next push
or page view.

**A merge repaired on reading** takes base's value before the merge from
the signed statement that set base (its `old`), as the write after the
push would have.

### 5.2 `0git pr merge`

```bash
0git pr merge 12                 # merge commit (default)
0git pr merge 12 -ff-only        # refuse unless base can fast-forward
0git pr merge 12 -squash         # one commit, message from the title and body
0git pr merge 12 -rebase         # replay head's commits on base
0git pr merge 12 -delete-branch  # also delete head after
```

The command:

1. reads the pull request from the gateway;
2. fetches base and head, checks head is the commit the pull request shows
   (so you merge what you reviewed), and makes the merge locally with the
   user's git identity;
3. pushes base (and deletes head, if asked) with the push key, as
   `git push` would.

Conflicts stop it with git's usual state for you to resolve and push. For
squash and rebase, the push request carries `merges: [12]`, a field the
gateway checks:
- the pull request is open;
- its base is the ref being updated;
- the pusher may push it.

The gateway then marks the pull request merged in the same transaction.

### 5.3 On the web

A **fast-forward** merge needs only a signed statement, and the head's
objects are already stored. What is missing is a key the gateway accepts
from a browser. The options:

- **A. No web merge in the first version.** The page shows whether base
  can fast-forward and whether a merge would conflict, and gives the
  `0git pr merge 12` command to copy. *Recommended to start*: no new key
  handling.
- **B. A browser push key.** The site makes a key in the browser and pairs
  it like `0git login` (approved by the person, registered as a storage key
  of the organization's account). It keeps the key in IndexedDB, and uses it
  to sign fast-forward merges only. This needs secp256k1 signing in the
  page, since WebCrypto has no secp256k1. It is the 0github way of doing
  it, but adds a key that lives in a browser.
- **C. Wallet users sign with their wallet.** This only works if the
  wallet address is also a storage key of the organization's account.
  Today it is not.

A merge commit, squash or rebase on the web is out of reach whatever the
choice: each needs a new pack uploaded with the organization's key (§2).

### 5.4 Can it merge?

The page shows one of these:

- **Fast-forward possible:** base is an ancestor of head.
- **Merges cleanly:** found with `git merge-tree --write-tree base head`
  (git ≥ 2.38). It runs in the mirror with a throwaway object directory
  (`GIT_OBJECT_DIRECTORY` set to a temporary directory, the mirror's
  objects as an alternate), so nothing is added to the mirror.
- **Conflicts in <files>:** from the same run.
- **Unknown:** git older than 2.38 (staging has 2.43; the dev box has
  2.34), or the check ran out of time.

The check is cached per (base, head) commit pair and runs in the
heavy-view pool, like compare.

## 6. When branches move

| Event | Effect |
|---|---|
| Head gets new commits | A `head_pushed` event is written after the push (best effort, like §5.1). The page shows the live head, so a missed event only loses a timeline line. Reviews (phase 2) of an older head show as outdated. |
| Head force-pushed | The same event, marked *force-pushed*. |
| Head deleted | The pull request stays open and says so. It can be closed, not merged: once its deletion is recorded, a later push that puts its last commit in base does not mark it merged. A push that merges head and deletes it at once does (its last commit is checked, since its deletion was not recorded yet). Pushing the branch again restores it (`head_restored`). |
| Base deleted | The pull request stays open until retargeted or closed. |
| Merged | Merged (§5.1). The merge commit links to its commit page. |

The commits of a closed or merged pull request are shown from `HeadOID`
and `BaseOID`. If those commits are no longer reachable from any ref, for
example after the head branch was deleted and `repack -prune` ran, the
page says the commits are gone and keeps the conversation. GitHub avoids
this by keeping `refs/pull/N/head`. 0github could only keep such a ref if
someone signed it, so instead `0git pr merge -delete-branch` and the
prune step warn about it. This is a known limit, documented.

## 7. Pages, API and commands

**Web.**
- A **Pull requests** tab, with the open count.
- The list filters open, merged and closed, and searches as issues do.
- The compare page gets an **Open pull request** form (title, body, draft).
- A pull request's page has three tabs:
  - Conversation: the issue timeline plus the merge status box of §5.4;
  - Commits: the compare view's list;
  - Files changed: the compare view's diff, against the merge base.
- Branch rows on the refs page link to their open pull request.

**API.** These endpoints are signed with the push key, as the existing
`/v1` calls are:
- `GET/POST /v1/repos/{org}/{name}/pulls`
- `GET/POST /v1/repos/{org}/{name}/pulls/{n}` (comment, close, reopen,
  retarget)
- the push request's optional `merges` field (§5.2)

The web pages use the existing session and CSRF form posts, like issues.

**CLI.**
```bash
0git pr list [-state open|closed|merged]
0git pr create [-base main] [-draft] [-title ... -body ...]  # head: the current branch, pushed first
0git pr show 12
0git pr checkout 12      # fetch head into a local branch pr/12
0git pr merge 12 [...]   # §5.2
0git pr close 12 | 0git pr reopen 12
```

## 8. Pull requests from forks (later)

An outsider cannot push a branch to someone else's repository, and cannot
upload a pack paid for by its organization. A fork is a repository in the
outsider's own namespace, paid for by their account. A cross-repository
pull request records `headRepo` too.
- **Reading:** the gateway can read the fork's objects (it mirrors both), so
  compare and the merge check work.
- **Merging:** the merger's `0git pr merge` fetches from the fork, merges,
  and pushes into the target with their own key. The target organization's
  account then stores (and pays for) the new pack. Nothing is copied between
  accounts without a member's push.
- **Private repositories:** forks of private repositories are out of scope.

This needs repository forking (a server-side "create from"), which is its
own design.

## 9. Costs and limits

Each action writes one small KV transaction to the organization's stream,
as an issue comment does: open, comment, close or merge. Pushes that move
a targeted branch add one read of the `pulls` record, plus one small write
per affected pull request, after the push. The compare and merge checks
read only the mirror. Text limits and rate limits are the issues' limits.

## 10. Plan

1. **Model and storage:**
   - `repo`: `PullInfo`, `OpenPull` with the pair check, the `pulls`
     record, `OpenPulls` in the index;
   - merge marking, and the `merged` and `head_pushed` events;
   - tests for the transactions and the races (two opens of the same pair,
     a merge racing a close).
2. **Web:** the tab, the list, the open form on compare, and the
   pull-request page (Conversation, Commits, Files changed), with close,
   reopen and comments.
3. **Merge detection:** after push and on read (§5.1), and the head events
   (§6).
4. **Merge status:** `merge-tree` check, cached, in the heavy pool (§5.4).
5. **CLI and API:** `0git pr list/create/show/checkout/merge/close`, and
   the push request's `merges` field for squash and rebase.
6. **Docs:** README and how-it-works (known limits: §6's pruned commits,
   no web merge).

**Phase 2:**
- reviews (approve, request changes) and line comments on the diff;
- "require an approving review" as a protected-branch rule, checked in
  the push transaction: base may only move to a commit that is the head of
  an approved open pull request, or that an admin pushes.

**Phase 3:**
- forks and cross-repository pull requests (§8);
- a web fast-forward merge, if §5.3 B is chosen.

## 11. Decisions wanted

1. **Web merge (§5.3).** Option A (CLI only, recommended) for the first
   version, or B (browser push key) from the start?
2. **Shared numbers.** Pull requests and issues share one sequence, as on
   GitHub. The alternative is two sequences, with `!12` for pull requests
   as on GitLab.
3. **Who may open one.** Anyone who may open issues, so outsiders can on a
   public repository, from existing branches. The alternative is writers
   only.
4. **`git merge-tree` needs git ≥ 2.38 on the gateway.** Should the
   release notes require it? Without it the merge check shows *unknown*.
   The dev box's git (2.34) would need upgrading to run those tests.
