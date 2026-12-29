# Configuration, database, auth

Environment and runtime settings, the SQLite schema, users and secrets.

## Entrypoint

**`cmd/mikrotik-nms/main.go`** — entrypoint, wires config → DB → WebSocket hub → poller manager → HTTP server

## Configuration (`internal/config/`)

**`internal/config/`** — env-based configuration (`MIKROTIK_NMS_*` prefix), incl. the polling fence — `Pollers` (`MIKROTIK_NMS_POLLERS`: `local`|`off`, **code default `off` = no device or UDP I/O**) and `AllowedTargetCIDRs` (`MIKROTIK_NMS_ALLOWED_TARGET_CIDRS`: parsed `netip.Prefix` allow-list, **required with `local`**, invalid entries are startup errors) — `ProbeCIDRs` (`MIKROTIK_NMS_PROBE_CIDRS`: the host ICMP prober's allow-list, default `0.0.0.0/0,::/0`, invalid entries are startup errors — not the device fence) — `FlowListen` (`MIKROTIK_NMS_FLOW_LISTEN`: comma-separated UDP bind addresses, invalid entries logged + skipped, **empty = flow collector off**) and the dev-only `FlowCaptureDir`; `Devsched` (`MIKROTIK_NMS_DEVSCHED`: `off`|`on`), `Tenure` (`MIKROTIK_NMS_TENURE`: `off`|`enforce`) and `EdgeOutbox` (`MIKROTIK_NMS_EDGE_OUTBOX`: `off`|`on`, with `EdgeID` from `MIKROTIK_NMS_EDGE_ID`), all code default `off`, invalid values startup errors; the edge link's two ends — `CentralURL` + `EdgeToken` (`MIKROTIK_NMS_CENTRAL_URL`, `MIKROTIK_NMS_EDGE_TOKEN`: where an edge sends its outbox and the secret it shows; the URL without a path, and it needs the outbox on and a token of ≥ 32 characters) and `EdgeTokens` (`MIKROTIK_NMS_EDGE_TOKENS`: `edge=token,…` on central — the edges it takes records from; a malformed entry, a short token, an edge or a token named twice are startup errors) with `EdgeSeedFrom` (`MIKROTIK_NMS_EDGE_SEED`: the one of those edges whose database an instance that holds no devices takes as its own; not together with an outbox of its own); and `EdgeConfig` (`MIKROTIK_NMS_EDGE_CONFIG`: `local`|`central`, code default `local` — where an instance's devices and settings are decided; `central` needs `CentralURL` over https or on this host, a startup error otherwise)

## Runtime settings (`app_settings`)

App settings (`app_settings` table) are runtime-tunable via the **Settings** page; backend pollers that read from this table (wifi_interval, client_discovery_interval, connectivity_interval, connectivity_ping_count, speedtest_interval, traceroute_loss_threshold, kea_url, DNS servers, port_monitor_*, offline_threshold_seconds, info_interval, tcn_storm_threshold, port_stats_interval, port_hosts_interval, port_stats_1m_days, port_stats_1h_days, port_hosts_stale_days, and the flow collector's flow_top_n, flow_top_n_hourly, flow_max_rows_per_minute, flow_1m_days, flow_1h_days, flow_rate_limit_pps, flow_auto_accept_classes, flow_internal_prefixes, flow_external_prefixes, flow_resolve_ptr, flow_advertise_address — re-read on its 30 s reconcile or per request) pick up changes on the next cycle without a restart.

`topology_interval`, `network_health_interval` and `retention_days` are settings too (`poller.TopologyFloor`, `NetworkHealthFloor`, `RetentionDays`): **an environment variable that is set fixes the value** (`config.EnvLocked`; the page shows the field read-only), unset the setting applies within seconds; `poller.AdoptIntervalSettings` runs once per database and sets the three keys to what was in force, so a value typed into a once-dead field never springs to life. `wifi_interval` is clamped to 15 s..1 h, `client_discovery_interval` to 5 min..24 h.

Liveness (`MIKROTIK_NMS_HEALTH_INTERVAL`), the firmware feed age and the flow collector's `MIKROTIK_NMS_FLOW_LISTEN` are env-only and require a backend restart. The per-device read intervals among them (`port_stats_interval`, `port_hosts_interval`, `wifi_interval`, `client_discovery_interval`, `info_interval`, `MIKROTIK_NMS_TOPOLOGY_INTERVAL`, `MIKROTIK_NMS_NETWORK_HEALTH_INTERVAL`) are **floors**: each device runs its class cadence when that is slower (see [Per-device cadences](scheduling.md#per-device-cadences-tiers)).

## Database (`internal/database/`)

**`internal/database/`** — SQLite setup, goose migrations (`001_init.sql` … `042_stream_observed.sql`; **strictly additive from 023 on** — the previous release's binary must run on the new schema, so new tables and nullable columns only, never drop/rename/re-key within a milestone), query functions (**DBTX**, design 7.6: a query function that writes several statements takes a `queries.DBTX` and opens a transaction only through `inOwnTx` — the caller's when given one, so an ingest batch rolls back whole, its own when given the database; `fences/dbtx_test.go` holds it: no other `Begin`/`BeginTx` in the package, and no query function's error thrown away anywhere — assigned to `_` alone or called as a statement — nor an `Exec`'s inside the package: return it, or log it where nothing can be returned).

Tables:

- `users`,
- `devices` (incl. the P0-4 columns `device_class`/`class_override`/`class_probed_at`/`poll_profile`/`polling_paused_until`/`cpu_count`/`cpu_mhz_max`, and `pin_cert_sha256` — the certificate fingerprint an API-TLS device is pinned to),
- `audit_log` (admin actions: pauses, profile and class-override changes, address-move decisions, firmware requests),
- `device_findings` (per-device hygiene findings, upserted by kind+detail: what the pollers notice — `parallel_api_poller` — and, with `source = 'audit'`, `title`, `explanation` and `fix` (JSON steps), what the hygiene audit **holds**: a pass saw it and none has seen it gone since, so the row does not age by time),
- `device_audit` (a device's configuration snapshot, one row per change, keyed by its hash — no counters, no secrets),
- `device_audit_runs` (one row per audit or diagnose pass: who asked, the alert that triggered it, reads, status, findings, and `checks` — what the pass saw of each usual cause of a high CPU: absent, present or not read),
- `flow_export_watches` (G6: one row per device whose flow exporter was accepted, with its CPU baseline),
- `alerts` / `alert_silences` / `notification_channels` (INTEGER unix-second times),
- `interfaces`,
- `neighbors`,
- `links`,
- `traffic_samples`,
- `firmware_status`,
- `firmware_releases`,
- `upgrade_jobs`,
- `upgrade_job_devices`,
- `dns_servers`,
- `wifi_history`,
- `client_history`,
- `mac_lookup`,
- `app_settings`,
- `bridge_status`,
- `bridge_port_status`,
- `loop_events`,
- `interface_state`,
- `bridge_vlans`,
- `vlan_labels`,
- `password_reset_tokens`,
- `device_address_proposals`,
- `ping_targets` (`probe_from`: `host` — the default — or `device`),
- `ping_samples` (`probe_from`: where each was taken, NULL before 035),
- `client_signal_samples`,
- `speed_tests`,
- `speed_samples`,
- `traceroute_runs` (+ `probe_from`, `device_id`: where it was traced from),
- `device_uplinks`,
- `port_stats_1m`,
- `port_stats_1h`,
- `port_hosts`,
- `interface_relations`,
- `device_minutes` (one row per device-minute: coverage, CPU samples, NMS self-metrics; unix-second bucket, no FK, kept 14 d),
- `device_hours` (its hourly rollup, kept 730 d),
- `map_positions` (the network map's saved layout, one row per node id),
- `flow_sender_policy` (the flow block list, keyed by sender address; `source` is `deleted` or `auto`; an address is never also in `flow_exporters`),
- `flow_export_checks` (per device: flow sightings and the result of the one confirmation read),
- `flow_exporters`,
- `flow_exporter_ifaces`,
- `flow_points`,
- `flow_templates`,
- `flow_prefixes`,
- `flow_1m`,
- `flow_1h`,
- `flow_1m_meta`,
- `flow_1h_meta`,
- `device_addresses` (039: the IP addresses configured on each device as its last address read found them — the device's rows replaced whole per read, `seen_at` unix seconds; what the flow address plan is built from),
- from 040 `edge_outbox` + `edge_outbox_meta` (what an instance that reads devices keeps for central, see [The edge outbox](edge-link.md#the-edge-outbox))
- and `edge_streams` (central: how far each edge's stream is applied, and from 042 `observed_through` — how recent the records are it has brought),
- from 041 `edge_config_state` (one row on an edge that takes its configuration from central: the revision of central's snapshot it was last brought to, see [Configuration from central](edge-link.md#configuration-from-central)), and from 037 `edges` (the pseudo-edge `local` = this process's pollers until M2),
- `ownership_tenure` (one row per subject and generation; one `active` per subject, `one_active_owner`)
- and `ingest_quarantine` (records ingest kept out — the ownership fence, or under ingest semantics v2 an apply unit — 7 days, the newest 50,000)

## Auth (`internal/auth/`)

**`internal/auth/`** — JWT (access 15min + refresh 7d; each type signed with its own key derived from the secret, `typ` + `aud` checked, so the two are never interchangeable; `auth_time` = the last password login, carried unchanged through refreshes), bcrypt passwords, chi middleware: `RequireAuth(secret, lookup)` checks every request against the user's current `token_version` and takes the **role from the database** (logout bumps the version → every session of the user ends at once; so do a password reset and deleting the user), `RequireRole`, and `RequireFreshAuth(maxAge)` — `403` with code `reauth_required` unless the password was typed within maxAge (firmware upgrade/channel/RouterBOARD: 5 min).

`?token=` is read on WebSocket upgrades only

## Device credentials at rest

Device credentials in `devices.password_enc` are encrypted at rest (AES-256-GCM, `internal/crypto`, `enc:v1:` prefix) and **fail closed**: `MIKROTIK_NMS_ENCRYPTION_KEY` is required with `MIKROTIK_NMS_POLLERS=local` (startup error otherwise; `install.sh` generates one, `make dev-backend-poll` uses a fixed dev key), `queries.CreateDevice` / `SetDevicePassword` return `ErrSecretStorage` instead of storing plaintext (plaintext only with the dev flag `MIKROTIK_NMS_DEV_PLAINTEXT_SECRETS`, refused while polling; test packages opt in through `main_test.go`), and `UpdateDevice` never touches the password.

A stored value that cannot be decrypted reads as `crypto.Unreadable`, which `Pool.Dial` / `DialOnce` refuse with `ErrCredentialsUnreadable` — no login is tried with an empty or garbage password — and startup logs the count. Plaintext rows are encrypted on startup. There are **no default RouterOS credentials** (`MIKROTIK_NMS_DEFAULT_ROS_USER`/`_PASS` are gone; `POST /devices` requires username and password), and editing or deleting a device calls `pool.Forget` when the address, port, TLS flag, username or password changed.

A forgotten session is one no loop can re-open by itself (`Pool.GetLive` redials only what it remembers), so the info pass — the one read that opens a session, `Seams.Connect` — runs again at its next tick when a device's connection changed: `edgeproto.DeviceSpec.DialRev` (`poller.dialRev`: a salted hash, opaque and per process, of address, port, TLS flag, pin and login) differs from the one its session was last asked for with (`InfoPoller.redial`); a paused device waits for the end of its pause. Before, an edited connection, an approved address move or a switch to another account left the device unpolled until its next hourly inventory read.

## First run and lost logins

First-run: `POST /api/v1/auth/setup` creates the initial admin user (only works when 0 users exist). **Locked out** (the password is lost, or the account's name): the binary's one command, `mikrotik-nms reset-login [-db FILE] USERNAME` (`cmd/mikrotik-nms/commands.go` — the server takes no arguments, so anything on the command line is a command; `internal/loginreset`), run on the host or in the pod that holds the database, beside the running server (`database.OpenExisting`: the file must exist, no migration is run): it gives the account a **generated** password (20 characters, printed once, stored only as its hash — never typed on a command line), ends its sessions (`token_version`), creates an account that does not exist as an admin (`queries.SetLogin`; an existing one keeps its role) and writes `login_reset` to the audit log in the same transaction.

`FILE` defaults to `$MIKROTIK_NMS_DB_PATH` and has no other default. Accounts are per instance — users are not in the edge link's stream or configuration — so a central seeded from its edge has the edge's accounts as they were at the copy. Runbook: `docs/DEPLOYMENT.md` § 8.

## Client address behind a proxy

The client address (login rate limit) comes from `clientIP` in `api/security.go`, never from `middleware.RealIP`: the TCP peer, or — only when the peer is in `MIKROTIK_NMS_TRUSTED_PROXIES` (default loopback; set it to the ingress/proxy range in K8s) — the right-most `X-Forwarded-For` entry that is not itself a trusted proxy. `X-Real-IP` is ignored.
