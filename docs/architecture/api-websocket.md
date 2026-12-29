# REST API and WebSocket

Behaviour and rules behind the endpoints. Endpoint reference: [API.md](../API.md).

## WebSocket hub (`internal/ws/`)

**`internal/ws/`** — topic-based WebSocket pub/sub hub. Topics: `device.health`, `topology.update`, `topology.traffic`, `traffic.<id>.<iface>`, `traffic.ports`, `firmware.update`, `upgrade.progress.<jobId>`, `wifi.event`, `network.health`, `network.health.event`, `connectivity.sample`, `connectivity.speed`, `connectivity.traceroute`, `flows.flushed` (after each flushed minute), `flows.status` (collector status every 30 s) — both subscriber-gated — and `alerts.update` (the alerts changed: refetch). Client subscriptions are fenced by the hub: only the topics in `ws/topics.go` (`TopicAllowed` — the fixed names plus the `traffic.<id>.<iface>` and `upgrade.progress.<jobId>` families; **a new topic must be added there**, `poller/ws_topics_test.go` fails on a published topic that is not) and at most `MaxSubscriptions` = 64 per connection, a refused subscribe getting a `subscribe.error` with code `unknown_topic` / `too_many_subscriptions`.

A client's subscribe/unsubscribe/disconnect go through one ordered op channel; `ws.Client` carries the user (`ClientInfo`, role) so a topic owner can vet subscribers and answer with per-client control frames (`Hub.Notify`: `subscribe.ack` / `subscribe.error`, the only frames with a `type`); `Hub.Listen` adds an in-process listener that counts as a subscriber

## API (`internal/api/`)

**`internal/api/`** — chi router, REST endpoints under `/api/v1/`, WebSocket at `/api/v1/ws`. `api/alerts.go`: `GET /alerts` for every logged-in user (its `evaluation` says where the rules are judged — `mode` `polling` / `fed` / `off`, `judging`, `waiting`, `notifies`, `edges`, `not_judged`); ack, silences and `/alerts/channels` (+ `/test`) admin-only.

### Clients and presence

`GET /clients` and `/clients/cached` both serve the `mac_lookup` cache with its age and the refresh state (no device I/O — the fleet scan on every page view is gone); `POST /clients/refresh` starts the rate-limited refresh job (`202`, `409` running, `429` + `Retry-After` too soon, `503` pollers off) and `GET /clients/refresh` answers how it stands — both device actions, so on a central whose edge runs its actions the refresh is the edge's: the list's `refresh` is then the edge's state, asked for each list in the name of its reader (`Server.clientRefreshFor`, 2 s at most; an edge that is away, slow or older offers none: `available: false`, the list is served all the same), and a refresh the edge has finished stays `running` there until its records have arrived — the edge's stream applied up to the point the state names (`untilArrived`, `edge_streams.applied_seq`; a minute at most after the refresh ended as the edge measures it, `finished_ago_ms` — a duration, so the two clocks need not agree; from an edge that does not say, a minute from when central first saw that point, `refreshHold`) — so the list read when it ends is the refreshed one; the list takes that state before it reads the cache, and the page drops list answers overtaken by newer ones and those whose refresh began before the one it started.

A cached client is `active` until unseen for `client_inactive_after_seconds`, or without that setting for two reads of the fleet's slowest ARP reader + 10 min (≥ 30 min; 70 min once a C1/C2 device is polled) — `poller.ClientInactiveAfter`. **Client presence** (`poller/presence.go`): ARP entries and DHCP leases outlive a client that left (RouterOS keeps them for days) and every read refreshes `mac_lookup.updated_at`, while a bridge table or a wifi registration lists only what is there — their sightings are `mac_lookup.l2_seen_at`/`l2_seen_by` (NULL = never listed: nothing is concluded).

**Not listed does not prove gone**: a switch forgets a MAC after minutes of silence, and quiet hosts (VMs among them) were seen unlisted for hours in production and then listed again. So `Presence.Away` (listed once, not for longer than the inactive time — never less than the dump window of the device that listed it last — and that device online, unpaused, with a current table) only changes how silence reads: watches keep pinging, and the Clients list calls an away client `active: false` (`last_seen` = `l2_seen_at`) only after `clientGoneAfter` (24 h).

### Flow endpoints

Flow endpoints (`api/flows*.go`): `/flows/{status,setup,points,points/suggestions,top,port,coverage}` and `/flows/exporters/{id}/interfaces` are readable by **every logged-in user** (per-host detail like `/clients`); exporter, interface and point writes are admin-only and call `Collector.Reload()`; `/traffic/sankey?source=flows&point=` serves the measured Sankey (the Phase 1 response carries `"source":"counters"`). `GET /devices/{id}/load?range=1h|6h|24h|7d|30d` (`api/device_load.go`, every logged-in user, database only): CPU, post-poll CPU, free memory, reboots, coverage gaps as explicit nulls with their reason, and what the NMS sent, per minute up to 24 h and per hour beyond.

### Coverage rule for port views

**Coverage rule for every port view** (`api/traffic_path.go`: `deviceWindow`, `coveredSeconds`, `portCounterCoverage`): a port bucket is a gap unless its device has a covered `device_minutes` row (`device_hours.covered_s > 0` hourly) — a paused or unreachable device shows a gap, not 0 bps; buckets before the device's first row keep the old fleet-wide inference. `POST`/`PUT /devices` take `pin_cert_sha256` (required with `use_tls` on create; `use_tls` and the pin change only when present in a `PUT`; a pin change forgets the pooled session); a TLS device without a pin answers on-demand actions with `409`.

`/flows/setup?device=` is gated (`class`, `role`, `eligible`, `warnings[]`, `routeros.check` / `apply` / `rollback{fixed, note, steps[]}`; Apply only for an eligible router; the collector address is the `flow_advertise_address` setting, never auto-detected) and database only; `POST /flows/exporters` answers `409 sender_blocked` for a blocked or never-export address unless `unblock: true` (audited); `DELETE /flows/exporters/{id}` leaves a block; `DELETE /flows/blocked?address=` removes one.

### Hygiene, probe sources, settings

**Hygiene** (`api/device_hygiene.go`): `GET /devices/{id}/hygiene` (every logged-in user, database only: the audit findings, the last audit and diagnose pass, what is running, when each may be asked for again), `POST /devices/{id}/hygiene/audit` and `/diagnose` (admin; `202`, `409` paused / a pass is running / no session, `429` + `Retry-After` within the hour, `503` pollers off; audited as `audit_requested` / `diagnose_requested`), and `GET /network-health` carries the fleet's `findings`. `Server.audit(...)` is the audit *log*; the auditor is `Server.auditor`.

Ping targets and speed tests can only be created on, or moved to, a device budgeted C3 (`api/probe_source.go`: `422` naming the device; existing ones stay editable). `GET /settings` adds the synthetic `env_locked` (settings an environment variable fixes, shown with the value in force) and `PUT` never writes those
