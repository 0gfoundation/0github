# 0github

**Git hosting on 0G decentralized storage.** Push, clone and collaborate
with plain `git`. Repositories, their history and their issues live on
[0G Storage](https://0g.ai) and are paid for by their owners' 0G accounts.
Every ref update is signed by whoever pushed it.

```bash
curl -fsSL https://raw.githubusercontent.com/0gfoundation/0github/main/install.sh | sh
0git login -gateway https://<your 0github site>
0git clone ada/notes
```

## Highlights

- **Your repositories, on 0G.** Each push uploads one packfile to 0G
  Storage, and refs live in 0G's transactional key-value store. A push is
  one serializable transaction: of two racing pushes, exactly one wins and
  the other is told to `fetch first`, as with any git server.
- **Signed history.** Every ref update carries the pusher's signature
  (EIP-191), stored with the ref. Anyone reading the store can check who set
  each branch and tag, and the web UI marks them *verified*.
- **Works with git.** `git-remote-0g` makes `0g://` URLs work in git
  itself. `0git` is git plus a few commands (`login`, `org`, `repo`,
  `repack`), and `0git clone ada/notes` is `git clone 0g://ada/notes`.
- **Sign in with a 0G account.** Sign in with an emailed code or a browser
  wallet. A username names your personal namespace, and `0git login` pairs
  a computer with it once you approve it on the web. You can revoke push
  keys from the web page at any time.
- **Organizations and permissions.** Organizations are 0G org accounts
  with owners, admins and members, who join by invitation. Each repository
  can add its own writers and admins, and protected branches can only be
  rewritten by admins. The gateway checks every rule inside the transaction
  that writes.
- **Private repositories, encrypted.** A private repository's packs are
  encrypted on the pusher's machine, and its names and metadata are sealed.
  Only its organization's members can read it. Removing a member rotates the
  key and re-seals the repository.
- **Pull requests.** Propose a branch's changes from the compare page,
  discuss them, and see their commits, diff and whether they merge
  cleanly. Merging is a signed push like any other: `git merge` and
  `git push` mark the pull request merged.
- **Issues.** Every repository has issues, with Markdown comments, closing
  and reopening, locking and `#12` links. On public repositories anyone
  signed in can take part, and private repositories' issues are encrypted
  like their code.
- **The owner pays, and sees it.** Each namespace's 0G account owns and
  pays for its data. Owners see the balance, daily cost and runway, and top
  up by card through 0G Pay without leaving 0github.
- **Maintenance built in.** `0git repack` merges a repository's packs so
  that clones download one. `-prune` drops objects no ref reaches, such as
  a secret that was force-pushed away. Organizations can let the gateway
  repack and clean up on a schedule.
- **A web UI for all of it.** Browse files, history, diffs, branches and
  tags. Compare two branches, blame a file, search the code and download
  any revision as a ZIP or tar.gz. Manage people, invitations, push keys and billing. Pages are
  rendered on the server, work at phone width and follow the system light
  or dark setting.

```
git ──▶ git-remote-0g ──HTTPS, signed──▶ 0github-gateway ──┬─ 0G relayer ──▶ storage nodes   packs
                                         (web UI, rules)    └─ zg_kv ───────▶ KV store        refs, permissions, issues
```

## Use 0github

### Install

```bash
curl -fsSL https://raw.githubusercontent.com/0gfoundation/0github/main/install.sh | sh
```

Every 0github site also serves its own installer, which names the site in
the steps it prints: `curl -fsSL https://<site>/install.sh | sh`.

- **What it does:** it picks the latest
  [release](https://github.com/0gfoundation/0github/releases) for your
  computer (macOS or Linux, x86-64 or arm64) and checks it against the
  release's `SHA256SUMS`. It then installs `0git` and `git-remote-0g` in
  `/usr/local/bin` (asking for sudo if needed), or else in `~/.local/bin`.
- **Options:** `ZEROGIT_VERSION=v0.1.1` installs a particular release, and
  `INSTALL_DIR=<dir>` chooses where the programs go.
- **By hand:** download your computer's archive from Releases and put both
  programs on your `PATH`.
- **Requirements:** git.

### Get started

1. **Sign in** on the site, with your email or a wallet, and choose a
   username. It names your namespace: `https://<site>/<username>`.
2. **Pair this computer**, once:

   ```bash
   0git login -gateway https://<site>
   ```

   - **What happens:** it shows a code. Approve it on the web page it
     opens, and it saves a push key for your namespace.
   - **An organization's namespace:** use `0git login <organization>`.
   - **Your keys:** they are listed, and can be revoked, under **Push
     keys**.
3. **Create a repository** on the web (**New**), or with
   `0git repo create 0g://<username>/notes`. Add `-private` for a private
   one.
4. **Push and clone** with git:

   ```bash
   # -u makes main track origin/main; leave it out to keep main's
   # existing upstream
   git remote add origin 0g://<username>/notes && git push -u origin main

   0git clone <username>/notes          # or: git clone 0g://<username>/notes
   ```

The namespace's 0G account pays for its storage. Top it up under
**Billing** on the site.

### Organizations and people

On the web:

- **New organization** creates a 0G org account, with you as its owner.
- **The organization's page** is where you invite people (by username,
  email or wallet), change their roles and remove them. Each person sees
  their invitations under **Invitations**.
- **A repository's Settings tab** adds writers and admins for that
  repository, protects branches, and turns issues on or off.

| | owner | admin | member | anyone |
|---|---|---|---|---|
| read public repositories | ✓ | ✓ | ✓ | ✓ |
| read private repositories | ✓ | ✓ | ✓ | |
| create repositories, push, rewrite unprotected branches | ✓ | ✓ | ✓ | repository writers |
| rewrite protected branches, manage a repository's people | ✓ | ✓ | repository admins | |
| invite and remove members | ✓ | ✓ (members) | | |
| make owners and admins | ✓ | | | |

### Issues

Every repository has an **Issues** tab:

- **Who takes part:** on a public repository, anyone signed in opens issues
  and comments. On a private one, only the organization's members do.
- **Closing and editing:** the author, or anyone who can push, closes and
  reopens an issue. Authors edit their own issues and comments. Admins can
  edit any issue, lock conversations and remove comments.
- **Limits:** titles are up to 256 characters and texts up to 64 KB. People
  without a role in the repository can post 20 times an hour to it.

### Pull requests

Push a branch, then open **Compare** (from the repository's page or
**Branches & tags**), choose the base and the branch, and open a pull
request. It has a conversation like an issue's, plus its commits, the
files it changes and whether it merges: a fast-forward, cleanly, or with
conflicts (this check needs git 2.38 or later on the site).

- **Who takes part:** anyone who may open issues opens pull requests from
  the repository's branches, and comments. The author, or anyone who can
  push, closes and reopens one.
- **Merging is a push.** The gateway never moves a branch for anyone: the
  page gives the git commands, and the push that brings the branch's
  commits into the base marks the pull request merged, by whoever pushed.
  Squash and rebase merges make new commits, so close those pull requests
  by hand for now.
- **Branches move:** pushes to the branch show in the conversation; a
  deleted branch is shown, and the pull request reopens only once the
  branch is pushed again.

### Command reference

`0git` passes every command it does not know to git, so `0git commit`,
`0git log` and `0git push` work as usual.

```bash
0git login [-gateway <url>] [namespace]          # pair this computer, once per namespace
0git clone <namespace>/<repo>                    # git clone 0g://<namespace>/<repo>
0git repo create [-private] 0g://acme/app
0git repo show    0g://acme/app                  # owner, admins, writers, protected refs
0git repo publish 0g://acme/app                  # publish packs stored before 0G Storage v0.4.0
0git repo grant   0g://acme/app <address> admin  # writer | admin | none
0git repo protect 0g://acme/app refs/heads/main  # or a prefix: refs/tags/*
0git repack [-prune] [-no-sweep] 0g://acme/app   # owners and admins
0git version
```

The CLI also manages organizations that register keys at 0G themselves:
`0git org create | show | add | remove | link | maintenance`. See
[How it works](docs/how-it-works.md#organizations-from-the-command-line).

## Deploy a 0github site

A site is one Linux host running two programs side by side, behind a TLS
proxy. Only the gateway is reachable from outside:

```
internet ──TLS──▶ Caddy :443 ──▶ 0github-gateway 127.0.0.1:8080 ──▶ zg_kv 127.0.0.1:7600 ──▶ 0G
```

- **`0github-gateway`** comes from this repository's releases, or is built
  with `go build ./cmd/0github-gateway`. It serves the web UI and the API
  that `git-remote-0g` talks to, and checks every permission.
- **`zg_kv`** is the 0G Storage v2 KV node, from the
  [0G Storage v2 SDK](https://github.com/0gfoundation/0g-storage-v2-sdk).
  Its API is unauthenticated, so it must stay on loopback.

In outline:

1. **Make the operator's 0G account**, with one email sign-in. This creates
   a 0G org account for the site, registers the KV node's key and the
   gateway's key in it under a `gateway` service principal, and prints that
   principal:

   ```bash
   0github-gateway operator -email you@example.org -kv-key kv.key -gateway-key gateway.key              # mails a code
   0github-gateway operator -email you@example.org -kv-key kv.key -gateway-key gateway.key -code <code>
   ```

   Top up the account before the first start.
2. **Run `zg_kv`** with `kv.key`, listening on `127.0.0.1:7600`.
3. **Run the gateway:**

   ```bash
   GIT_0G_KEY_FILE=gateway.key 0github-gateway -listen 127.0.0.1:8080 \
     -cache /var/lib/0github/cache -principal <printed principal> \
     -public-url https://git.example.org -session-key-file session.key
   ```

4. **Put TLS in front** (Caddy), and open ports 80 and 443 only.

[deploy/README.md](deploy/README.md) has the full layout, the systemd units,
the Caddyfile and how to update. The main gateway flags:

| Flag | Default | What it sets |
|---|---|---|
| `-public-url` | the request's host | the `https://` address people use, named in sign-in messages and the installer |
| `-principal` | | the KV node's principal, the writer of every namespace's storage. **Fixed for the life of the site.** |
| `-session-key-file` | random per start | keeps web sessions across restarts, and shares them between instances |
| `-account-service` | the 0G testnet's | 0G's account service, for sign-in and billing |
| `-maintain-every`, `-maintain-min-packs`, `-grace` | `1h`, `4`, `1h` | the maintenance pass, for organizations that gave the gateway a maintenance key |
| `-cache`, `-maint-dir` | | repository mirrors, and maintenance keys |

**Try it without 0G:** set `GIT_0G_LOCAL_DIR=<dir>`. The gateway and the
helper then keep everything in that directory, and people sign in with a
wallet.

## Develop

```bash
go build -o bin/ ./cmd/...     # 0git, git-remote-0g, 0github-gateway
go test -race ./...            # unit tests and real-git end-to-end tests (local backend)
```

- **Go:** 1.26 or later. The 0G backend uses only the public
  [0G Storage v2 SDK](https://github.com/0gfoundation/0g-storage-v2-sdk).
- **End-to-end tests:** they drive real `git` against the local backend:
  clone, push, pull, tags, force pushes, racing pushes, repacks, and several
  users through a running gateway.
- **Releases:** push a tag (`git tag v0.1.2 && git push origin v0.1.2`). The
  release workflow tests and builds the archives and `SHA256SUMS`, publishes
  them, and checks the installer on Linux and macOS. A tag with a hyphen
  (`v0.2.0-rc1`) makes a prerelease.

## Learn more

- [How it works](docs/how-it-works.md): how permissions are enforced,
  private repositories, repacking, the storage layout, direct mode without
  a gateway, and the known limits.
- [Design: accounts, organizations, private repositories](docs/design/accounts-orgs-private-repos.md).
- [Deployment](deploy/README.md).

## License

Apache License 2.0; see [LICENSE](LICENSE).
