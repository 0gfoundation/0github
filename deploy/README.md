# Deploying 0github

One Linux host runs `zg_kv` and the gateway side by side. Only the gateway
is reachable, through a TLS proxy:

```
internet ──TLS──> Caddy :443 ──> 0github-gateway 127.0.0.1:8080 ──> zg_kv 127.0.0.1:7600
```

`zg_kv` must stay on loopback: its API is unauthenticated, and anyone who
reaches it commits with the operator's kv key. Run one gateway per stream. Its
per-repository locks and mirrors live in one process.

## Layout

| Path | Contents |
|---|---|
| `/opt/0github/` | `zg_kv` (0G Storage v2 release, checksum-verified) and `0github-gateway` |
| `/etc/0github/kv.toml` | `zg_kv` config, `listen = "127.0.0.1:7600"`, `data_dir = "/var/lib/0github/kv-data"`; `max_commit_keys` (default 10000) bounds every commit: the gateway re-seals private repositories in transactions of at most 256 keys, so the default is ample |
| `/etc/0github/kv.key` | the zg_kv instance's key (`storage_key_file` in `kv.toml`), a key of the operator's 0G account (mode 600, owned by `0github`). Since 0G Storage v0.4.0, `zg_kv` reads records off the storage nodes with read tickets minted to this key, so it must keep the `storage.kv` flag on: with it off, or the key revoked, replay and cold reads fail (`no read ticket`) and every gateway request hangs |
| `/etc/0github/gateway.key` | the gateway's key, of the same account: it makes the registry stream, which the account owns (mode 600) |
| `/etc/0github/session.key` | `openssl rand -hex 32`, mode 600; web sessions survive restarts |
| `/etc/0github/gateway.env` | see below |
| `/var/lib/0github/` | `kv-data/` (replica, rebuilt from the layout if lost) and `cache/` (mirrors) |

`gateway.env`:

```
GIT_0G_STREAM=<stream id>
GIT_0G_KEY_FILE=/etc/0github/gateway.key
GIT_0G_KV=127.0.0.1:7600
PUBLIC_URL=https://staging.example.org
PRINCIPAL=<the principal 0github-gateway operator printed>
```

## The operator's account

The site has a 0G org account of its own, not anyone's personal account:
it owns the registry and pays for registry writes (pushes are paid by each
namespace's account). One email sign-in makes it and registers both keys
in it, under a service principal named `gateway` (made if missing), so the
site keeps working whoever its owners are; you become its owner:

```bash
sudo -u 0github /opt/0github/0github-gateway operator -email you@example.org \
  -kv-key /etc/0github/kv.key -gateway-key /etc/0github/gateway.key        # mails a code
sudo -u 0github /opt/0github/0github-gateway operator -email you@example.org \
  -kv-key /etc/0github/kv.key -gateway-key /etc/0github/gateway.key -code <code>
```

It prints the account and the service principal: pass the principal to the
gateway as `-principal`.

Decide the principal before the site has users: every namespace's storage
grants write access to that principal when it is set up, and only the
namespace's owner can grant it to another. Moving a running site to a new
principal means each namespace owner granting the new one first. `-org` names the account (default `0github-operator`); a
second run finds it again and leaves registered keys as they are. Top the
account up from the web UI's Billing page, signed in with the same
email, before the first start: the gateway makes the registry stream then.

## Steps

```bash
useradd --system --home /var/lib/0github --create-home 0github
install -d -o 0github -m 700 /etc/0github
# copy binaries to /opt/0github, write the files above, chown 0github, chmod 600 the keys
cp deploy/systemd/*.service /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now 0github-kv 0github-gateway
cp deploy/Caddyfile /etc/caddy/Caddyfile   # set the hostname first
systemctl reload caddy
```

Open ports 80 and 443 only, in both the host firewall and the cloud
security group. Then check `journalctl -u 0github-kv -u 0github-gateway`
and `git clone 0g://<ns>/<repo>` with `GIT_0G_GATEWAY=https://<host>`.

Before upgrading from v0.1.6, stop all gateway maintenance and admin cleanup
jobs and confirm their outstanding 0G deletes have finished. Upgrade every
gateway sharing the same streams before resuming cleanup: v0.1.6 `0git`
clients cannot run cleanup on the updated gateway, but can still use
`-no-sweep`. See [recovering an interrupted cleanup](../docs/how-it-works.md#recovering-an-interrupted-gateway-cleanup).

To deploy the gateway build after draining cleanup: replace
`/opt/0github/0github-gateway`, then `systemctl restart 0github-gateway`.
At shutdown, the gateway cancels maintenance and request-started re-seals
and starts no more of them. These tasks and in-flight HTTP requests share
one 30-second shutdown deadline.
