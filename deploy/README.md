# Deploying 0github

One Linux host runs `zg_kv` and the gateway side by side. Only the gateway
is reachable, through a TLS proxy:

```
internet ──TLS──> Caddy :443 ──> 0github-gateway 127.0.0.1:8080 ──> zg_kv 127.0.0.1:7600
```

`zg_kv` must stay on loopback: its API is unauthenticated, and anyone who
reaches it commits as the operator key. Run one gateway per stream. Its
per-repository locks and mirrors live in one process.

## Layout

| Path | Contents |
|---|---|
| `/opt/0github/` | `zg_kv` (0G Storage v2 release, checksum-verified) and `0github-gateway` |
| `/etc/0github/kv.toml` | `zg_kv` config, `listen = "127.0.0.1:7600"`, `data_dir = "/var/lib/0github/kv-data"` |
| `/etc/0github/operator.key` | the funded key that is the stream's writer and pays for packs (mode 600, owned by `0github`) |
| `/etc/0github/session.key` | `openssl rand -hex 32`, mode 600; web sessions survive restarts |
| `/etc/0github/gateway.env` | see below |
| `/var/lib/0github/` | `kv-data/` (replica, rebuilt from the layout if lost) and `cache/` (mirrors) |

`gateway.env`:

```
GIT_0G_STREAM=<stream id>
GIT_0G_KEY_FILE=/etc/0github/operator.key
GIT_0G_KV=127.0.0.1:7600
PUBLIC_URL=https://staging.example.org
```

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

To deploy a new gateway build: replace `/opt/0github/0github-gateway`, then
`systemctl restart 0github-gateway`.
