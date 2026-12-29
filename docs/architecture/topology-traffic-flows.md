# Topology, traffic analytics, flows

Deriving links and roles, port analytics from counters, and the flow collector. Device-side flow setup: [FLOW-EXPORT.md](../FLOW-EXPORT.md).

## Link graph (`internal/topology/builder.go`)

**`internal/topology/builder.go`** — builds deduplicated bidirectional link graph from raw neighbor data. Resolution priority: MAC → IP → identity. Canonical link ordering `(min_id, max_id)` prevents duplicates.

## Links are derived

Topology links are **derived** from raw neighbor data in the `neighbors` table, stored in `links` table. Rebuilt on each topology poll cycle.

## Role graph (`internal/topology/path.go`)

**`internal/topology/path.go`** — pure role graph for traffic analytics (`BuildRoleGraph`): infers the physical tree from MNDP links + bridge FDB by nearest-ancestor inference (a BFS would collapse the flat-L2 MNDP near-mesh into a star), anchored on egress data (`device_uplinks`); assigns per-port roles, `Path` (Internet → device/port hops with segment rates) and `Sankey` (estimated single-direction flow forest, acyclic by construction). The API loads its inputs from the DB and caches the graph for 30s (`api/traffic_path.go`)

## Device roles

**Device roles** (`internal/devclass/role.go`: `ClassifyRole`, pure; `internal/topology/roles.go`: `LoadDeviceRoles(db, uplinkAge, now)`, database only) — `router` (own internet or VPN egress in `device_uplinks`, probed C3), `weak-router` (the same with a smaller or unprobed CPU), `switch` (CRS/CSS and similar boards, whatever their routes), `ap-cpe` (a pure AP/CPE board — cAP, wAP, mAP, SXT, LHG… — or an unknown board with radios, whose default route points at another router; a **home router board** — hAP, Chateau, Audience, LtAP, KNOT — with such a route stays `unknown`, because it is a router behind an ISP modem as often as an access point), `unknown` (anything the facts do not settle — never "router" by default), each with a reason an operator can read.

A default route via a private or managed next hop is not an egress. On `GET /devices` and `/devices/{id}` as `role`, `role_reason`, `flow_export_eligible`; `topology.inferDeviceType(board, arch)` uses the same board families. Rule T of `flowview.Suggest` applies only to router and weak-router exporters, and an admin-added derived view outranks a native point of a non-router exporter

## Traffic analytics

Traffic analytics is always-on and cheap: one `/interface/print` per device per `port_stats_interval` (not a `monitor-traffic` stream per port). The per-interface `monitor-traffic` stream is on-demand and class-capped: it starts once a `traffic.<id>.<iface>` subscription is granted (1 s on C3, 15 s and admin-only on C1). Every other live view (map links, port grid, `/traffic/ports/*`) reads the snapshot; database-backed tests open their database with `dbtest.Open(t)` (`internal/database/dbtest`; `database.OpenFresh` migrates one template per test binary and copies it — only tests of the migrations themselves use `database.Open`); tests prove a read path device-free by dialling the pool to `routeros/routerostest` (a fake API endpoint that records every command after login).

Port endpoints take `device`/`iface` as query params (`/traffic/ports/history?device=&iface=`) because interface names can contain spaces/slashes. Direction: `rx` = into the device through the port, `tx` = out of it; download is `rx` on wan/uplink/vpn ports and `tx` on downlink/access/wireless ports; peer/virtual/idle ports show raw in/out.

## Flow collector (`internal/flow/`)

**`internal/flow/`** — built-in flow collector (`flow.Collector`; `Run` returns at once unless `MIKROTIK_NMS_FLOW_LISTEN` is set). One UDP socket per listen entry → allow-list by **source IP** (`flow_exporters`; an exporter is added by an admin — nothing is accepted automatically unless `flow_auto_accept_classes=router`, see [Guardrails](#guardrails); unknown senders are only listed in an LRU ring, never decoded) → per-exporter + global token buckets (`flow_rate_limit_pps`) → a bounded non-blocking queue → **one worker goroutine** that owns all decoder and aggregation state (decode → normalise → aggregate, `recover()` per datagram) → a writer goroutine whose full channel drops the batch (ingest never blocks on SQLite).

`flow/decode` is the **only** importer of goflow2 (`github.com/netsampler/goflow2/v2` v2.2.6, decoder packages only) and wraps it in guards (template/field/observation-domain caps, v5/sFlow prechecks, pending data-before-template with TTL, every value copied out of the read buffer), fuzzed by `FuzzDecode`; v9/IPFIX templates persist in `flow_templates` so a restart decodes at once. Normalisation: self-export drop, OPNsense duplicate filter, NAT inside view (RouterOS IPFIX post-NAT dst replaces dst, so WAN downloads show the LAN host), service-port choice (`flow/svcport`, shared with the API for app labels).

Aggregation: each flow is split across minutes by overlap; per (exporter, minute) the top `flow_top_n` conversations per `(in_if, out_if)` plus one exact "other" row go to `flow_1m`, and `flow_1m_meta` records every minute the exporter was alive (absence = gap, not zero); a minute flushes at M+3 min, and the central job `flow-rollup` rolls the hours up into `flow_1h` (+ `flow_1h_meta`) — driven by the collector's writer where it runs, see [`internal/centraljobs/`](scheduling.md#central-jobs-internalcentraljobs). Also: RouterOS ifIndex→name sync every 5 min (`flow_exporter_ifaces`; names from the port-stats collector's interface snapshot and VLAN ids/parents from the VLAN rows of its stacking read (Tier 3c, `DeviceVLANs`), both via `UseIfaceSource` — the device is printed only before the collector's first read of it, and a failed VLAN read skips the sync instead of wiping the VLAN ids; learned hints for other exporters; manual names survive), the address plan `flow_prefixes` (internal/vpn/transit from managed devices' addresses — **built by the central job `flow-plan` from the stored `device_addresses`**, `flow.Planner`, database only: every 15 min, the first 60 s after a start; built again after 60 s, five times at most, while a device's uplink rows are still stale after a restart, or while after a start no addresses are stored yet; a device's addresses count while current by `poller.AddressAge` — three address reads, 45 min, and of any age while it is paused or protected — and when no device's are, the previous plan is kept, never an empty one; uplink rows judged by `poller.UplinkAge`, the map's per-device rule), and **native observation points** (`flow_points`, one per exporter interface with traffic; facing up/down from uplinks/VPN types or the admin-set iface role).

`flow/pktgen` builds synthetic datagrams for tests and `cmd/flowreplay`.

### Guardrails

**Guardrails** (`flow/guard.go`, pure rules in `internal/flowguard/`): nothing is accepted automatically unless `flow_auto_accept_classes=router` (then only a router-role C3 device with fresh egress; `flow_auto_accept_devices` is dead and migration 031 sets it to `false`); a **blocked** sender (`flow_sender_policy`: an exporter an admin deleted, or a managed switch / AP-CPE / C1 device, blocked on its first flow datagram) is dropped before decode and counted; the first datagram from such a device also records a sighting and asks for **one** read of `/ip/traffic-flow/print` + `…/target/print` on its pooled session (`routeros.ReadTrafficFlow`; at most hourly per device, never while paused or with polling off; a confirmation is valid 2 h 15 min and only for the run of sightings it was read during — a datagram after 30 min of silence starts a new run, unconfirmed until the next read) — the collector's only device read besides the ifIndex sync.

`flowguard`: `Judge` (eligible = a role that routes, probed, not on the light profile, budgeted C2 or C3), `NeverExports`, `AutoAccept`, `CheckCommands`, `ApplyCommands` (never `interfaces=all`), `Rollback` (profile first, disable the one target, `enabled=no` only if needed — with the kernel-crash warning and `/system package update download` before RouterOS 7.25, `fixedSince` — remove the target, verify; every `[find]` names the one target). `(*flow.Collector).UseAcceptHook` is the seam for the CPU watch after an exporter is accepted

## Flow collector is opt-in

The flow collector is **off everywhere unless configured**: code default `""`, `install.sh` writes `# MIKROTIK_NMS_FLOW_LISTEN=:2055` commented (new env files, and appended once to existing ones), Compose/K8s/`.env.example` ship it commented or empty, and the K8s UDP Service lives in `deploy/k8s/optional/` so `kubectl apply -f deploy/k8s/` never creates it. Device-side setup (RouterOS IPFIX, OPNsense NetFlow v9, derived views) is documented in `docs/FLOW-EXPORT.md`.

## Flow views (`internal/flowview/`)

**`internal/flowview/`** — pure (no DB/I/O) query side of flows, used by `api/flows*.go`: point direction (`facing` up → download = in_if ∈ set; down → download = out_if ∈ set), row filters (`local_internal`, `exclude_attach`), endpoint classification (multicast → exporter self → `flow_external_prefixes` → `flow_internal_prefixes` → most specific plan prefix → known host in `mac_lookup` → external; RFC 1918 is **not** a blanket rule), grouping (src/dst/pair/conv/app with an exact "other"), **derived-view suggestions** (`Suggest`: gateway-host rule and router-trunk rule for switch ports that cannot export) and the measured Sankey

## Observation points and flow tables

Flows are **measured per exporter and never summed across exporters** (the same packet is often seen by a firewall and a router, or both ends of a trunk); every view is one observation point = one exporter + a set of its ifIndexes. Native points are created by the collector; **derived** points represent ports of switches that cannot export (hardware-offloaded forwarding) from a neighbouring exporter and are added by admins from `flowview.Suggest`; coverage = flow bytes / Phase 1 port-counter bytes over the buckets both cover.

Flow fact tables (`flow_1m`, `flow_1h`, `*_meta`) use **INTEGER unix-second buckets** and **BLOB IPs** (4 bytes IPv4, 16 bytes IPv6, v4-mapped unmapped first; the folded "other" row is the empty blob `x''` — bind `[]byte{}`, never `nil`), have no FKs for size, and `flow_exporters`/`flow_points` ids are `AUTOINCREMENT` so a deleted exporter's orphan rows (swept later) never attach to a new one. ifIndex 0 = router-local, never a row or point member.
