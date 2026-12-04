# Deployment & Operations Guide

This guide covers every supported way to run **MikroTik NMS** — Docker Compose, production Docker images, Kubernetes, and native LXC / bare-metal — plus continuous deployment, configuration, backups, upgrades, and a security hardening checklist.

The stack is two services:

```
                 ┌──────────────────────────────────────────┐
   browser ────► │  frontend  (Next.js standalone, :3000)    │
                 └──────────────────┬───────────────────────┘
                                    │  REST + WebSocket
                 ┌──────────────────▼───────────────────────┐
                 │  backend  (Go, chi, :8080)                │
                 │   • SQLite (WAL) at MIKROTIK_NMS_DB_PATH  │
                 │   • RouterOS API pollers                  │
   exporters ──► │   • flow collector (optional, udp/2055)   │
   (NetFlow /    └───────────────────────────────────────────┘
    IPFIX / sFlow)
```

The backend owns all state in a single SQLite file. There is **no external database**.

---

## 1. Prerequisites

| Target | Needs |
|---|---|
| Docker Compose | Docker Engine + Compose v2 (`docker compose`) |
| Production Docker | A container runtime that can pull from `ghcr.io` |
| Kubernetes | A cluster with a default `StorageClass` (for the PVC) and an ingress controller (manifests assume the NGINX ingress) |
| LXC / bare-metal | Debian 13 (trixie) container or VM, run as root. The installer pulls Go, Node.js, and Caddy automatically |
| Development | Go 1.27.4+ (the toolchain `backend/go.mod` pins; an older `go` fetches it), Node.js 22+ |

Network: the backend must be able to reach your RouterOS devices on the API port (`8728` plaintext, `8729` TLS). MNDP discovery uses UDP `5678`. The optional **flow collector** works the other way round: routers and firewalls send NetFlow / IPFIX / sFlow to the backend on UDP `2055` (`MIKROTIK_NMS_FLOW_LISTEN`, off by default). The backend binds that port itself — HTTP reverse proxies (Caddy, an ingress) cannot carry UDP — and identifies each exporter by its **source IP**, so nothing between exporter and backend may SNAT it. Device-side setup is in [FLOW-EXPORT.md](FLOW-EXPORT.md).

---

## 2. Quick start (Docker Compose)

The fastest path. From a clone of the repo:

```bash
git clone https://github.com/c0de-ch/mikrotik-c0de.git
cd mikrotik-c0de

# Copy the example env file
cp .env.example .env

# Generate a real JWT secret (32+ random bytes) and write it into .env
JWT=$(openssl rand -hex 32)
sed -i "s/^JWT_SECRET=.*/JWT_SECRET=$JWT/" .env

# Build and start both services
docker compose up -d
```

Open **http://localhost:3000** and create the first admin account (the setup screen calls `POST /api/v1/auth/setup`, which only works while 0 users exist). The backend API is on **http://localhost:8080**.

`docker-compose.yml` reads a few **unprefixed** convenience names from `.env` and maps them onto the backend's `MIKROTIK_NMS_*` variables:

| `.env` name | Maps to | Notes |
|---|---|---|
| `JWT_SECRET` | `MIKROTIK_NMS_JWT_SECRET` | Required. Defaults to `change-me-in-production` if unset — **set it.** |
| `ENCRYPTION_KEY` | `MIKROTIK_NMS_ENCRYPTION_KEY` | **Required with `POLLERS=local`** (`openssl rand -hex 32`): the backend refuses to start without it. Keep it with your backups |
| `POLLERS` | `MIKROTIK_NMS_POLLERS` | Defaults to `local` (poll the devices). `off` = no device or UDP I/O at all — history only |
| `ALLOWED_TARGET_CIDRS` | `MIKROTIK_NMS_ALLOWED_TARGET_CIDRS` | **Required with `local`**: the subnet(s) the devices live in, comma-separated CIDRs. The backend refuses to start while it is empty and refuses every dial outside it (see [§7](#7-configuration-reference)) |
| `PROBE_CIDRS` | `MIKROTIK_NMS_PROBE_CIDRS` | Optional, empty = the default (host pings may go anywhere). Where the backend's own ICMP pings may go — see [§7](#7-configuration-reference) |
| `FLOW_LISTEN` | `MIKROTIK_NMS_FLOW_LISTEN` | Optional, empty = flow collector off. Set `:2055` **and** uncomment the `- "2055:2055/udp"` port mapping of the backend. Exporters are identified by their UDP source IP. Rootful Docker, default iptables: kept, nothing else to do. Rootful with `"iptables": false` (userland proxy for all traffic): use `network_mode: host` for the backend, and delete its `sysctls:` key (Docker refuses a net.* sysctl in the host's network namespace; see "Host pings need ping sockets" in [§5](#5-lxc--bare-metal)). Rootless Docker: `network_mode: host` does **not** reach the real host — keep the port mapping and set `DOCKERD_ROOTLESS_ROOTLESSKIT_PORT_DRIVER=slirp4netns` in the rootless daemon's environment (`~/.config/systemd/user/docker.service.d/override.conf`, then restart the user service), or use the pasta network driver with the implicit port driver. Check that the exporter's real IP, not the Docker gateway, appears under `unknown_senders` or `exporters` in `/api/v1/flows/status` |

> The frontend's `NEXT_PUBLIC_API_URL` / `NEXT_PUBLIC_WS_URL` are **baked into the JS bundle at build time**. The default Compose values point at `http://backend:8080` / `ws://backend:8080` (the in-network service name). If you put a reverse proxy in front, change these in `docker-compose.yml` and rebuild the frontend image.

A development variant, [`docker-compose.dev.yml`](../docker-compose.dev.yml), bind-mounts the source and uses a throwaway `dev-secret-change-me` JWT — do not use it in production.

---

## 3. Production Docker

Pre-built multi-arch images (`linux/amd64`, `linux/arm64`) are published to GHCR by [`.github/workflows/docker.yml`](../.github/workflows/docker.yml) on push to `main`/`master` and on `v*` tags:

| Image | Registry path |
|---|---|
| Backend | `ghcr.io/c0de-ch/mikrotik-nms/backend` |
| Frontend | `ghcr.io/c0de-ch/mikrotik-nms/frontend` |

> The image path is derived from `ghcr.io/${{ github.repository }}/{backend,frontend}` in the workflow. If you fork, your images live under your fork's path; the upstream K8s manifests reference `ghcr.io/c0de-ch/mikrotik-nms/...`, so adjust accordingly.

Tags applied: `latest` (default branch only), `vX.Y.Z` + `vX.Y` (semver tags), and `sha-<short>` (every push). How the workflow builds and tags the images, how GHCR package ownership and visibility work, and what to do when a push is denied are covered in [CI-CD.md](CI-CD.md).

| Service | Container port | Volume | Healthcheck |
|---|---|---|---|
| backend | `8080` (+ `2055/udp` when the flow collector is on) | `/data` (SQLite DB lives here) | `wget --spider http://localhost:8080/api/v1/health`, every 30s |
| frontend | `3000` | — | none in Compose; `depends_on: backend healthy` |

The backend Dockerfile produces a static `CGO_ENABLED=0` binary on `alpine:3.21`. The frontend Dockerfile builds the Next.js **standalone** output and runs `node server.js`.

---

## 4. Kubernetes

Manifests live in [`deploy/k8s/`](../deploy/k8s/):

```
namespace.yaml   configmap.yaml   secret.yaml   pvc.yaml
deployment.yaml  service.yaml     ingress.yaml
```

**Edit these two first:**

1. **`secret.yaml`** — set `MIKROTIK_NMS_JWT_SECRET` and `MIKROTIK_NMS_ENCRYPTION_KEY` (the backend refuses to start with polling on and no encryption key).
2. **`ingress.yaml`** — change the `host: nms.example.com` rule to your domain and wire up TLS. The ingress routes `/api` → backend `:8080` and `/` → frontend `:3000`, with the NGINX annotations needed for WebSocket upgrades and long-lived connections (`proxy-read-timeout: 3600`).

Apply (namespace first, then the rest):

```bash
kubectl apply -f deploy/k8s/namespace.yaml
kubectl apply -f deploy/k8s/
```

Key facts:

- The backend `Deployment` is **fixed at `replicas: 1`** — SQLite has a single writer. Do **not** scale it.
- Non-secret config (intervals, ports, RouterOS defaults) is in `configmap.yaml`; secrets in `secret.yaml`. Both are mounted via `envFrom`.
- **Set `MIKROTIK_NMS_ALLOWED_TARGET_CIDRS` in `configmap.yaml` before applying.** The ConfigMap ships `MIKROTIK_NMS_POLLERS: "local"` with an empty allow-list, and the backend refuses to start until the list names the subnet(s) the devices live in (the pods must be able to reach them — see [§7](#7-configuration-reference)).
- Persistence: a **1 GiB `ReadWriteOnce` PVC** (`mikrotik-nms-data`) is mounted at `/data`; the DB path is `/data/mikrotik-nms.db`.
- Liveness and readiness probes hit `GET /api/v1/health`.
- **Flow collector (optional, off by default).** Uncomment `MIKROTIK_NMS_FLOW_LISTEN: ":2055"` in `configmap.yaml` and apply [`optional/flow-service.yaml`](../deploy/k8s/optional/flow-service.yaml) explicitly (`kubectl apply -f deploy/k8s/` does not recurse into `optional/`). It is a UDP `LoadBalancer` (MetalLB or a cloud LB) with **`externalTrafficPolicy: Local`**: the default `Cluster` policy SNATs every datagram to a node IP and all exporters collapse into one unknown sender. Point exporters at the Service's external IP, port 2055/udp. With a `NodePort` instead, the port is in 30000–32767. Don't use an ingress controller's `udp-services` map (it SNATs too). The backend stays at `replicas: 1`, so there is exactly one collector.
- The frontend `Deployment` sets `NEXT_PUBLIC_*` as runtime env — but because these are inlined at **build** time, the values only take effect if the image was built with them. To change the browser-facing URLs you must rebuild the frontend image, not just edit the manifest.

---

## 5. LXC / bare-metal

For a Debian 13 LXC or VM, [`deploy/lxc/install.sh`](../deploy/lxc/install.sh) installs Go, Node.js, and Caddy, builds both services, and registers them as systemd units behind a Caddy reverse proxy. Run it as root from a repo checkout:

```bash
sudo ./deploy/lxc/install.sh --hostname nms.example.com
```

What lands on disk:

| Path | Contents |
|---|---|
| `/opt/mikrotik-nms/bin/mikrotik-nms` | Backend binary |
| `/opt/mikrotik-nms/frontend/` | Next.js standalone server + assets |
| `/var/lib/mikrotik-nms/mikrotik-nms.db` | SQLite database |
| `/etc/mikrotik-nms/env` | Environment file (auto-generates a random JWT secret + encryption key on first run) |
| `/etc/systemd/system/mikrotik-nms-{backend,frontend}.service` | Hardened systemd units |
| `/etc/caddy/Caddyfile` | Reverse proxy config |

Both services run as the unprivileged `mikrotik-nms` user under a strict systemd hardening matrix (`NoNewPrivileges`, `ProtectSystem=strict`, `SystemCallFilter=@system-service`, etc.). The backend binds `127.0.0.1:8080` and, when the flow collector is enabled, `:2055/udp` on all addresses (Caddy only proxies HTTP, so exporters talk to the backend directly); the frontend binds `127.0.0.1:3000`, and Caddy fronts both.

**Device polling fence.** The installer writes `MIKROTIK_NMS_POLLERS=local` and `MIKROTIK_NMS_ALLOWED_TARGET_CIDRS=<the networks of the LXC's own addresses>` into `/etc/mikrotik-nms/env` on new installs, and appends the same two lines once to an existing env file that lacks them (so an upgraded production instance keeps polling); a line that is already there is never changed. Pass `--target-cidrs 192.0.2.0/24,198.51.100.0/24` when the devices live on other subnets than the LXC, or edit the env file and `systemctl restart mikrotik-nms-backend`. The backend refuses to start with polling on and an empty list, and refuses every dial outside it (see §7).

**Host pings need ping sockets.** Plain internet targets and client watches ping from the NMS host over unprivileged ICMP ping sockets, which the kernel allows only to the groups in `net.ipv4.ping_group_range` (IPv4 and IPv6 alike). The installer first checks whether the service user may open one; if not, it writes `/etc/sysctl.d/60-mikrotik-nms-ping.conf` with a range that includes the service's group (never narrower than the current one) and applies it with `systemd-sysctl` (or `/proc`) — no restart needed. A failure is only a warning: the backend then records "not permitted" samples that name the fix, the Connectivity page shows a notice, and `GET /api/v1/connectivity/prober` says `not_permitted`; nothing falls back to a device. Check it after a deploy (and set a target back to a router if the host cannot reach it). Compose and K8s set the sysctl on the backend container (`sysctls` / Pod `securityContext.sysctls`, a namespaced "safe" sysctl). With `network_mode: host`, delete the backend's `sysctls:` key — Docker refuses to start a container with a net.* sysctl in the host's network namespace — and check that the host's own `net.ipv4.ping_group_range` includes gid 0, the image's group (most distributions allow every group, `0 2147483647`).

**Flow collector.** The installer writes `# MIKROTIK_NMS_FLOW_LISTEN=:2055` **commented out** into `/etc/mikrotik-nms/env` — on new installs and, if the key is missing, on existing ones — and never changes a line that is already there. To turn it on, uncomment the line, `systemctl restart mikrotik-nms-backend`, and check `ss -lunp | grep ':2055 '`. The LXC's address must be stable (DHCP reservation or static IP), because exporters target a literal IP. Details, including an optional nftables allow-list, are in [`deploy/lxc/README.md`](../deploy/lxc/README.md#flow-collector-netflow--ipfix--sflow).

### TLS options

| Flag | Behaviour |
|---|---|
| *(default, with `--hostname`)* | Automatic **Let's Encrypt** cert. Needs ports 80+443 reachable from the internet and public DNS for the hostname. |
| `--tls-internal` | Caddy issues a **self-signed** cert from its local CA. Requires `--hostname`. Good for internal-only hostnames with no public DNS. |
| `--no-tls` | Plain **HTTP on :80**. Use behind another reverse proxy or on a trusted LAN. |

If neither `--hostname` nor `--public-url` is given, the installer falls back to the LXC's primary IPv4 over plain HTTP.

The installer is **idempotent** — re-run it after `git pull` to rebuild and restart. `--skip-deps` skips the apt packages, Node.js and Caddy; Go is still replaced whenever `/usr/local/go` is not the version `backend/go.mod` pins (sha256-checked), and the backend builds with `GOTOOLCHAIN=local`, so it never downloads a toolchain. Operations:

```bash
systemctl status mikrotik-nms-backend mikrotik-nms-frontend caddy
journalctl -u mikrotik-nms-backend -f
systemctl restart mikrotik-nms-backend          # after editing /etc/mikrotik-nms/env
```

> Editing `NEXT_PUBLIC_API_URL` / `NEXT_PUBLIC_WS_URL` requires re-running `install.sh` (a frontend rebuild), not just a restart.

A one-shot Proxmox API bootstrap ([`deploy/lxc/proxmox-create.sh`](../deploy/lxc/proxmox-create.sh)) and full operational notes are in [`deploy/lxc/README.md`](../deploy/lxc/README.md).

---

## 6. Continuous deployment

Two independent paths ship in the box. **Pick one.** (The Actions-side details of the runner path — triggers, the `DEPLOY_ON_PUSH` switch, what happens with no runner online — are in [CI-CD.md §6](CI-CD.md#6-deploy-to-lxc-deploy-lxcyml).)

| Path | What it is | Use when… |
|---|---|---|
| **HMAC webhook agent** ([`deploy/webhook-agent/`](../deploy/webhook-agent/)) | A tiny Go daemon (`backend/cmd/deploy-agent`) that verifies signed GitHub `push` events and runs a configurable deploy command. | You want the smallest attack surface and no Actions runtime. GitHub holds only an HMAC secret; SSH keys / Proxmox tokens never leave your network. |
| **Self-hosted Actions runner** ([`deploy/lxc/runner-install.sh`](../deploy/lxc/runner-install.sh) + [`.github/workflows/deploy-lxc.yml`](../.github/workflows/deploy-lxc.yml)) | A private GitHub Actions runner inside the LXC; the workflow deploys on push to `main` and via `workflow_dispatch`. | You want the full Actions UX — logs in the Actions tab, a dispatch button, ref selection, job timeouts. |

### HMAC webhook agent

The daemon verifies `X-Hub-Signature-256` with a constant-time compare, caps the body at 5 MiB, de-dupes via `X-GitHub-Delivery`, and only acts on `push` events whose `repository.full_name` matches `ALLOWED_REPO` and whose `ref` matches `ALLOWED_REF` (default `refs/heads/main`). Deploys are serialized by a mutex and killed after `DEPLOY_TIMEOUT` (default 30m).

```bash
sudo ./deploy/webhook-agent/install.sh
sudo $EDITOR /etc/mikrotik-nms-deploy-agent/env    # set ALLOWED_REPO, note WEBHOOK_SECRET
sudo $EDITOR /etc/mikrotik-nms-deploy-agent/run.sh # set LXC_HOST / BRANCH
sudo systemctl start mikrotik-nms-deploy-agent
```

| Env var | Purpose | Default |
|---|---|---|
| `WEBHOOK_SECRET` | HMAC secret shared with the GitHub webbook (`openssl rand -hex 32`) | — (required) |
| `ALLOWED_REPO` | `owner/repo` allowed to trigger deploys | — (required) |
| `DEPLOY_COMMAND` | Shell command run via `/bin/sh -c` on accepted push | — (required) |
| `LISTEN` | Listen address | `127.0.0.1:9000` |
| `ALLOWED_REF` | Git ref to react to | `refs/heads/main` |
| `DEPLOY_TIMEOUT` | Max deploy wall-clock | `30m` |

The agent listens on loopback by default and expects you to terminate TLS upstream (Tailscale Funnel, Cloudflare Tunnel, Caddy, or WireGuard) before exposing `/webhook` to GitHub. The README covers each option, including a self-hosted WireGuard relay.

### Self-hosted Actions runner

Run the main `install.sh` **first** (the runner restarts those systemd units), then:

```bash
sudo /opt/src/mikrotik-c0de/deploy/lxc/runner-install.sh \
    --repo c0de-ch/mikrotik-c0de \
    --token AAA...registration-token...
```

This registers a runner labelled `self-hosted,linux,mikrotik-nms`, installs the deploy wrapper at `/usr/local/sbin/mikrotik-nms-deploy`, and adds a **narrow sudoers grant** (`/etc/sudoers.d/mikrotik-nms-runner`) letting `gh-runner` run only that one wrapper, NOPASSWD, no env passthrough. The wrapper ([`runner-deploy.sh`](../deploy/lxc/runner-deploy.sh)) validates that the workspace is under an allowed runner root and contains `backend/go.mod`, `frontend/package.json`, and the install script before calling `install.sh --skip-deps --source $WORKSPACE`, then asserts the three units are active and `/api/v1/health` returns 200. Set repo variable `DEPLOY_ON_PUSH=false` to disable the auto-on-push trigger while keeping `workflow_dispatch`.

---

## 7. Configuration reference

The backend is configured **entirely** via `MIKROTIK_NMS_*` environment variables, parsed in [`backend/internal/config/config.go`](../backend/internal/config/config.go). Only `MIKROTIK_NMS_JWT_SECRET` is required; the process exits if it is empty.

| Variable | Purpose | Default | Required? |
|---|---|---|---|
| `MIKROTIK_NMS_JWT_SECRET` | Secret used to sign JWTs (32+ chars recommended) | — | **Yes** |
| `MIKROTIK_NMS_LISTEN` | Backend bind address | `:8080` | No |
| `MIKROTIK_NMS_DB_PATH` | SQLite database file path | `mikrotik-nms.db` | No |
| `MIKROTIK_NMS_ENCRYPTION_KEY` | Key for encrypting device passwords at rest (AES-256-GCM). Any non-empty value works; 32+ random bytes recommended (`openssl rand -hex 32`). **Required with `MIKROTIK_NMS_POLLERS=local`:** the process refuses to start without it, and a password that cannot be encrypted is refused, never stored in plaintext. Existing plaintext rows are encrypted on startup. **Back the key up** — a password that cannot be decrypted (wrong or lost key) is reported at startup, the device is not logged in to, and its password has to be entered again | — | With `local` |
| `MIKROTIK_NMS_DEV_PLAINTEXT_SECRETS` | **Development only:** `1` stores device passwords unencrypted when no key is set. Refused together with `MIKROTIK_NMS_POLLERS=local` | `false` | No |
| `MIKROTIK_NMS_POLLERS` | `local` = this backend polls the devices. `off` = **no device or UDP I/O at all**: no RouterOS dials from any poller or on-demand action, and the flow collector stays off even when `MIKROTIK_NMS_FLOW_LISTEN` is set; the central jobs (the hourly rollups, retention, the topology pass) still run, so a copied database keeps showing its history. The code default is `off`, so a dev checkout can never poll a production fleet by accident — every installer, Compose and K8s example sets `local` explicitly. The UI shows a banner on an instance that is off | `off` | No |
| `MIKROTIK_NMS_ALLOWED_TARGET_CIDRS` | Comma-separated CIDRs (a bare address counts as `/32` or `/128`) the backend may dial — the management subnet(s) the devices live in, e.g. `192.0.2.0/24,2001:db8::/48`. Every device dial — pollers, the add-device connection test, MNDP/subnet discovery, run-now ping/traceroute/speed tests, firmware jobs — is refused outside it (API: `403`; `503` while polling is off); a hostname is checked on every address it resolves to. **Required with `MIKROTIK_NMS_POLLERS=local`:** the process refuses to start while it is empty, and an invalid entry is a startup error, never a silent skip | — | With `local` |
| `MIKROTIK_NMS_PROBE_CIDRS` | Comma-separated CIDRs the NMS host's **own** ICMP pings (plain internet targets, client watches) and host traceroutes may go to, checked after name resolution. Not the device fence: `MIKROTIK_NMS_ALLOWED_TARGET_CIDRS` would refuse every internet target. Outside it a run-now answers `403` and a scheduled probe records an error sample; nothing is pinged while polling is off. An invalid entry, or a value that names no prefix, is a startup error | `0.0.0.0/0,::/0` | No |
| `MIKROTIK_NMS_ALLOWED_ORIGINS` | Comma-separated CORS / WebSocket origin allow-list (e.g. `https://nms.example.com`). Unset = reflect any origin (logs a warning) | — | No |
| `MIKROTIK_NMS_TRUSTED_PROXIES` | Comma-separated addresses/CIDRs of the reverse proxies whose `X-Forwarded-For` names the real client (used for the login rate limit: 10 attempts per minute per client). Forwarding headers from anyone else are ignored, so a client cannot pick its own address. The default fits a proxy on the same host (the LXC's Caddy). Behind an ingress controller or a proxy in another container, set it to that proxy's address range — otherwise all users share the proxy's address and its login budget. An invalid entry is a startup error | `127.0.0.0/8,::1/128` | Behind a non-local proxy |
| `MIKROTIK_NMS_HEALTH_INTERVAL` | Liveness ping cadence | `30s` | No |
| `MIKROTIK_NMS_TOPOLOGY_INTERVAL` | **Floor** of each device's `/ip/neighbor` and default-route reads (they run on the device's class cadence when slower), and the link-graph rebuild cadence Setting the variable **fixes** the value (the Settings field is then read-only); leave it unset to manage it on the Settings page (`topology_interval`), where a change applies within seconds. | `60s` | No |
| `MIKROTIK_NMS_FIRMWARE_INTERVAL` | Max age of MikroTik's release feed (fetched by the NMS; devices are never asked to check) | `24h` | No |
| `MIKROTIK_NMS_NETWORK_HEALTH_INTERVAL` | **Floor** of each device's bridge/STP, bridge-VLAN and log reads (class cadence when slower), and the port-state scan / stale-row prune cadence Setting the variable **fixes** the value (the Settings field is then read-only); leave it unset to manage it on the Settings page (`network_health_interval`), where a change applies within seconds. | `60s` | No |
| `MIKROTIK_NMS_RETENTION_INTERVAL` | Cleanup sweep cadence | `1h` | No |
| `MIKROTIK_NMS_RETENTION_DAYS` | Retention window for samples / events Setting the variable **fixes** the value (the Settings field is then read-only); leave it unset to manage it on the Settings page (`retention_days`), where a change applies within seconds. | `7` | No |
| `MIKROTIK_NMS_DEFAULT_ROS_PORT` | Default RouterOS API port | `8728` | No |
| `MIKROTIK_NMS_DEFAULT_ROS_TLS` | Default new devices to API-TLS (`8729`) | `false` | No |
| `MIKROTIK_NMS_FLOW_LISTEN` | Flow collector UDP bind address(es), comma-separated (e.g. `:2055`, `0.0.0.0:2055`, `:2055,:6343`). `:2055` is dual-stack. Invalid entries are logged and skipped. Empty = collector off | — (off) | No |
| `MIKROTIK_NMS_FLOW_CAPTURE_DIR` | **Development only:** write the first 20 raw datagrams per exporter to this directory (replay them with `go run ./cmd/flowreplay -dir …`) | — (off) | No |

Frontend (build-time only, inlined into the bundle):

| Variable | Purpose | Default |
|---|---|---|
| `NEXT_PUBLIC_API_URL` | Backend API URL the browser uses | `http://localhost:8080` |
| `NEXT_PUBLIC_WS_URL` | Backend WebSocket URL the browser uses | `ws://localhost:8080` |

### Polling intervals are floors

Every device is read on the cadence of its **CPU class**, probed from `/system/resource` (C1: MIPS or ≤ 128 MiB; C2: small ARM; C3: arm64/x86 with 2+ cores; an unprobed device counts as C1). The interval settings and env vars that once set one cadence for the whole fleet are now **floors**: a device runs at `max(its class cadence, the floor)`, so raising a setting still slows every device down, but no setting reads a device faster than its class allows. The pairs are:

| Read | C3 / C2 / C1 cadence | Floor |
|---|---|---|
| Interface counters (Tier 0) | 15 s / 30 s / 60 s | `port_stats_interval` |
| Ethernet / switch counters (4a) | 5 min | `port_stats_interval` |
| Bridge FDB (3b) | 5 / 10 / 15 min | `port_hosts_interval` |
| Bond / VLAN / PPPoE stacking (3c) | 5 / 15 / 15 min | `port_hosts_interval` |
| Neighbors (3d) | 2 / 2 / 5 min | `MIKROTIK_NMS_TOPOLOGY_INTERVAL` |
| Default routes (3e) | 60 s / 5 / 5 min | `MIKROTIK_NMS_TOPOLOGY_INTERVAL` |
| Bridge ports + STP (2a–2c), log buffer | 2 / 2 / 5 min | `MIKROTIK_NMS_NETWORK_HEALTH_INTERVAL` |
| Bridge VLAN table (3a) | 5 / 5 / 15 min | `MIKROTIK_NMS_NETWORK_HEALTH_INTERVAL` |
| Wifi registration tables (5c) | 30 s / 60 s / 5 min | `wifi_interval` |
| ARP (5a) | 5 / 30 / 30 min | `client_discovery_interval` |
| DHCP leases (5b) | 5 min, C3 only | `client_discovery_interval` |
| Resource + class probe (6) | 60 min | `info_interval` |

Each kind of read on a device runs on fixed slots: one period apart, the period being the interval stretched by up to ±10 % by a per-device phase, so a fleet spreads out instead of polling in lockstep while a device's own reads keep their places among each other for as long as the NMS runs — a read that starts a few seconds late, or takes long, does not move the next one. After a restart — and for a newly added device — a device's reads start in groups instead of all at once, and those places stay: counters, inventory, log, ethernet, wifi and ARP/DHCP at once, bridge ports, neighbors and routes after 100 s, FDB, bridge VLANs and stacking after 200 s, the post-poll CPU sample after 4 min (never more than half the read's interval); on a weak switch no minute holds reads of two groups. After a pause or an outage the reads whose results age — neighbors, routes, the FDB and the ethernet facts — and the hygiene audit run at once, the others at their next slot; the device page's next reads show it. On a device's page an admin can switch it to the **light** profile (the C1 cadences), override its class with a gentler one, or **pause** polling for 1–168 hours: during a pause only the liveness ping runs, nothing derived from the device ages (links stay up, rows are not pruned), and its charts show the time as a gap. The liveness ping (`MIKROTIK_NMS_HEALTH_INTERVAL`), firmware checks, connectivity probes and speed tests keep their fleet-wide cadences.

### API sessions: deadlines and reconnects

The backend keeps one API session per device and bounds every step of it (none of this is configurable):

| Step | Bound |
|---|---|
| TCP connect | 5 s (TCP keep-alive every 15 s on an open session) |
| TLS handshake (API-TLS only) | 10 s; 15 s on a C1 device |
| Login | 10 s |
| One command, **including its wait** for the session behind other commands | 10 s; 15 s on a C1 device; 30 s for the table dumps whose size the network sets (bridge FDB, log buffer, ARP, DHCP leases, registration tables, bridge VLAN table, the default-route query, ethernet counters, `/ping`) |
| Speed tests, traceroutes, firmware jobs | their own longer limits, on a separate one-off session |

A command that passes its deadline while it is on the wire ends the session (the reply could arrive later and be read as the next command's); so does a `!fatal`, a malformed reply, or a reply over the caps — one word of 1 MiB, 32 MiB or 50,000 rows per command. The session is then redialled, at most once per 15 s. A command that runs out of time while still *waiting* for the session fails on its own and leaves the session alone.

When a dial fails the device is retried after 15 s, 30 s, 1 min … up to 10 min (each ±20 %); a refused login or a certificate that is not the pinned one goes straight to 10 min. The wait ends at once when the device is edited, and when the liveness check sees its API port answer again after it was down — so a device the liveness check saw go down is polled again within seconds of answering, while a wrong password costs a device one login attempt (and one line in its log) every ten minutes, not every poll.

### Restart required vs. runtime-tunable

- **Env-var pollers (restart required):** every `MIKROTIK_NMS_*` interval above (`HEALTH`, `TOPOLOGY`, `FIRMWARE`, `NETWORK_HEALTH`, `RETENTION`) is read once at startup, and so are the flow collector's `MIKROTIK_NMS_FLOW_LISTEN`, the polling fence (`MIKROTIK_NMS_POLLERS`, `MIKROTIK_NMS_ALLOWED_TARGET_CIDRS`) and the host pings' `MIKROTIK_NMS_PROBE_CIDRS`. Changing them means editing the env/ConfigMap/Secret and restarting the backend.
- **Runtime-tunable via the Settings page (no restart):** settings stored in the `app_settings` table are picked up on the next poll cycle. These include the WiFi-tracking interval (`wifi_interval`), the client-discovery interval (`client_discovery_interval`), the Kea DHCP Control Agent URL, the OPNsense lease integration (`opnsense_*`), DNS resolvers for client lookups, the offline threshold (`offline_threshold_seconds`), the heavy info-refresh interval (`info_interval`), the TCN storm threshold (`tcn_storm_threshold`), the port-monitoring filter/thresholds (`port_monitor_*`), the traffic-analytics intervals and retention (`port_stats_*`, `port_hosts_*`), and the flow collector's knobs (`flow_*`: top-N per minute/hour, row cap, retention `flow_1m_days` / `flow_1h_days`, per-exporter rate limit, auto-accept of routers (off by default), internal/external prefixes, PTR lookups, advertised collector address — re-read within 30 s). Admins edit them on the **Settings** page; nothing in `.env` controls them.

---

## 8. TLS & secrets

- **Generate a real JWT secret:** `openssl rand -hex 32`. Set it via `JWT_SECRET` (Compose), `secret.yaml` (K8s), or the auto-generated `/etc/mikrotik-nms/env` (LXC). If the backend starts with the placeholder, rotate it — changing it invalidates all existing tokens (users must log in again).
- **TLS termination:** the Go backend speaks plain HTTP. Put TLS at the edge — Caddy (LXC, automatic Let's Encrypt or `tls internal`), the Kubernetes ingress, or your own reverse proxy. The LXC Caddyfile already sets HSTS, `X-Content-Type-Options: nosniff`, and a `Referrer-Policy`.
- **Device credentials:** stored in the `devices.password_enc` SQLite column. See the limitation in [§10](#10-security-hardening-checklist).
- **Devices on API-TLS (`api-ssl`, port 8729) are pinned.** A RouterOS certificate is self-signed, so no CA says whose it is: an admin pastes the certificate's SHA-256 fingerprint into the device (add-device form, or the device page → **Connection**) and the NMS compares the certificate presented in every TLS handshake with it — before any user name or password is sent. Read the fingerprint **on the device**: `/ip service print where name=api-ssl` names the certificate, `/certificate print detail where name=<it>` prints `fingerprint=…`; upper case and colon-separated bytes are accepted. There is no trust on first use and no "skip verification" switch (`MIKROTIK_NMS_ROS_TLS_VERIFY` is gone; a warning is logged if it is still set):
  - **no pin** — the device is not contacted over the API at all (only the liveness check). It shows **TLS pin missing** on the Devices page, and startup logs how many such devices there are. Devices that used API-TLS before this version are in that state until their fingerprint is entered;
  - **another certificate** — the handshake is aborted, the login withheld, and the `tls_pin_mismatch` alert fires ([runbook](RUNBOOKS.md#tls_pin_mismatch)).

  Devices on the plain API (port 8728, the default) are unaffected. The api-ssl service must have a certificate assigned: without one RouterOS offers only anonymous cipher suites, which the NMS does not speak.
- **Deploy secrets** (HMAC secret, SSH keys, Proxmox tokens) stay on the agent/runner host and never transit GitHub.

### Locked out: nobody can log in

The setup screen works only while there is no account, and a password reset by mail needs a working mail relay. When neither helps — the password is lost, the only admin's name is not known — the backend's binary resets a login itself, from the host or the pod that holds the database:

```bash
mikrotik-nms reset-login [-db FILE] USERNAME
```

It gives the account `USERNAME` a new, **generated** password and ends its sessions; an account of that name that does not exist is created as an **admin**. An existing account keeps its role. The password is printed once, to the terminal the command was run in, and stored only as its hash; the reset is written to the audit log (`login_reset`). `FILE` is the database, by default `$MIKROTIK_NMS_DB_PATH`. It runs beside the running server — no restart — and never creates a database: a mistyped path is an error.

```bash
# LXC / bare-metal: as the service's user
sudo -u mikrotik-nms /opt/mikrotik-nms/bin/mikrotik-nms reset-login \
  -db /var/lib/mikrotik-nms/mikrotik-nms.db admin@example.org

# Docker Compose
docker compose exec backend mikrotik-nms reset-login admin@example.org

# Kubernetes (the chart's pod; the database path comes from its environment)
kubectl -n mikrotik-nms exec deploy/mikrotik-nms -c backend -- mikrotik-nms reset-login admin@example.org
```

Whoever can run it can already write the database file, so it is no new way in. Accounts are each instance's own: a reset on an edge does not change the account on its central, nor the other way round.

---

## 9. SQLite backup, restore & migrations

The entire application state is one SQLite file (plus WAL/SHM sidecars).

| Deploy path | DB location |
|---|---|
| Docker Compose / production Docker | `mikrotik-data` named volume → `/data/mikrotik-nms.db` in the backend container |
| Kubernetes | `mikrotik-nms-data` PVC → `/data/mikrotik-nms.db` |
| LXC / bare-metal | `/var/lib/mikrotik-nms/mikrotik-nms.db` |

### Backup (online-safe)

Use SQLite's `.backup`, which is consistent even while the backend is running in WAL mode:

```bash
# LXC / bare-metal
sqlite3 /var/lib/mikrotik-nms/mikrotik-nms.db ".backup '/root/nms-$(date +%F).db'"

# Docker Compose (sqlite3 ships in the alpine backend image)
docker compose exec backend \
  sqlite3 /data/mikrotik-nms.db ".backup '/data/nms-$(date +%F).db'"

# Kubernetes
kubectl -n mikrotik-nms exec deploy/mikrotik-nms-backend -- \
  sqlite3 /data/mikrotik-nms.db ".backup '/data/nms-backup.db'"
```

Copy the resulting file off-box (`docker cp`, `kubectl cp`, `scp`).

Flow history (`flow_1m`, `flow_1h` and their `_meta` tables) lives in the same file and is part of a `.backup`. The JSON full backup on the Settings page (`GET /api/v1/admin/backup`) only carries the flow *configuration* (`flow_exporters`, `flow_exporter_ifaces`, `flow_points`), never the flow facts.

### Restore

Stop the backend, replace the DB file (and remove stale `-wal` / `-shm` sidecars), then start:

```bash
systemctl stop mikrotik-nms-backend
cp /root/nms-2026-05-28.db /var/lib/mikrotik-nms/mikrotik-nms.db
rm -f /var/lib/mikrotik-nms/mikrotik-nms.db-wal /var/lib/mikrotik-nms/mikrotik-nms.db-shm
chown mikrotik-nms:mikrotik-nms /var/lib/mikrotik-nms/mikrotik-nms.db
systemctl start mikrotik-nms-backend
```

### Migrations

Schema migrations (`001_init.sql` … `022_flows.sql`) are **embedded in the binary** and applied automatically with **goose** (`goose.Up`) on every startup. Upgrading is just: deploy the new image/binary and restart — the backend brings the schema forward. Migrations are forward-only; **take a backup before upgrading** so you can roll back by restoring the file if needed.

---

## 10. Security hardening checklist

MikroTik NMS is read-only monitoring intended for a trusted network. Most of the original hardening gaps are now addressed in the application; the items below note what to **configure** for a locked-down deployment.

**Now enforced by the app:**

- [x] **Device passwords encrypted at rest** with AES-256-GCM, always: a polling instance does not start without `MIKROTIK_NMS_ENCRYPTION_KEY`, and a password that cannot be encrypted is refused instead of stored in plaintext (existing plaintext rows are encrypted on startup). There are no default RouterOS credentials in the environment any more.
- [x] **Backups/exports no longer leak cleartext passwords** — with a key, the export contains ciphertext; without one, `password_enc` is blanked.
- [x] **Auth endpoints are rate-limited** (per-IP, 10/min) against brute force.
- [x] **First-run setup is race-safe** (atomic insert-if-empty).
- [x] **Security headers** (`X-Frame-Options: DENY`, `X-Content-Type-Options: nosniff`, `Referrer-Policy`, `CSP: frame-ancestors 'none'`) are set by both the backend and the Next.js frontend.
- [x] **WebSocket token is redacted** from access logs.

**Configure for production:**

- [ ] **Set `MIKROTIK_NMS_ALLOWED_ORIGINS`** to your frontend origin(s). Until you do, CORS reflects any origin and the WebSocket accepts any origin (a startup warning is logged). Setting it enforces a strict allow-list for both. *(HIGH)*
- [ ] **Back up `MIKROTIK_NMS_ENCRYPTION_KEY`** with (but not inside) your database backups: a lost key means every device password has to be entered again. *(HIGH)*
- [ ] **Terminate TLS at the proxy.** *(MEDIUM)*
- [ ] **Devices on API-TLS need their certificate fingerprint** (Devices page → the device → Connection). The NMS logs in to a TLS device only when it presents the pinned certificate; a TLS device without a pin is not polled and shows "TLS pin missing". After an upgrade from a version without pins, the startup log counts those devices. See [§8](#8-tls--secrets). *(HIGH for TLS devices)*
- [ ] **Treat backup files as secrets.** Even with redaction/encryption they contain inventory and bcrypt user hashes; store them encrypted and restrict distribution. *(MEDIUM)*
- [ ] **If the flow collector is on, restrict UDP 2055 to your exporters** (host firewall, LB `loadBalancerSourceRanges`, or an nftables allow-list — see [`deploy/lxc/README.md`](../deploy/lxc/README.md#flow-collector-netflow--ipfix--sflow)). Flow export is unauthenticated UDP: the collector already drops unknown senders before decoding them and rate-limits each exporter, but an on-link spoofer can still inject false statistics. Per-host flow details (who talked to whom) are visible to **every logged-in user**, like the Clients page. *(LOW)*

**Known residual gap (tracked in [../IMPROVEMENTS.md](../IMPROVEMENTS.md)):** the frontend still keeps tokens in `localStorage` (XSS-readable). The short-lived access token and `SameSite=Strict` httpOnly refresh cookie limit the blast radius; a strict CSP at your proxy and same-origin hosting are the recommended mitigations until tokens move out of JS reach.

Other confirmed-good properties: the device password field carries a `json:"-"` tag and is not serialized in `GET /devices`; the systemd units apply a strong hardening matrix; the deploy paths use constant-time HMAC verification and a narrowly-scoped sudoers grant.
