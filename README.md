# 0github — proof of concept

`git-remote-0g` is a git remote helper that stores repositories on
**0G Storage v2**:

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
- **Server-side repacking.** `0git repack` merges a repository's packs
  into one, so a clone downloads one pack, not one per push ever made.
  `-prune` also drops objects no ref reaches, such as a leaked secret that
  was force-pushed away.
- **A gateway with repository permissions.** `0github-gateway` is the only
  writer of the KV stream and the only uploader of packs. Users sign their
  requests with their own keys, and the gateway enforces each repository's
  owner, admins, writers and protected branches.
- **A web UI.** The gateway also serves a read-only repository browser: the
  file tree and README, files, history, diffs, and branches and tags with
  who signed each, and **issues** with comments. People sign in with their
  0G account (an emailed code) or a browser wallet to create repositories,
  open issues and manage who may push, and owners see their accounts'
  balance and top up by card through 0G Pay.

```
direct:   git ──▶ git-remote-0g ──┬─ relayer (HTTPS) ──▶ 0G storage nodes      packs
                                  └─ zg_kv (gRPC, loopback) ──▶ layout KV log   refs

gateway:  git ──▶ git-remote-0g ──HTTPS, signed──▶ 0github-gateway ──┬─ relayer ──▶ packs
                                                    (mirror per repo) └─ zg_kv   ──▶ refs, ACLs
```

## Install

```bash
curl -fsSL https://raw.githubusercontent.com/0gfoundation/0github/main/install.sh | sh
```

or, from a 0github site, `curl -fsSL https://<site>/install.sh | sh`, which
names that site in the steps it prints. The installer picks the latest
release for your computer (macOS or Linux, x86-64 or arm64), checks it
against the release's `SHA256SUMS`, and puts `0git` and `git-remote-0g` in
`/usr/local/bin` (asking for sudo if needed) or `~/.local/bin`.
`ZEROGIT_VERSION=v0.1.0` picks a release; `INSTALL_DIR` picks the folder.

Or download the archive for your computer from
[Releases](https://github.com/0gfoundation/0github/releases) (macOS on
Apple silicon or Intel, Linux on x86-64 or arm64), and put `0git` and
`git-remote-0g` on your PATH. `0git` is the command you run; git runs
`git-remote-0g` itself for `0g://` URLs (git finds it by that name).

`0git` is also git: its own commands are `login`, `org`, `repo`,
`repack` and `version`, and everything else goes to git unchanged
(`0git commit`, `0git push`, `0git log`). `0git clone <namespace>/<repo>`
clones `0g://<namespace>/<repo>`. Plain `git` works just as well. On macOS, the binaries are unsigned:
`xattr -d com.apple.quarantine` them first. Then `0git login -gateway
https://<site>` once per computer.

To publish a release, push a tag: `git tag v0.1.0 && git push origin
v0.1.0`. The release workflow tests, builds (`scripts/release.sh`) and
attaches the archives and `SHA256SUMS`; a tag with a hyphen (`v0.1.0-rc1`)
is a prerelease.

## Build and test

```bash
go build -o bin/ ./cmd/...           # git-remote-0g, 0git and 0github-gateway
go test -race ./...                  # unit tests and real-git end-to-end tests, local backend
```

The end-to-end tests drive real `git` (clone, push, pull, tags, force push,
branch delete, the non-fast-forward and tag rules, and six clones racing to
push, repacking with and without pruning, and two users working through a
running gateway) against `GIT_0G_LOCAL_DIR`. That backend implements the same
`store.Blobs` and `store.KV` contract on a directory, with an flock for
serializability. Go 1.26+ is required. The 0G backend uses the public
[0G Storage v2 SDK](https://github.com/0gfoundation/0g-storage-v2-sdk)
(v0.3.1), fetched by `go` like any other module.

## Use on the 0G testnet

The `client` and `kvload` tools below come from the SDK:

```bash
go install github.com/0gfoundation/0g-storage-v2-sdk/0g-storage-client/cmd/client@v0.3.1
go install github.com/0gfoundation/0g-storage-v2-sdk/0g-storage-kv/cmd/kvload@v0.3.1
```

1. **Register keys and have the account funded.** Since 0G Storage v0.2.0,
   storage is paid by an account at the 0G account service, in USD, not by
   a wallet deposit. Register a key for your user (`./client register
   -email you@example.com -user-key user.key`) and one for the KV instance
   (`kv.key`, see the KV guide), then send your 0G contact the account id
   `register` prints. The account needs an email login and a balance.

2. **Run a KV instance.** Follow the
   [KV guide](https://github.com/0gfoundation/0g-storage-v2-sdk/blob/v0.3.1/0g-storage-kv/README.md): start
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

   git remote add origin 0g://alice/hello
   git push -u origin main
   git clone 0g://alice/hello copy
   ```

   Every setting can also come from the environment: `GIT_0G_STREAM`,
   `GIT_0G_KEY_FILE`, `GIT_0G_KV`, `GIT_0G_RELAYER`, `GIT_0G_CHAIN_ID` and
   `GIT_0G_PAYOUTS`.

## The gateway: organizations, payment, private repositories

In direct mode, anyone who can write the KV stream can push to any
repository, and whoever uploads pays. The gateway puts repositories under
**organizations** backed by 0G Storage accounts (design:
[docs/design/accounts-orgs-private-repos.md](docs/design/accounts-orgs-private-repos.md)):

- **Every repository lives under an organization** (`<org>/<name>`). An
  organization is a 0G account: an org account, or a person's personal
  account (`0git org create -personal`).
- **The organization pays.** Its account owns its KV stream, which holds all
  its repositories' metadata, and every pack its members push. The gateway's
  own `zg_kv` instance is a writer of each organization's stream, and 0G
  bills each organization for those commits. The gateway uploads nothing
  and holds no key of any organization's account.
- **The pusher creates the data.** Members upload packs with their own
  storage keys of the organization's account. 0G records each pack's
  uploading key, and the gateway records each ref update's signed statement.
  Before recording a push, the gateway checks with 0G that the pack is a
  file that key uploaded, and that the key is the organization's (checked
  once, when the key was linked).
- **One person, many organizations.** A person is a 0G user, signed in by
  email or wallet (without an account service, a wallet address). They
  hold one storage key per organization they belong to, since a 0G key
  belongs to one account.
- **Public and private repositories.** A private repository is readable by
  every member of its organization and by no one else. 0G files and KV
  reads are public, so its packs are encrypted on the pusher's machine,
  and its KV values and names are sealed. The content key is wrapped to
  each member's storage key and to the gateway's key. Removing a member
  starts a new content key.

```bash
# server: its key is a storage key of the operator's 0G account; its zg_kv
# instance's principal must be a writer of every organization's stream
GIT_0G_KEY_FILE=gateway.key 0github-gateway -listen 127.0.0.1:8080 \
  -cache /var/lib/0github -principal <zg_kv principal id>     # put TLS in front

# everyone, with a 0G account service (sign in on the web first): once per
# computer and namespace, approve the code it shows on the web page; it saves
# a push key and sets zerog.<namespace>.keyFile. Revoke keys on the web
# page's Keys.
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

**Who may do what**

| | org owner | org admin | org member | anyone |
|---|---|---|---|---|
| read public repositories | ✓ | ✓ | ✓ | ✓ (0G reads are public) |
| read private repositories | ✓ | ✓ | ✓ | |
| create repositories; push; rewrite or delete unprotected refs | ✓ | ✓ | ✓ | |
| rewrite or delete protected refs; manage a repository's roles and protected refs | ✓ | ✓ | repository admins | |
| add and remove members | ✓ | ✓ (members only) | | |
| add and remove owners and admins | ✓ | | | |

Pushing needs a linked storage key of the organization's account, since the
organization pays for the pack. Someone outside the organization becomes a
member to contribute. Have members' 0G principals turn off file deletion,
so no member key can delete the organization's packs.

**How it is enforced**

- **Signed requests.** Every write, and every read of a private repository,
  carries `Authorization: 0G <address> <unix> <signature>`: a
  `personal_sign` over the method, path, time and SHA-256 of the body,
  accepted within 5 minutes of the gateway's clock. A storage key signs as
  the member it is linked to. Each ref update also carries the pusher's
  signed statement, which the gateway checks and stores in the ref.
- **Permissions are checked inside the push transaction.** The ACL and the
  pusher's membership are read in the same KV transaction that moves the
  refs. Once a member is removed, no push of theirs lands, including one
  already in flight.
- **The gateway checks history itself.** It keeps a bare mirror of each
  repository and indexes each pushed pack into it (opened first, for a
  private one). It checks that every new ref's objects are present, and
  decides fast-forward versus rewrite on its own.
- **Registries stay consistent.** Creating an organization, adding or
  removing a member, and linking a key each write the global registry and
  the organization's stream in one KV transaction across both streams.

**Maintenance: repacking and cleanup.** Merging an organization's packs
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
    new content key, its KV values and name too;
  - deletes replaced packs, and packs that refused pushes left behind,
    once the grace period (`-grace`) has passed.
- **Repack as an admin:** `0git repack 0g://acme/app`. The gateway builds
  (and seals) the merged pack, your storage key stores it and deletes what
  is due, and the gateway records both. This works whether or not the
  organization gave a maintenance key.

The web UI manages members and repository roles; creating an organization,
linking keys and setting the maintenance key are CLI-only.

## Web UI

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
  and use plain `git` plumbing. The only script is a copy button and the
  branch selector. Pages work at phone width and follow the system
  light/dark setting.
- **Safe against hostile content.** Every value is escaped. READMEs are
  rendered with goldmark, which drops raw HTML and `javascript:` links.
  Raw files are served as `text/plain` or as an attachment, with
  `Content-Security-Policy: sandbox`, so a pushed HTML file cannot run
  script on the gateway's origin. Pages send a strict CSP.
- **Always current.** Each page syncs the repository's mirror from the live
  packs first, the way a fetch does.
- **Issues** are kept in the repository owner's KV stream beside its refs
  (`i/<repo>/…`), written only by the gateway, so every rule below is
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
[§12](docs/design/accounts-orgs-private-repos.md#12-0g-accounts-in-0github-sign-in-setup-funding).

### Wallet sign-in

"Sign in with wallet" uses Sign-In with Ethereum (EIP-4361) with any browser
wallet (MetaMask or another EIP-1193 wallet). Signing is free and sends no
transaction. With an account service, the nonce is the service's and the
service checks the signature, and the wallet signs in to its 0G user;
without one, the gateway checks it and the wallet address is the person.
Once signed in, a person can:

- create a repository, public or private, in an organization they belong
  to (**New repository**);
- on an organization's page, add and remove members;
- on a repository's **Settings** tab, add or remove writers and admins, and
  protect or unprotect refs.

The same rules apply as for `0git`: they are enforced by the gateway, in
the KV transaction, not by the page. A writer sees the
**People** tab read-only, and a forged form gets "permission denied".
Pushing stays with `git`.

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
0git repack -all                      # every repository in the stream, e.g. from cron
0git repack -prune 0g://alice/hello   # also drop objects no ref reaches
```

A repack downloads the live packs into a scratch bare repository and checks
that every ref's objects are present. It runs `git repack -a -d`, uploads
the result, and swaps it in with one KV transaction:

- **Clones that already have the objects skip the new pack.** The repacked
  pack records the pushed packs it `covers`. A clone that already holds all
  of them marks it as seen without downloading it, so after a repack an
  existing clone fetches only new pushes.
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

The repacker's key pays for the repacked pack and can delete only packs it
uploaded itself. A pack another key pushed is left to its uploader, who
keeps paying for it (reported as "not ours"). So in production the gateway
should upload every pack.

## Deploying

`deploy/` has systemd units for `zg_kv` and the gateway and a Caddyfile for
TLS in front of the gateway; see [deploy/README.md](deploy/README.md).

## Data layout

All repositories share one stream:

| Key | Value |
|---|---|
| `r/<repo>/HEAD` | the symbolic HEAD, e.g. `refs/heads/main` |
| `r/<repo>/ref/<refname>` | `{"oid", "update": {repo, ref, old, new, pack, time, signer, sig}}` |
| `r/<repo>/pack/<data hash>` | `{"id", "size", "objects", "pusher", "time", "covers"}`: the live packs |
| `r/<repo>/retired/<data hash>` | `{"id", "time"}`: replaced packs awaiting deletion |
| `r/<repo>/gen` | prune generation, bumped by `repack -prune` |
| `r/<repo>/pushes` | push counter, bumped by every push |
| `r/<repo>/acl` | `{"owner", "admins", "writers", "protected"}`, for gateway repositories |
| `ns/<namespace>` | the address that owns the namespace |

A repository name may not contain the segments `HEAD`, `ref`, `pack`,
`retired`, `gen`, `pushes` or `acl`, so that every key parses back to one name.

## Known limits of the PoC

- **Private means sealed, not hidden.** 0G reads are public. A private
  repository's packs, values and names are encrypted, but anyone reading its
  organization's stream sees that it exists, how many refs and packs it
  has, and when they change. A removed member keeps what they downloaded
  before. What is pushed afterwards is sealed from them, and the next
  maintenance pass re-seals the repository and deletes the old sealed
  packs from 0G. The gateway can read private repositories.
- **Fetch downloads every pack the clone hasn't seen.** Between repacks,
  that is one pack per push. A clone holding only some of a repacked pack's
  covered packs downloads the whole repacked pack.
- **Repacking scales with the repository.** It downloads every live pack and
  repacks from scratch, with no incremental or geometric repack. The sweep's
  check that a pack is not live elsewhere scans the whole stream. A pack's
  `covers` list grows by one id per push ever made.
- **Sweep race.** The sweep checks that a retired pack isn't live elsewhere,
  then deletes it. If the same key re-uploads identical pack bytes in
  between, the delete hits the new copy too. This is unlikely but possible.
- **Orphaned packs.** A push uploads its pack before the refs are decided.
  When nothing is recorded, the client deletes the upload. If it cannot
  (its principal may not delete), the gateway records the pack as an
  orphan, and maintenance deletes it. A client that dies between uploading
  and pushing leaves a pack no one records. In direct mode a refused push's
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
- **Web UI limits.** No search, blame, syntax highlighting, or per-entry
  "last commit" in the tree. Files over 1 MiB and diffs over 2 MiB are cut
  short. Relative links and images in a README resolve against the page,
  not the repository. Every page view reads the repository from KV, and the
  home page reads every repository, which won't scale without a cache.
  A web session is a 24-hour bearer cookie, weaker than the per-request
  signatures `0git` uses. Single use of a sign-in nonce is remembered per
  gateway instance. Ownership transfer and repository deletion are not
  available in the UI either.
- **Who pays.** Behind a gateway, the gateway's key pays for every pack and
  every KV commit. Charging users for their storage is not built.
- **Cost of each commit.** Each KV commit is billed as one 1 MiB chunk until
  the stream is dropped (transactional-kv-design §8), so every push adds
  about 1 MiB of rent that never goes away.
- Only the `fetch`/`push` helper capabilities are implemented. No shallow
  or partial clone, and no Git LFS yet.

## License

Apache License 2.0; see [LICENSE](LICENSE).
