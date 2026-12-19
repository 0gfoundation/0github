# How 0github works

The [README](../README.md) covers what 0github does, how to use it and how
to deploy it. This page is the detail: the storage model, how permissions
are enforced, private repositories, the web UI's security, repacking, the
storage layout and the known limits. The full design, with its reasoning,
is in [design/accounts-orgs-private-repos.md](design/accounts-orgs-private-repos.md).

## The storage model

- **Objects** are stored as packfiles: each push uploads one self-contained
  pack as a 0G file, through the relayer. Its data hash is its id, and
  downloads are checked against it.
- **Refs** live in a stream of the v2 **transactional KV** store. A push is
  one serializable transaction. It checks that every ref still holds the
  value the pusher listed (compare-and-swap), updates the refs and records
  the pack. Of two racing pushes, exactly one wins, and the other is told to
  `fetch first`.
- **Ref updates are signed.** The pusher's key signs each update with
  EIP-191 `personal_sign`, and the signature is stored in the ref's value.
  The KV instance's operator commits the transaction, but anyone reading the
  stream can verify who set each ref (`repo.SignedUpdate.Verify`).
- **HEAD follows the branches.** When the default branch is deleted, HEAD
  moves to `main`, `master` or another remaining branch, and is cleared when
  none is left.

```
direct:   git ──▶ git-remote-0g ──┬─ relayer (HTTPS) ──▶ 0G storage nodes      packs
                                  └─ zg_kv (gRPC, loopback) ──▶ layout KV log   refs

gateway:  git ──▶ git-remote-0g ──HTTPS, signed──▶ 0github-gateway ──┬─ relayer ──▶ packs
                                                    (mirror per repo) └─ zg_kv   ──▶ refs, ACLs, issues
```

## Organizations, payment and private repositories

Without a gateway (direct mode, below), anyone who can write the KV stream
can push to any repository, and whoever uploads pays. The gateway puts
repositories under
**organizations** backed by 0G Storage accounts (design:
[design/accounts-orgs-private-repos.md](design/accounts-orgs-private-repos.md)):

- **Every repository lives under an organization** (`<org>/<name>`). An
  organization is a 0G account: an org account, or a person's personal
  account (`0git org create -personal`).
- **The organization pays.** Its account owns its KV stream, which holds all
  its repositories' metadata, and every pack its members push. The gateway's
  own `zg_kv` instance is a writer of each organization's stream, and 0G
  bills each organization for those commits. The gateway uploads nothing
  and holds no key of any organization's account.
- **The pusher creates the data.** Members upload packs with their own
  storage keys of the organization's account, and the gateway records each
  ref update's signed statement. Before recording a push, the gateway
  checks with 0G that the pack is a published file of the organization's
  account, and that the signing key is the organization's (checked once,
  when the key was linked). 0G shows which key uploaded a file only to that
  file's own account, so the gateway checks the account, not the exact
  key: it asks the relayer, with no key, for a read ticket to the pack
  from that account's copy, which reads nothing.
- **One person, many organizations.** A person is a 0G user, signed in by
  email or wallet (without an account service, a wallet address). They
  hold one storage key per organization they belong to, since a 0G key
  belongs to one account.
- **Public and private repositories.** A private repository is readable by
  every member of its organization and by no one else. 0G files and KV
  reads are public, so its packs are encrypted on the pusher's machine,
  and its KV values and names are sealed. The content key is wrapped to
  each member's storage key and to the gateway's key. Removing a member
  starts a new content key. Every gateway serving an organization must
  hold its current content key: gateways sharing streams share one key.
  A gateway whose key was not given the current content key answers
  lookups in that organization with an error naming its key provisioning,
  not with "try again" or "not found", since no retry mends it. The same
  holds for an earlier content key that repository names are still
  indexed under until their re-seal finishes: without it, "not found"
  would read as an empty repository and a `fetch --prune` would drop its
  refs.


### How it is enforced

- **Signed requests.** Every write, and every read of a private repository,
  carries `Authorization: 0G <address> <unix> <signature>`: a
  `personal_sign` over the method, path, time and SHA-256 of the body,
  accepted within 5 minutes of the gateway's clock. A push is timed by its
  arrival, so a large upload or a wait for the repository's lock does not
  make it too old. A storage key signs as the member it is linked to. Each
  ref update also carries the pusher's signed statement, which the gateway
  checks and stores in the ref. A push refused only for its time still
  has its uploaded pack recorded as an orphan, for maintenance to delete.
- **Permissions are checked inside the push transaction.** The ACL and the
  pusher's membership are read in the same KV transaction that moves the
  refs. Once a member is removed, no push of theirs lands, including one
  already in flight.
- **The gateway checks history itself.** It keeps a bare mirror of each
  repository and indexes each pushed pack into it (opened first, for a
  private one). It checks that every new ref's objects are present, and
  decides fast-forward versus rewrite on its own. The mirror caches the tips
  it found complete separately from Git refs. It checks the index checksums
  and pack trailers before using those tips to skip history, reindexes
  damage when possible, and downloads the live packs again if history is
  missing. A full index hash is reused (`0g-verified-indexes`) only while
  the index still names its pack and its device, inode, size, mtime and
  ctime are unchanged, and for at most 24 hours; an edit that puts the
  mtime back still changes the ctime. Corruption that leaves all of that
  metadata unchanged, such as bits flipped on the disk, is therefore found
  by the next full check, up to 24 hours later. Where that metadata is not
  available, every check hashes every index. Existing mirrors rebuild this cache without changing old marker
  refs. Fetches into a clone neither use the mirror cache nor change local
  refs during the connectivity check. A ref cannot be created beside its
  own name's parent (`refs/heads/topic` and `refs/heads/topic/sub`), as in
  git; this holds in direct mode too.
- **Registries stay consistent.** Creating an organization, adding or
  removing a member, and linking a key each write the global registry and
  the organization's stream in one KV transaction across both streams.

### Maintenance: repacking and cleanup

Merging an organization's packs
means storing the merged pack in its account and deleting the replaced
ones, which takes a key of that account. Organizations choose one of two
ways:

- **Give the gateway a maintenance key.** At 0G's account service, make a
  service principal of the organization's account and a management key of
  it holding `keys:create`. Then run `0git org maintenance acme <principal
  id> mgmt.key` as an owner. The gateway draws a key, registers it with the
  management key (used once, never kept), checks with 0G that the key is
  the organization's, and keeps it on its disk (`-maint-dir`, mode 600).
  From then on its maintenance pass (`-maintain-every`, default hourly)
  does three things for every repository:
  - repacks it once it has `-maintain-min-packs` packs;
  - re-seals a private one after a member was removed: its packs under the
    new content key, its KV values and name too (in bounded transactions,
    carrying on from wherever an earlier re-seal stopped);
  - deletes replaced packs, and packs that refused pushes left behind,
    once the grace period (`-grace`) has passed.
- **Repack as an admin:** `0git repack 0g://acme/app`. The gateway builds
  (and seals) the merged pack, your storage key stores it and deletes what
  is due, and the gateway records both. This works whether or not the
  organization gave a maintenance key.

The web UI manages organizations, invitations, members, repository roles
and push keys; setting the maintenance key is CLI-only.

## Organizations from the command line

Sites with 0G sign-in manage organizations on the web, and `0git login`
makes push keys. The CLI also covers organizations that register keys at
0G themselves, and sites without an account service (wallet identities):

```bash
# server: its key is a storage key of the operator's 0G account; its zg_kv
# instance's principal must be a writer of every organization's stream
GIT_0G_KEY_FILE=gateway.key 0github-gateway -listen 127.0.0.1:8080 \
  -cache /var/lib/0github -principal <zg_kv principal id>     # put TLS in front

# everyone, with a 0G account service (sign in on the web first): once per
# computer and namespace, approve the code it shows on the web page; it saves
# a push key and sets zerog.<namespace>.keyFile. Revoke keys on the web
# page's Push keys.
0git login -gateway https://git.example.com [namespace]
git push 0g://ada/notes main

# without one, by wallet and keys registered at 0G yourself:
git config --global zerog.gateway https://git.example.com
git config --global zerog.walletKeyFile ~/wallet.key        # your 0github identity
git config --global zerog.acme.keyFile  ~/acme.key          # your storage key of acme's 0G account

# an owner, once: makes acme's stream with the storage key, makes the
# gateway a writer of it, and registers it
0git org create acme
0git org add    acme 0xBob… member                         # member | admin | owner
0git org remove acme 0xBob…

# a member, once per organization (after `client register` at 0G with the org's account)
0git org link acme

0git repo create          0g://acme/app
0git repo create -private 0g://acme/secret
0git repo grant     0g://acme/app 0xCarol… admin            # a repository role above the org's
0git repo protect   0g://acme/app refs/heads/main           # or a prefix: refs/tags/*
0git org show acme
git clone 0g://acme/app && git push                          # as before
```

## The web UI

The gateway serves a repository browser on the same address as its API:

| Page | URL |
|---|---|
| Organizations and the repositories you may see | `/` |
| An organization: repositories, members (to members) | `/acme` |
| A repository: default branch's tree, README, clone command, people, protected refs | `/alice/app` |
| A directory | `/alice/app/-/tree/<ref>/<path>` |
| A file, with line numbers (Markdown rendered; `?plain=1` for source) | `/alice/app/-/blob/<ref>/<path>` |
| A file's bytes | `/alice/app/-/raw/<ref>/<path>` |
| History, optionally of a path | `/alice/app/-/commits/<ref>[/<path>]` |
| A commit and its diff | `/alice/app/-/commit/<sha>` |
| Branches and tags, each with its signer and whether the signature verifies | `/alice/app/-/refs` |
| Issues: open and closed, searchable; one issue and its comments; a new one | `/alice/app/-/issues[/<n>\|/new]` |
| Sign in: with a 0G account, by emailed code or by wallet | `/-/signin` |
| Choose your username: your personal namespace | `/-/welcome` |
| A new organization, with a 0G org account of its own | `/-/orgs/new` |
| Your 0G accounts: the namespace each pays for, balance, top-up | `/-/account` |

A `<ref>` is a branch, a tag or a full commit id, and may contain slashes
(`feature/x`). The longest matching branch or tag name wins.

How it works:

- **Server-rendered.** Pages are `html/template` over the gateway's mirrors
  and use plain `git` plumbing. Scripts are small and inline: copy
  buttons, menus, the branch selector and wallet sign-in. Pages work at phone width and follow the system
  light/dark setting.
- **Safe against hostile content.** Every value is escaped. READMEs are
  rendered with goldmark, which drops raw HTML and `javascript:` links.
  Raw files are served as `text/plain` or as an attachment, with
  `Content-Security-Policy: sandbox`, so a pushed HTML file cannot run
  script on the gateway's origin. Pages send a strict CSP.
- **Always current.** Each page syncs the repository's mirror from the live
  packs first, the way a fetch does.
- **Issues** are kept in the repository owner's KV stream beside its refs
  (`i/<repo>/…`), written only by the gateway, so every rule is
  checked in the transaction that writes. A private repository's issues are
  sealed with its key, like its refs. On a public repository anyone signed
  in opens issues and comments; on a private one, its organization's
  members. The author or anyone who can push closes and reopens; the author
  or an admin edits an issue; admins lock one and remove comments. Titles
  are up to 256 characters and texts up to 64 KB, and people without a role
  in the repository post at most 20 times an hour to it, which bounds what
  strangers add to the owner's storage bill. Admins can turn issues off in
  Settings. `#12` links to issue 12.

### Sign in with a 0G account, your namespace, organizations, funding

You are a **0G user** here, however you sign in: by email (0G's account
service mails a code) or by wallet (Sign-In with Ethereum, checked by the
account service). A new email or wallet makes a new 0G user with a
personal account. No wallet is needed; someone who holds money in 0G Pay
on a wallet signs in with that wallet first, so their account is linked to
it. Then:

- **Choose a username** (once, at the first sign-in): it names your
  personal namespace, `/<username>/<repo>`, which your personal 0G account
  owns and pays for.
- **New organization** creates a 0G org account with you as its owner, and
  the organization's namespace. Its balance and people are its own.
- **Storage is set up for you.** A namespace needs a KV stream on 0G, owned
  by its account. The gateway makes it with a one-time storage key,
  registered under your principal with your sign-in and revoked right
  after. If 0G refuses (a new account with no money, say), the name stays
  reserved, and the namespace's page, or its first repository, sets it up
  later.
- **`/-/account`** lists your 0G accounts, the namespace each pays for,
  and, to owners and billing managers, the balance: live, debt, daily cost
  of what it stores, runway.
- **Top up by card** (on that page, and on an organization's page for its
  account) opens 0G Pay's checkout on Stripe; 0github never sees the card,
  and the balance shows the money within a minute.
- **Members and repository roles** take usernames. Pushing takes a push
  key: a storage key of the namespace's account (`0git login`, next).

The gateway calls the account service on your behalf (it answers no other
site's browser). Your 0G session is sealed in an `HttpOnly` cookie with a
key derived from the gateway's session key, never shown to the page, and
used only for your own requests. Codes are limited to 5 per client per 10
minutes. `-account-service` picks the service (default the testnet's, none
with the local backend; `off` turns it off). Design and open questions:
[§12](design/accounts-orgs-private-repos.md#12-0g-accounts-in-0github-sign-in-setup-funding).

### Wallet sign-in

"Sign in with wallet" uses Sign-In with Ethereum (EIP-4361) with any browser
wallet (MetaMask or another EIP-1193 wallet). Signing is free and sends no
transaction. With an account service, the nonce is the service's and the
service checks the signature, and the wallet signs in to its 0G user;
without one, the gateway checks it and the wallet address is the person.
The same rules apply on the web as for `0git`: they are enforced by the
gateway, in the KV transaction, not by the page. A writer sees the
**People** tab read-only, and a forged form gets "permission denied".

How it is secured:

- **The message names this gateway.** It carries the domain and URI the
  browser sees, so wallets can warn when another site asks for it. Set
  `-public-url https://git.example.com` on the gateway so the domain matches
  behind TLS.
- **Each message is one-time and expires.** Without an account service,
  the nonce binds the address, the domain and the time of issue under the
  gateway's session key, and is accepted for 5 minutes, once. With one, the
  service issues the nonce and accepts it once; the gateway first checks
  that the message names this site and the address.
- **Session cookie.** It is `HttpOnly`, `SameSite=Strict`, `Secure` over
  https, lasts 24 hours, and is MACed with the session key. Pass
  `-session-key-file` to share sessions between gateway instances and keep
  them across restarts. By default a random key is drawn at start.
- **Forms are protected.** Every form carries a CSRF token tied to the
  session. Every POST must come from the gateway's own origin. Sign-in
  calls must be JSON, which a cross-site form cannot send.

## Repacking

```bash
0git repack 0g://alice/hello          # merge its packs (if it has 2 or more)
0git repack -all                      # direct mode: every repository in the stream, e.g. from cron
0git repack -prune 0g://alice/hello   # also drop objects no ref reaches
```

A repack downloads the live packs into a scratch bare repository and checks
that every ref's objects are present. It runs `git repack -a -d`, uploads
the result, and swaps it in with one KV transaction:

- **Clones that already have the objects skip the new pack.** The repacked
  pack records the pushed packs it `covers`. A clone that already holds all
  of them marks it as seen without downloading it, so after a repack an
  existing clone fetches only new pushes. A pruned pack is marked
  `pruned`: downloading it does not stand for holding the packs it covers.
  A fetch checks that everything the fetched refs reach is present,
  history included; if the record of seen packs was wrong, it downloads
  every live pack again. Each object store (a clone's own, or one named by
  `GIT_OBJECT_DIRECTORY`) keeps its own record.
- **Replaced packs are retired, not deleted.** They stay downloadable for
  `-grace` (default 1h), so a fetch that listed them before the swap still
  works. If a pack is gone anyway, the fetch lists again and takes the
  repacked pack. The sweep at the end of each run deletes retired packs past
  the grace period. It skips any pack that is live again in any repository,
  since the store dedups identical content.
- **Without `-prune`, the swap is safe against concurrent pushes.** The new
  pack keeps every object, unreachable ones included. The swap fails only if
  another repack replaced the same packs first.
- **With `-prune`, the swap is fenced.** A push's pack leaves out objects
  reachable from the refs it listed, so a prune could drop objects that an
  in-flight push depends on. Two counters prevent this. A pruning swap
  commits only if no push landed since its snapshot (`pushes`), and it bumps
  the prune generation (`gen`). A push listed at an older generation is
  refused with `fetch first`, and simply pushing again works. `0git`
  retries a stale repack once.

Through a gateway, the gateway decides when a repack is worth it and how
long replaced packs are kept, so `-grace` and `-min-packs` are refused
there; `-no-sweep` repacks without deleting or marking anything for
deletion and still works with older gateways that support it.
Gateway-backed cleanup requires both the updated gateway and `0git`; older
clients are refused cleanup, not given old-style deletion lists. Before
updating, stop all old gateway cleanup jobs and admin repacks, and drain
their outstanding deletes. Upgrade every gateway sharing the same streams
before resuming cleanup with updated clients. Do not act on an old
deletion list or run an old gateway against streams with new claims. In
direct mode, the repacker's key pays for the repacked pack and can delete
only packs it uploaded itself.

Gateway cleanup acknowledges each pack in one guarded transaction: it
removes the retired record and the claim, keeps any newly recorded orphan,
and writes the publication fence together. Reservations and old fence
pruning are also bounded; these cleanup transactions write at most four
keys each. A fence pruning error does not undo an acknowledged deletion.

### Recovering an interrupted gateway cleanup

If a cleanup started a delete but did not confirm completion, its claim
continues to block publication. Admin repack reports unfinished cleanup
separately from the repack result for packs retired by that repository or
recorded as orphans of its organization, even if an orphan timestamp was
refreshed. Another cleanup's unstarted reservation is not an admin error.
The organization-wide maintenance summary and `recover-delete` still show
started or legacy claims, including v0.1.6 claims with no orphan or retired
record.

If a gateway maintenance delete call **returned an error** and the gateway
recorded that failure, a later maintenance pass may retry the storage
delete once, provided there is no newly recorded orphan for that same
content. It consumes the retry before sending it, so a delayed ordinary
acknowledgement or a pre-retry recovery fingerprint cannot release the
claim. A return error does not prove that the original storage request
cannot still land. The retry never releases the claim, even when it
succeeds. Admin deletes, in-flight calls, and claims left by a crash
before the failure was recorded are not retried this way. Publication
stays fenced in all cases; storage deletes by content ID, so a copy
uploaded while a delete is in flight may still need to be uploaded again.

The site's operator can release one abandoned claim without the original
cleaner, its key, or its attempt token:

1. Stop the gateways running maintenance and all admin cleanup processes
   sharing the storage, including any paused clients that could still act
   on an earlier authorization. Leave the site's `zg_kv` running. Confirm
   with 0G that all original and retry requests are terminal or were
   never submitted.
   A killed process, SDK timeout, elapsed grace period, or an absent
   pack does **not** prove a storage request can no longer land. If
   you cannot establish that, leave the claim pending.
2. On the gateway host, with the site's KV settings (`GIT_0G_KV`), use the
   registry ID printed at gateway startup. Without `-pack`, the command
   lists recognized interrupted claims by full pack ID, even if the old
   logs and the orphan or retired records are gone. Choose one ID and
   inspect it; releasing it requires its fingerprint and your
   confirmation of step 1:

   ```bash
   REGISTRY='<site registry stream ID>'
   ORG='alice'
   0github-gateway recover-delete -registry "$REGISTRY" -org "$ORG"
   PACK='<one full lowercase hex pack ID from the list>'
   CLAIM=$(0github-gateway recover-delete -registry "$REGISTRY" -org "$ORG" -pack "$PACK")
   0github-gateway recover-delete -registry "$REGISTRY" -org "$ORG" -pack "$PACK" \
     -expect "$CLAIM" -quiesced
   ```

3. A successful release does not delete any bytes. It keeps existing
   cleanup records (re-queues the pack as an orphan if needed) and fences
   pushes that already checked an older upload. Resume normal cleanup or
   retry the push. If the claim changed, inspect it again and confirm
   quiescence for that claim before retrying. A live pack, an unstarted
   reservation, or an unrecognized claim is not released.

## Data layout

In direct mode, all repositories share one stream. Behind a gateway, each
namespace has its own stream with the same per-repository keys (under the
repository's id), plus its members, keys and repository records, and issues
under `i/<repo>/`; see the
[design](design/accounts-orgs-private-repos.md#4-the-kv-layout).

| Key | Value |
|---|---|
| `r/<repo>/HEAD` | the symbolic HEAD, e.g. `refs/heads/main` |
| `r/<repo>/ref/<refname>` | `{"oid", "update": {repo, ref, old, new, pack, time, signer, sig}}` |
| `r/<repo>/pack/<data hash>` | `{"id", "size", "objects", "pusher", "time", "covers", "pruned"}`: the live packs |
| `r/<repo>/retired/<data hash>` | `{"id", "time"}`: replaced packs awaiting deletion |
| `r/<repo>/gen` | prune generation, bumped by `repack -prune` |
| `r/<repo>/pushes` | push counter, bumped by every push |
| `r/<repo>/acl` | `{"owner", "admins", "writers", "protected", "noIssues"}`, for gateway repositories |
| `ns/<namespace>` | the address that owns the namespace |

A repository name may not contain the segments `HEAD`, `ref`, `pack`,
`retired`, `gen`, `pushes` or `acl`, so that every key parses back to one name.

## Direct mode: git and 0G, no gateway

`git-remote-0g` can also talk to 0G directly, with no gateway: one KV
stream holds every repository, and anyone who can write it can push to any
of them. It is the simplest way to see the storage model at work.


The `client` and `kvload` tools below come from the SDK:

```bash
go install github.com/0gfoundation/0g-storage-v2-sdk/0g-storage-client/cmd/client@v0.4.0
go install github.com/0gfoundation/0g-storage-v2-sdk/0g-storage-kv/cmd/kvload@v0.4.0
```

1. **Register keys and have the account funded.** Since 0G Storage v0.2.0,
   storage is paid by an account at the 0G account service, in USD, not by
   a wallet deposit. Register a key for your user (`./client register
   -email you@example.com -user-key user.key`) and one for the KV instance
   (`kv.key`, see the KV guide), then send your 0G contact the account id
   `register` prints. The account needs an email login and a balance.

2. **Run a KV instance.** Follow the
   [KV guide](https://github.com/0gfoundation/0g-storage-v2-sdk/blob/v0.4.0/0g-storage-kv/README.md): start
   `zg_kv` with `kv.key`, then create a stream and make the instance's
   principal a writer:

   ```bash
   id=$(./kvload create-stream -name 0github)
   ./kvload grant -stream "$id" -writer <principal id register printed>
   ```

3. **Point the helper at them** and use git as usual:

   ```bash
   export PATH=$PWD/bin:$PATH
   git config --global zerog.stream  <stream id>
   git config --global zerog.keyFile ~/user.key      # chmod 600
   # zerog.kv defaults to 127.0.0.1:7600; zerog.relayer, zerog.chainId and
   # zerog.payouts default to the testnet's.

   # -u makes main track origin/main; leave it out to keep main's
   # existing upstream
   git remote add origin 0g://alice/hello && git push -u origin main
   git clone 0g://alice/hello copy
   ```

   Every setting can also come from the environment: `GIT_0G_STREAM`,
   `GIT_0G_KEY_FILE`, `GIT_0G_KV`, `GIT_0G_RELAYER`, `GIT_0G_CHAIN_ID` and
   `GIT_0G_PAYOUTS`.

## Known limits

- **Packs are published, and reads are billed to the organization.** Since
  0G Storage v0.4.0 a file is private to the 0G account that stores it, and
  every download is billed to that account, whoever reads it. 0github
  publishes each pack as it stores it, so the gateway (whose key belongs to
  the operator's account) and readers without a key can download it; the
  organization pays for those downloads, which the gateway's pack cache
  keeps down. A private repository's packs are sealed before they are
  stored, so publishing them shows nothing the storage providers could not
  already see. Packs stored before v0.4.0 are private to their account:
  an organization member publishes a repository's packs with
  `0git repo publish 0g://org/name`, the storage key of the organization's
  account paying from then on. Until then the gateway answers their
  downloads 404.
- **Private means sealed, not hidden.** 0G KV reads are public. A private
  repository's packs, values and names are encrypted, but anyone reading its
  organization's stream sees that it exists, how many refs and packs it
  has, and when they change. A removed member keeps what they downloaded
  before. What is written afterwards is sealed from them: every write
  after a removal (a push, an issue, a settings change) seals under the new
  key at once, and its transaction checks that this key is still the
  current one, so a write that raced a removal is refused ("try again").
  The values sealed before stay readable to the gateway (it holds every
  epoch's key, and new values name theirs), and are re-sealed under the new
  key in the background, a few at a time in transactions of their own,
  each value replaced only if it is unchanged: by the first write's
  gateway, and by each maintenance pass. A repository reads whole whatever
  that has reached, and a re-seal cut short is carried on by the next.
  If a name lookup races a move to a new epoch, the gateway refreshes its
  keys and retries. If the keys keep changing, a fetch fails with a
  retryable error instead of seeing an empty repository. A home-page
  card whose state could not be read shows as temporarily unavailable.
  Until a value is re-sealed, a removed member who copied the old key
  could still read it, as they could before the removal. The removed
  member's writes are refused in the same transaction. The next
  maintenance pass, or an admin's repack, replaces the old sealed packs and
  deletes them from 0G. The gateway can read private repositories. Values
  sealed by this version name their epoch; an older gateway cannot read
  them, so upgrade every gateway of a site together.
- **Pull requests are merged by pushing, not on the web.** The gateway
  cannot sign or upload for anyone, so there is no merge button: a pull
  request is marked merged when a push brings its head commit into its
  base (noticed after the push, and again when the pull request is
  shown). If the write after the push is lost and head moves on before
  anyone looks, the merge goes unseen, as there is no log of past ref
  values. A head whose deletion was recorded cannot merge. Squash and
  rebase merges make new commits and are not noticed; their pull
  requests are closed by hand. Closed pull requests do not follow their
  branches. A closed pull request's commits are shown from
  the commits it last recorded; once no ref reaches them and a repack
  prunes them, they are gone and only the conversation remains. A pull
  request is an issue record with a `pr` part, sharing the issues'
  numbers: a gateway before this version shows it as an issue, so upgrade
  a site's gateways together.
- **The heavier pages are bounded.** Compare, blame, code search and
  archive downloads read the gateway's mirror, never 0G, but each runs git
  for longer than other pages do. At most four compare, blame, search or
  merge-check runs go at once, and separately at most four archives (more
  are answered 503 with `Retry-After`). Blame and search stop after 20
  seconds, archives after 5 minutes or 512 MB (the download is then cut
  short, not sent incomplete). Search is a literal, case-blind `git grep`
  of one revision's text files, up to 200 lines, with no index: the text
  is searched as typed, spaces included, up to 256 characters.
- **Fetch downloads every pack the clone hasn't seen.** Between repacks,
  that is one pack per push. A clone holding only some of a repacked pack's
  covered packs downloads the whole repacked pack.
- **Repacking scales with the repository.** It downloads every live pack and
  repacks from scratch, with no incremental or geometric repack. The sweep's
  check that a pack is not live elsewhere scans the whole stream. A pack's
  `covers` list grows by one id per push ever made.
- **Deleting packs is fenced against pushes, per site.** Before deleting,
  maintenance (or an admin's repack) marks each pack in the transaction
  that checks it is live nowhere, and a push that would record a marked
  pack is refused with "push again". A mark is exclusive: a pack another
  cleanup marked is left to it, so two cleanups never both delete it.
  Forgetting a deleted pack leaves a fence (`deleted/<id>`) that a push
  reads before it checks its upload and again when it commits: a deletion
  that completed in between is caught too. A repack makes the same checks
  in the transaction that swaps its merged pack in, so it never records a
  pack being deleted. A list of packs to clean up only reserves them.
  Before each storage delete, the gateway atomically starts that
  reservation. Only reservations that have not started can be taken over
  after the grace period. A started mark keeps the pack from being
  republished until that cleanup confirms deletion, however long it
  takes: 0G deletes by content ID and cannot distinguish an old copy from
  a new one. If another push uploaded a new copy while deletion was
  outstanding but could not publish it, its orphan record is kept.
  `/forget` trusts the same signer that started the deletion to acknowledge
  a definitive storage result; seeing another upload does not tell the
  gateway whether the original delete finished. Unconfirmed claims are
  never released automatically, including after a maintenance retry; see
  [recovery](#recovering-an-interrupted-gateway-cleanup). In direct mode
  there is no fence.
- **Orphaned packs.** A push uploads its pack before the refs are decided.
  When nothing is recorded, the gateway records the pack as an orphan, and
  maintenance deletes it once it is past the grace period and live in no
  repository (the client deletes nothing: identical content has the same
  id, which another push may use). A client that dies between uploading and
  pushing leaves a pack no one records. In direct mode a refused push's
  pack stays.
- **Maintenance keys live on one gateway's disk.** Several gateway
  instances need the same `-maint-dir`; an instance without the key skips
  the organization's maintenance (and logs it).
- **Gateway caveats.** Permissions hold only if the gateway's `zg_kv`
  principal is each organization stream's only writer. An org owner can
  grant other writers at 0G and bypass the gateway for their own
  organization. Anyone in an organization's account allowed to create KV
  streams could register it with the gateway first, so turn off the `kv`
  limit for members' principals. Each gateway instance keeps its own mirrors on
  disk, and pushes to one repository are serialized per instance. Several
  instances are still safe, because the KV compare-and-swap decides, but
  each builds its own mirrors. A signed request can be replayed within its
  5-minute window. That is harmless for pushes (the compare-and-swap fails)
  and for the idempotent permission calls, but there is no nonce. Ownership
  transfer and repository deletion are not implemented.
- **Web UI limits.** No code search, blame, syntax highlighting, or
  per-entry "last commit" in the tree. Issues have no labels, assignees or
  notifications yet, and there are no pull requests. Files over 1 MiB and diffs over 2 MiB are cut
  short. Relative links and images in a README resolve against the page,
  not the repository. Every page view reads the repository from KV, and the
  home page reads every repository, which won't scale without a cache.
  A web session is a 24-hour bearer cookie, weaker than the per-request
  signatures `0git` uses. Single use of a sign-in nonce is remembered per
  gateway instance. Ownership transfer and repository deletion are not
  available in the UI either.
- **Who pays.** Behind a gateway, each namespace's account pays for its
  packs and its stream's commits; the operator's account pays for the
  registry. In direct mode, whoever uploads pays.
- **Cost of each commit.** Each KV commit is billed as one 1 MiB chunk until
  the stream is dropped (transactional-kv-design §8), so every push adds
  about 1 MiB of rent that never goes away.
- Only the `fetch`/`push` helper capabilities are implemented. No shallow
  or partial clone, and no Git LFS yet.
