# 0github on 0G Storage accounts: organizations, payment, public and private repos

Status: agreed, steps 1–6 built; §12 (0G accounts in 0github) proposed, first part built · 2026-12-10 · built on 0G Storage v0.2.0; now builds against the public SDK, v0.3.1

## 1. Goals

1. Every repository lives under an **organization**. A user's personal
   namespace is a one-member organization backed by their personal account.
2. **The organization pays** for everything its repositories store: packs
   and KV records alike.
3. **The pusher is the creator** of what they push: their own key, their own
   principal in the org, recorded and limited per person. The org owns and
   pays for the data.
4. A user can belong to **many organizations**.
5. **Public and private** repositories. A private repository is readable by
   every member of its organization, and by no one else.
6. Use the 0G KV for what it is good at: one shared, serializable,
   auditable source of truth, written atomically across streams.

## 2. What 0G Storage v0.2.0 gives us

From `docs/integrate.md` and the KV guide of the release:

| Fact | Consequence for 0github |
|---|---|
| Files and KV streams belong to an **account** (personal or org), never to a key or a person. "A member who leaves takes nothing with them." | A repository's packs survive any member leaving. This is what a shared history needs. |
| Inside an account, a **principal** acts: a member (role `owner`, `admin`, `billing`, `member`) or a service. Keys are bound to one principal of one account. | A person in three orgs holds a storage key in each. Pushes into org A use the person's key of A. |
| The key's account pays, in USD. Limits and budgets apply per account, per principal and per key. | Per-member quotas and spend caps come from 0G itself, not from 0github. |
| A KV stream is owned by the account of the key that created it. **A writer may be a principal of another account; its commits are paid by the owning account.** | The gateway (in 0github's own account) can be a writer of every org's stream, and each org pays for its own commits. |
| Stream calls (`CreateStream`, `GrantWriter`, …) are gRPC calls to the layout's `KVService`, authenticated by the caller's key over TLS. | An org owner can create the org's stream from the CLI with their own key. No `zg_kv` instance per org. |
| `GetFile` names the key that uploaded a file (`user`). `GET /v1/standing`, signed by a key, answers that key's `accountId` and `principalId`. | The gateway can prove a pack belongs to org A and was uploaded by a given member, **without holding any key of A**. |
| Files are public by hash; KV reads are public. | Private repositories must be encrypted. Access control alone is not enough. |
| Any key of an account can delete any file of that account. The `delete` limit can be turned off per principal. | Members' principals get `delete` off. Only a maintenance principal deletes. |
| Each KV commit is billed as at least a 1 MiB record; each live stream reserves 1 GiB of runway (about $0.011 on the testnet). | One stream per org, one commit per push. |

## 3. The mapping

```
0github organization  ──1:1──  0G account (org, or a user's personal account)
                                 ├── KV stream "0github"   (all of the org's repo metadata)
                                 └── files: packs          (uploaded by members' own keys)

person (wallet address) ──member of──> many organizations
                        └── one storage key per organization (a principal of that account)

0github operator account (service principal "gateway")
  ├── zg_kv instance key: a writer of every org stream (commits billed to each org)
  └── KV stream "0github-registry": global names and per-user indexes (billed to the operator)
```

### Why the org owns the data and the member creates it

0G makes the account the owner, by design, so that data survives people.
For git this is the right model: Bob's commit from last year is part of
every later clone, so Bob leaving the org must not take it away. What a
person keeps is **creatorship**: 0G records the uploading key and its
principal on each file, and 0github records the signed ref update
(`SignedUpdate`) on each ref. Per-member `stored_bytes` limits and budgets
bound what each person can make the org pay.

Two alternatives were rejected:

- **Sponsorship** (the user's own account owns, the org pays): an account
  has one live sponsorship per product, so a user could be sponsored by only
  one org, and the data would leave with the user.
- **The gateway uploads every pack with an org service key**: works, but
  every file is created by the service principal, and per-member limits are
  lost. It stays as a fallback for maintenance (§7) and for outside
  collaborators (§10).

## 4. The KV layout

All keys are in UTF-8; `<repo>` is a repository's id, a random 16-byte hex
string fixed at creation, so renames and private names cost nothing.

### 4.1 Registry stream (owned by the 0github operator)

| Key | Value | Written when |
|---|---|---|
| `org/<name>` | `{account, stream, kind: org\|personal, created}` | an org is created; the name is then taken |
| `user/<wallet>/org/<name>` | `{role}` | a member joins or changes role; deleted when they leave |
| `key/<storage key address>` | `{wallet, org}` | a member links a storage key |

### 4.2 Org stream (owned by the org's account)

| Key | Value |
|---|---|
| `meta` | `{name, account, kind, created, defaultVisibility}` |
| `member/<wallet>` | `{role: owner\|admin\|member, principal, keys: [address…], added, by}` |
| `crypt/<epoch>/<key address>` | the org's content key of that epoch, wrapped to that key (§6) |
| `crypt/current` | `{epoch}` |
| `name/<repo name>` | `{repo}` for a public repo |
| `name/~<HMAC(content key, repo name)>` | `{repo}` for a private repo |
| `repo/<repo>` | `{visibility, epoch, created}`, plus `{name}` in clear when public, sealed when private |
| `r/<repo>/HEAD`, `r/<repo>/ref/<name>`, `r/<repo>/pack/<id>`, `r/<repo>/acl`, … | today's per-repo keys (`internal/repo`). In a private repo, ref names are HMACs and values are sealed (§6.3) |
| `i/<repo>/index`, `i/<repo>/n/<n>`, `i/<repo>/c/<n>/<seq>` | issues: counts, each issue, each issue's comments and events. Apart from `r/<repo>/` so that loading a repository does not read them; sealed like the rest in a private repo (the numbers stay visible) |

### 4.3 Cross-stream transactions

One KV transaction may write several streams, and it is billed in proportion
to the bytes written to each. 0github uses that to keep the registry and the
org streams consistent without any background reconciliation:

- **Creating an org** writes `org/<name>` in the registry and `meta` +
  `member/<owner>` in the new org stream, in one commit. Two people racing
  for a name: one commit wins, the other aborts.
- **Adding or removing a member** writes `member/<wallet>` in the org stream
  and `user/<wallet>/org/<name>` in the registry together, so "my orgs" is
  one prefix scan and is never stale.
- **Transferring a repository** between orgs moves its keys from one org
  stream to the other in one commit (after its packs were copied into the
  target account, §7).

## 5. Flows

### 5.1 Create an organization

1. At the 0G account service the owner makes the org (`POST /v1/orgs`),
   has it funded (by 0G on the testnet), and binds an email.
2. `0git org create <name>`, with a key of the owner's principal in that
   account:
   - calls `KVService.CreateStream("0github")` on the layout with that key:
     the stream is owned by the org account;
   - grants the gateway's principal writer on it (`GrantWriter`);
   - asks the gateway to register the org. The gateway checks the stream's
     owner account (`GetStream`) and that the caller's key is an owner or
     admin principal of it (`GET /v1/standing` with the caller's signed
     headers), then commits §4.3's "creating an org".
3. Recommended: the owner sets `delete` off on the `member` role's
   principals at the account service (§8).

A personal namespace is the same with the user's personal account; its only
member is its user.

### 5.2 Join an organization

1. An owner or admin adds the person at the 0G account service (member
   role), and in 0github (`0git org add <org> <wallet> member` or the
   web UI), which writes §4.3's "adding a member".
2. The person registers a storage key of their principal in the org
   (`client register -wallet-key … -account <org> -principal <their
   member id>`, or by email) and links it: `0git org link <org>`. That
   signs a link statement with the storage key; the person approves it with
   their wallet in the web UI. The gateway checks the key's standing (its
   account is the org's, its principal is theirs) and writes `key/<address>`
   and the `keys` of `member/<wallet>`.
3. For private repos, the gateway wraps the org's current content key to
   the new key (`crypt/<epoch>/<address>`) in the same commit.

### 5.3 Push

1. `git-remote-0g` builds the pack as today. For a private repo it
   encrypts it (§6.2).
2. It uploads the pack to 0G **with the pusher's own key of the org**. The
   file belongs to the org, is billed to the org, and is created by the
   pusher's principal. Refusals such as `runway` or `limit_stored_bytes`
   surface here, before anything is committed.
3. It sends the gateway the push request: the ref updates signed by the
   storage key (`SignedUpdate`, as today), the pack's data hash, `Standing`
   headers signed by the same key, and the pack bytes.
4. The gateway checks, in order:
   - the key is linked to a member with write permission on the repo
     (`key/…`, `member/…`, the repo's ACL, protected refs);
   - the standing says the key's account is the org's;
   - `GetFile` on the data hash names that key as the uploader, and the file
     is available;
   - the bytes it received have that data hash, and decrypt (private) and
     index (`git index-pack`) and connect (`--connectivity`);
   - fast-forward rules, as today.
5. It commits the ref updates and `pack/<id>` in one KV transaction on the
   org stream, compare-and-swap on the old values, as today.

A refused push leaves an uploaded file in the org account. The client
deletes it (the pusher's principal may delete only when `delete` is on for
it), or the maintenance sweep does (§7).

### 5.4 Clone and fetch

- **Public repo:** as today. The gateway, or anyone running a `zg_kv`,
  reads the org stream; packs are downloaded from the relayer by hash. No
  account, no key, no payment.
- **Private repo:** the client signs the read request with its storage key;
  the gateway checks membership and returns the sealed state plus the
  caller's wrapped content key (`crypt/<epoch>/<address>`). The client
  unwraps the key, downloads packs from the relayer, and decrypts them
  locally. Plaintext never leaves the member's machine or the gateway.

## 6. Private repositories

### 6.1 Keys

- Each org has a **content key** per **epoch**: 32 random bytes, made by
  the gateway at the org's first private repo and at each rotation.
- It is wrapped (ECIES on secp256k1: ECDH, HKDF-SHA256, AES-256-GCM) to the
  public key of **every linked storage key of every member**, and to the
  gateway's key, and stored as `crypt/<epoch>/<address>`. The public key is
  recovered from the link statement's signature, so no extra step is needed.
- A repository's key is `HKDF(content key[epoch], "0github repo" ‖ repo id)`,
  so a repo needs no key material of its own.

### 6.2 Packs

A private pack is stored as `0GHE1 ‖ epoch ‖ nonce prefix ‖ segments`:
64 KiB segments, each sealed with AES-256-GCM under the repo key, the nonce
being the prefix and the segment counter, the last segment flagged (the
STREAM construction, so segments cannot be cut, dropped or reordered). The
`pack/<id>` entry records the epoch. The pack's id and sha256 are of the
ciphertext, which is what 0G and the gateway see.

### 6.3 KV values and names

- A private repo's values are sealed with the repo key, the KV key name as
  associated data, so a value cannot be replayed under another key.
- Its name is found by `name/~<HMAC>`, and its ref names are HMACs too:
  readers of the public stream learn that a private repo exists, how many
  refs it has, and when it changes, but not its name, ref names, or content.

### 6.4 Access, removal, visibility changes

- **Read:** every member of the org (the request of goal 5). The gateway
  enforces it for the web UI and the API. Encryption enforces it against
  anyone reading 0G directly.
- **Write:** per repository, today's ACL (admins, writers, protected refs),
  on top of org roles.
- **Removing a member:** the gateway starts a new epoch, wraps it to the
  remaining keys, and new pushes use it. What the removed member could
  already read stays readable to them (they could have cloned it anyway).
  To withdraw it from 0G as well, repack the repo under the new epoch and
  delete the old packs (§7).
- **Public → private:** new pushes are encrypted; a repack under the
  current epoch replaces the old clear packs, which are then deleted.
  Copies others downloaded while it was public remain theirs.
- **Private → public:** a repack in the clear, and the names become clear
  keys.

### 6.5 What the gateway can see

The gateway holds a wrapped content key: it must, to validate pushes (index
and connectivity), to render the web UI, and to rewrap keys for new members.
So **the gateway operator can read private repositories**, as GitHub can.
A later **sealed** mode can drop the gateway's wrap: no web UI view, no
server-side validation, members only, end to end. The KV layout already
allows it.

## 7. Maintenance: repack and cleanup

Merging packs means uploading a merged pack into the org account and
deleting the old ones, which needs a key of the org with `delete` on. Two
options, the org's choice:

- **A maintenance service principal** of the org, whose key the org gives
  the gateway (pattern (a) of the integration guide, step 3: a management
  key holding `keys:create`, from which the gateway registers its own key).
  The gateway then repacks, deletes refused uploads and old packs, and
  re-encrypts after a member removal, by itself.
- **No key at the gateway:** an owner or admin runs `0git repack -org <org>`
  with their own key when they want.

## 8. Safety rules

- Members' principals: `delete` off. Otherwise any member key could delete
  any pack and break every repository of the org. Only the maintenance
  principal deletes.
- Members are never writers of the org stream. Only the gateway's principal
  writes it, so every ref change passes the gateway's permission checks.
- Per-member `stored_bytes` limits and budgets bound what one member can
  cost the org.
- The org's owner and billing manager get 0G's emails before an unpaid
  erasure. 0github shows the org's standing in the UI and refuses pushes
  early with 0G's reason (`runway`, `no_funds`, …).

## 9. Costs (testnet prices)

- Storage: $0.0137 per TiB-hour per copy, 5 copies: about $0.05 per GiB-month.
- One push is one KV commit, billed as a 1 MiB record: about $0.00005 per
  month for as long as the stream lives. 1,000 pushes cost about what 1 GiB
  of packs does.
- Each org stream reserves 1 GiB of runway (about $0.011 of balance), and
  the registry is one stream for all of 0github.

## 10. Open questions

1. **Outside collaborators.** Someone who is not a member of the org's 0G
   account cannot upload into it. Options: they become `member`s with a tight
   `stored_bytes` limit, or the gateway uploads for them with the
   maintenance key. Proposal: the first now, the second with §7's key.
2. **Membership source of truth.** 0G's account service knows who may hold
   the org's keys; 0github knows who may write which repo. Proposal: 0github
   keeps its own member list in the org stream and checks each linked key's
   standing; a key whose principal was removed at 0G stops working by
   itself (`account_inactive`).
3. **The gateway sees private plaintext** (§6.5). Acceptable for the first
   version?
4. **Repo-level read restrictions** (private to a team, not the whole
   org). The per-repo key derivation allows a per-repo key wrapped only to
   some members later; not in the first version.

## 11. Plan

1. **Done:** build against v0.2.0; sign for StoragePayouts.
2. **Done:** store: transactions (and transactional scans) across streams;
   stream calls to the layout's `KVService` with the caller's own key;
   `GetFile` and `Standing` checks (`internal/store`).
3. **Done:** organizations: registry and org streams (`internal/org`),
   `0git org create|show|add|remove|link`, org pages and member management
   in the web UI.
4. **Done:** pushes by members' keys with the §5.3 checks; a refused push's
   upload is recorded as an orphan, which maintenance deletes once it is
   past the grace period and live in no repository (the client deletes
   nothing: the store dedups content, so the id may be another push's).
5. **Done:** private repositories: content keys and epochs, ECIES wraps,
   sealed packs, KV values and names (`internal/seal`), signed reads, UI
   gating, rotation when a member is removed.
6. **Done:** the maintenance key (registered by the gateway with an owner's
   management key, used once), the gateway's maintenance pass (repack,
   re-seal after a removal, delete replaced and orphaned packs), and
   admin-run repacks through the gateway with the admin's own key.
7. **Next:** a testnet run with a funded org account (needs 0G to fund it,
   and an email-bound owner).
8. **Built (§12, first part):** sign in with a 0G account by email; the
   account page (the person's 0G accounts, the organization each backs, its
   balance); card top-ups through 0G Pay from the account and org pages.
9. **Building (§12.4, §12.5):** identities are 0G users; wallet sign-in
   through the account service; a username and personal namespace; new
   organizations with their own 0G org account; storage set up by the
   gateway when it can be paid for.
10. **Built:** push keys by `0git login`, and the Keys page to revoke
    them (§12.6); members by 0G invitation (§12.5). **Next:** Google and
    GitHub sign-in; changing a member's role (at 0G and here).
11. **Built (§12.7):** the operator's own 0G org account, set up by
    `0github-gateway operator`.

Decisions taken (2026-12-08): the gateway reads private repositories (§6.5);
outside collaborators become members (§10.1); repacking supports both a
maintenance key and admin-run repacks (§7); 0github keeps its own member
list (§10.2). Revised 2026-12-10: identities are 0G users, and an
organization's members follow its 0G account's (§12.4, §12.5).

## 12. 0G accounts in 0github: sign-in, setup, funding

So far a person reaches 0G's account service with `client register` and
0github with a wallet, and an account is funded by asking 0G. The account
service (`0g-account`, its `docs/api/`) offers what a console needs to do all
of it from a web page, and 0github can be that console.

### 12.1 What the account service offers

| Need | Route |
|---|---|
| Sign in | `POST /v1/auth/email/start` then `/verify` (a code by mail); also wallet (SIWE naming the console's host), Google and GitHub (`/v1/auth/oauth/...`) |
| Who the person is | `GET /v1/me`: user id, email bound, logins (email, wallet, …) |
| Their accounts | `GET /v1/accounts`: personal first, then orgs, with their role and principal |
| Make an org | `POST /v1/orgs {"name"}`: the caller owns it |
| Members | `GET/PATCH/DELETE /v1/accounts/{id}/members/...`; invitations by user, email or wallet |
| Service principals | `POST /v1/accounts/{id}/services` (the maintenance key's principal) |
| Storage keys | `POST /v1/keys/nonce`, `POST /v1/accounts/{id}/keys` (signed by the new key) |
| Money | `GET /v1/accounts/{id}/balance`: live balance, debt, daily cost, runway, as read from 0G Pay |
| Top up | `POST /v1/accounts/{id}/topups {"amount_micros"}`: a Stripe checkout for 0G Pay, $0.50 to $10,000; `GET …/topups/{id}`: paid? |

Owners and billing managers see the balance and top up. Money reaches the
account's 0G Pay account (card top-ups, crypto deposits, grants), and the
balance shows it within a minute.

### 12.2 0github as a console

The account service answers no other site's browser (no CORS), so the
gateway calls it on the person's behalf, from the server:

1. **Sign in.** The sign-in page takes an email; the gateway has the
   service mail a code, and signs in with the code the person types. A new
   email makes a new 0G user with a personal account, email bound.
2. **The session** is sealed (AES-GCM, key derived from the gateway's
   session key) into an HttpOnly cookie, never shown to the page, and used
   only for the person's own requests. Signing out drops it; the service's
   session ends at its expiry.
3. **Identity.** The 0G user is the 0github user (12.4).
4. **Abuse.** Every code is mailed from the gateway's address, so the
   gateway limits how many each client asks for (5 per 10 minutes).

### 12.3 Funding

The account page lists the person's 0G accounts, the 0github organization
each backs (registry `acct/<id>`), and, to owners and billing managers, the
balance (live, debt, daily cost, runway) and a top-up form. The org page
shows the same for its account. A top-up opens 0G Pay's Stripe checkout
and sends the person there; 0github never sees the card. Stripe returns
them to the account service's configured pages (12.8.1); 0github remembers
the checkout and shows on the account page whether it was paid.

### 12.4 Who a person is: a 0G user, with or without a wallet

A 0github user **is a 0G user**: identities are 0G user ids, not wallet
addresses. Members, repository roles and storage-key links name the user
id; a wallet is one way to sign in to that user, as an email is.

| | Has a wallet | Has no wallet |
|---|---|---|
| Sign in | **Sign in with wallet**: 0github relays Sign-In with Ethereum to the account service (its nonce, the person's signature over a message naming 0github's host); the account service verifies it and answers a session. The wallet reaches the same 0G user however it is used: 0github, the CLI, other consoles, Privy | **Email**: a code by mail (12.2); later Google and GitHub |
| First sign-in | makes the 0G user and its personal account, linked in 0G Pay to the money the wallet already holds there | makes the 0G user and its personal account, linked in Pay to what the email's address holds (grants by email), else a new Pay account |
| Recovery, notices | 0github offers to bind an email (the account service's `POST /v1/me/logins`): where notices go, and the way back in if the wallet is lost | already bound |
| Adding the other | link an email (same route) | link a wallet (`POST /v1/me/logins`, signed by it). Pay never moves a link: money a wallet holds in Pay stays with that wallet's own Pay account. Someone with Pay money on a wallet signs in with the wallet **first** |
| git push, CLI | a **push key**: a storage key of the namespace's account, registered under the person's principal, kept on their machine (12.6). The wallet never signs git operations or settings | the same |
| Dropping a login | the account service ends the user's sessions and revokes keys registered at a dropped wallet's address; the 0github identity, the user id, stays | the same |

So nothing in 0github needs a wallet; a wallet is a convenience for those
who have one. A gateway without an account service (a local or test
deployment) keeps the earlier scheme: the wallet address is the identity,
and `0git` signs with the wallet key.

### 12.5 Namespaces: yours, and organizations

**Your namespace.** At the first sign-in 0github asks for a username,
once. It names your personal namespace (`/<username>/<repo>`), backed by
your **personal** 0G account: you own it and pay for it, and only you are
in it. Users and organizations share one set of names.

**An organization.** *New organization* takes a name, creates a **0G org
account** (`POST /v1/orgs`, with you as its owner), and registers the
namespace with you as its owner. Its money and people are its own:
billing managers top it up; members are invited.

**Storage is set up when it can be paid for.** A namespace needs a KV
stream on 0G, owned by its account. The gateway sets it up for the owner,
from the server (browsers cannot make the layout service's authenticated
connection):

1. make a one-time storage key; register it in the account under the
   owner's principal, with the owner's session;
2. create the stream with it (the account owns it; the owner's principal
   administers it), and make the gateway's principal a writer;
3. revoke the key, and record the stream in the registry.

The gateway tries this when the namespace is created. If it fails (a new
account with nothing in it, say), the name stays reserved and the page
says why; creating the first repository tries again.

| Registry key | Value |
|---|---|
| `org/<name>` | the Record; a reserved one has no stream yet, and names its owner |
| `acct/<account id>` | the namespace an account backs (one each) |
| `personal/<user id>` | the user's username: their personal namespace |
| `user/<user id>/org/<name>` | a Membership |

**Members**: adding someone is a 0G invitation to the org account, by
email, username (their 0G user) or wallet, as member, admin, owner or
billing manager (`POST /v1/accounts/{id}/invitations`). The organization
page lists open invitations and withdraws them. The invitee accepts or
declines on 0github's Invitations page (`/v1/me/invitations`), which also
finds invitations made before they had an account, by their email; the
home page points to them. Accepting joins the account, and the gateway,
having read the person's role in it from 0G with their session, records
them in the org's stream with that role (`org.Registry.Join`). Someone who
joined the account elsewhere is recorded when they open the organization's
page. Removing a member removes them from the account first (0G revokes
their keys there), then here, which starts a new content key. Billing
managers join the account only: they top it up, hold no keys, and are not
0github members.

### 12.6 Push keys

`0git login` makes a key on the person's machine and pairs it with their
web sign-in, as device sign-ins do:

1. it shows a code and a link; the person opens the link, signed in, and
   picks the namespace;
2. the gateway gets a nonce from the account service; `0git` signs the
   key's registration with it;
3. the gateway registers the key with the person's session, links it to
   them in the namespace (wrapping the content keys to it), and `0git`
   saves it for `git push`.

The key never leaves the machine and 0github never holds it. (The
alternative, a gateway-held key behind a token, would let 0github spend the
account.) Between approval and registration the gateway holds the person's
0G session in memory for that one registration, ten minutes at most. The
key is registered under the person's principal in the namespace's account,
named `0github push key: <host>`; 0github records its id there.

The **Keys** page lists a person's push keys. **Revoke** revokes the key at
0G first (it can no longer upload or spend), then unlinks it here (it can no
longer push, and its content key wraps are deleted). Keys linked by
`0git org link` have no recorded id: they are unlinked, and the page says
to revoke them in the 0G console too.

### 12.7 The operator's account

The site's operator has a 0G **org account of its own** (say
`0github-operator`), never a person's personal account: it owns the
registry stream and pays for its writes, so the site's costs are apart from
anyone's own money, and billing managers can be added without access to
anyone's personal account. Its two keys, the zg_kv instance's and the
gateway's, are registered in it under a service principal of the account
(`gateway`, `POST /v1/accounts/{id}/services`), which is the principal the
gateway passes as `-principal` (the writer it is granted on each
namespace's stream). A service principal, unlike the owner's own, does not
go away when people do. `0github-gateway operator` makes the account and
the service principal and registers both keys with one email sign-in; top
it up from the web UI's Billing, where it is listed with the person's other
accounts. The principal is fixed early: each namespace's stream grants it
writing when it is set up, and only that namespace's owner (its stream's
admin) can grant another.

### 12.8 Questions for the account team

1. **Return to 0github after paying.** Stripe returns to the service's
   `[topups] success_url`/`cancel_url`, which a caller cannot set. 0github
   needs its own (a per-console setting).
2. **0github as a console.** Is a third-party console relaying sign-ins
   (and holding sessions server-side) intended, or should 0github get a
   console registration, its own OAuth-style flow with scopes, or a product
   key (`sessions:check`, lookups)? Rate limits per client address see
   every 0github user as the gateway's address.
3. **The testnet's settings:** are `[topups]` and `[accounts] orgs_enabled`
   on at galileo-account-server.0g.ai?
4. **Stability.** The API docs are in a private repository; 0github is
   public. Which routes are committed to?
5. **Wallet sign-in through a console.** Does `POST /v1/auth/wallet/verify`
   take a message naming 0github's host (what the wallet shows and checks),
   or only the service's own?
6. **Service principals from an API.** The operator's keys (§12.7) sit
   under its owner's principal, because no public route makes a service
   principal or a management key. Is there one (or is that console-only)?
   *Answered by the API docs:* `POST /v1/accounts/{id}/services` makes a
   service principal; the operator's keys can move to one.
