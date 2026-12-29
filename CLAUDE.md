# CLAUDE.md

Guidance for Claude Code (claude.ai/code) in this repository. It holds the rules and the map; the detail is in `docs/architecture/` (index at the end). **Before changing a subsystem, read its topic file** — most of what looks odd in this code is deliberate, and the reason is written there.

## Project

**MikroTik NMS** — web-based monitoring for MikroTik RouterOS devices: topology, traffic, health, WiFi, flows, mass firmware management. Monitoring is **read-only**; the only device-changing code is the admin firmware actions, everything else suggests commands or links to WinBox (`winbox://`). Roles: admin / viewer.

Monorepo: Go backend (`chi`, SQLite WAL via `modernc.org/sqlite`, raw SQL, no ORM) + Next.js 16 frontend (React 19, shadcn on **base-ui**, Tailwind v4), over REST and WebSocket. One binary plays three parts by configuration: a monolith, an **edge** (reads the devices, sends what it reads) or **central** (stores and serves, reaches no device).

## Commands

| What | How |
|---|---|
| Build | `make build` (`build-backend`, `build-frontend`) |
| Test | `make test` (also runs the vendored RouterOS library's own tests) |
| One package | `cd backend && go test -v ./internal/topology/ -run TestBuildLinks` |
| Lint | `make lint` (`go vet` + eslint) |
| Dev | `make dev-backend` + `make dev-frontend`, or `./scripts/dev.sh` for both |
| Dev, polling lab devices | `MIKROTIK_NMS_ALLOWED_TARGET_CIDRS=<cidr,…> make dev-backend-poll` |
| Fuzz | `make fuzz-flow`, `make fuzz-ros` (60 s each) |
| Synthetic flows | `cd backend && go run ./cmd/flowreplay -to 127.0.0.1:2055 -scenario lab` |
| Helm | `helm lint` / `helm template mikrotik-nms` on `deploy/helm/mikrotik-nms` with `-f deploy/helm/mikrotik-nms/ci/test-values.yaml` |
| Locked out | `mikrotik-nms reset-login [-db FILE] USERNAME` on the host that holds the database |

Rewrite golden files (from `backend/`; or set `UPDATE_GOLDEN=1`):

```bash
go test ./internal/poller -run TestCallPlan -update            # what devices are sent
go test ./internal/poller -run TestDBState -update             # what is stored (v1 and v2)
go test ./internal/edgeproto -run FormatIsPinned -update          # what edge and central exchange
```

`make dev-backend` polls **nothing** (`MIKROTIK_NMS_POLLERS` defaults to `off`), so it is safe on a copy of a production database.

## Rules

### Reaching devices
- **Never open a socket to a device yourself.** Go through `routeros` (`Pool.Dial`, `DialOnce`, `Ping`, `ScanSubnet`, `ScanMNDP`), which enforce the dial policy (polling on, target inside the allow-list). Only `internal/routeros` imports the RouterOS library. The host's own ICMP goes through `internal/icmpprobe`, which has its own fence.
- **Devices are weak; every command counts.** Every `print` carries a `.proplist` or `=count-only=`. A read runs at the device's class cadence (C1 weakest … C3); fleet settings are floors that can only slow it down. A new slow read goes in `slowCommands` (`routeros/session.go`).
- **Views cost no device I/O.** Pages, REST lists, alerts and the map read the database or the port-counter snapshot. The exceptions (the per-interface live stream, on-demand actions) are limited per device.
- Paused (`polling_paused_until`) and protected devices are left alone, and **their rows do not age** meanwhile. On-demand actions map refusals with `writePollingPaused` (409), `writeDialPolicyError` (403/503, 409 without a TLS pin) and `writeSchedRefusal` (429).
- `internal/fences` pins these boundaries as tests. Its exception lists only shrink: fix the crossing, don't extend the list.

### Collect / apply split
- A poller (**collect half**) works only through `poller.Seams` and emits `edgeproto.Observation`s; `internal/ingest` (**apply half**) writes them to SQLite. A collect half imports neither `database/sql`, `ingest` nor `ws`; its files are listed in `collectHalves` (`fences/seams_test.go`).
- Detector state in memory advances only after `Emit` returned nil. An apply function writes before it reads, and returns browser notices instead of publishing them.
- Rows that travel from edge to central are written by `ingest` only, run-now results included. A write that is neither an observation nor a central job fails the replay test (`TestTheHoursOutboxGivesCentralTheSameDatabase`).
- Work that needs no device (rollups, retention, topology, flow plan) is a job in `internal/centraljobs`, so it also runs with polling off.

### Database
- Migrations are goose files in `internal/database/migrations`, **strictly additive** since 023: new tables and nullable columns only. The previous release must run on the new schema.
- A query function that writes several statements takes a `queries.DBTX` and uses `inOwnTx`. Never discard a query error: return it, or log it where nothing can be returned.
- A writer of a time column that ingest reaches takes a `queries.Stamp`.
- **Missing data is a gap (`null`), never 0**, and unknown is not healthy: alert rules answer `Hold` when they could not measure.
- Flow tables use INTEGER unix seconds and BLOB IPs; the "other" row is `[]byte{}`, never `nil`. Flows are never summed across exporters.

### Security
- Device passwords are encrypted and **fail closed**: never store plaintext, never dial with an unreadable secret, never log, return or audit a credential. There are no default RouterOS credentials.
- API-TLS devices are pinned by certificate fingerprint; there is no "skip verify" switch.
- Firmware actions use a login typed for that job on a one-shot session, never the pool or the stored login.
- Configuration reads for the audit go only through `routeros.ReadConfig`, which refuses secret-looking fields.
- Sensitive endpoints sit behind `RequireFreshAuth`; admin actions are written to the audit log (`Server.audit`). The client address comes from `clientIP`, never `X-Real-IP`.

### Golden files and pinned versions
- **A changed golden file is a behaviour change; review it as one.** `callplan/` = what devices are sent, `dbstate/` and `dbstate-v2/` = what is stored, `edgeproto/testdata/wire/` and `testdata/config/` = what edge and central of different releases exchange. A refactor leaves them byte-identical.
- The Go version is pinned in `backend/go.mod` (`toolchain`), both `install.sh` scripts and `Dockerfile.backend`. Bump them together (`go test ./internal/toolchain`).
- A chart change needs a new `version` in `Chart.yaml`, or CI fails the PR.

### Frontend
- base-ui, not Radix: `render={<Component />}`, not `asChild`.
- Next 16.2's SWC drops the leading space of a multi-line JSX text node that contains an HTML entity: put `{" "}` after the element.
- API and WS are same-origin by default; leave `NEXT_PUBLIC_API_URL` / `NEXT_PUBLIC_WS_URL` empty except for split-origin builds.
- Wrap calls to `RequireFreshAuth` endpoints in `withFreshAuth` (`useFreshAuth()`). Use the shared helpers in `src/lib/` (`status.ts`, `device-load.ts`, …). Live-stream subscriptions pass `{ pauseWhenHidden: true }`.
- Fix hints show a device-changing command only for the named port, only when its role is access or wireless, and never with a bare `[find]`. Steps that interrupt traffic carry `window`.

## Checklists: adding …

- **a device read / loop** — a tier in `devclass`, the poller on `Seams`, every file of it in `collectHalves`, the call-plan harness's `wire` mirrored (`wiring.golden`), fixtures taught the command, goldens updated.
- **an observation kind** — `Kinds()`, its body type in `bodyTypes`, its scope, an apply function in `applyFuncs`, a wire golden file. A new field of a minute record also needs its merge declared in `edgeproto/merge.go`.
- **a table** — additive migration, `dbTables` or `dbEmptyTables` in `poller/dbstate_test.go`, retention if it grows.
- **a WebSocket topic** — `ws/topics.go`, or subscriptions are refused.
- **a route that changes something** — role check, then either `decidedHere` (configuration that central decides) or an entry in `notConfiguration` with the reason. If it needs the device, decide whether it is a relayed device action (`Server.action`, `actionWithin`, `relayedOnly`).
- **an alert rule** — `DefaultRules`, `RuleNames`, a section in `docs/RUNBOOKS.md`; `edgeOnlyRules` if its inputs do not travel to central.
- **a hygiene rule** — the rule table in `hygiene/rules.go` with its `needs`, a kind in `Kinds()`, a `Read` with a secret-free proplist if needed.
- **a runtime setting** — `app_settings`, re-read each cycle. A set environment variable fixes the value (`config.EnvLocked`).

Tests open databases with `dbtest.Open(t)` and fake devices with `routeros/routerostest`; device personalities are in `hygiene/hygienetest`.

## Feature switches

All are environment variables that need a restart. They default to off (or the first value shown) and reject invalid values at startup unless noted: `MIKROTIK_NMS_POLLERS` (`local` needs `ALLOWED_TARGET_CIDRS` and `ENCRYPTION_KEY`), `_FLOW_LISTEN` (invalid entries are skipped), `_DEVSCHED` (per-device scheduler), `_TENURE`, `_INGEST_SEMANTICS` (`v1` / `v2`), `_EDGE_OUTBOX` + `_EDGE_ID`, `_CENTRAL_URL` + `_EDGE_TOKEN` (edge side), `_EDGE_TOKENS` + `_EDGE_SEED` (central side), `_EDGE_CONFIG` (`local` / `central`).

## Where the detail is

| Working on | Read |
|---|---|
| Env config, runtime settings, tables, auth, secrets, first run | `docs/architecture/config-database-auth.md` |
| RouterOS client, dial policy, sessions, TLS pins, ICMP prober | `docs/architecture/routeros.md` |
| Cadences and tiers, `devsched`, protect mode, central jobs | `docs/architecture/scheduling.md` |
| What each background loop does, firmware jobs, retention | `docs/architecture/pollers.md` |
| Seams, `edgeproto`, `ingest`, tenure, v1/v2 semantics, quarantine | `docs/architecture/ingest.md` |
| Outbox, uplink, seeding, config from central, relayed actions, Kubernetes | `docs/architecture/edge-link.md` |
| Alert engine and rules, hygiene audit, hardening plan | `docs/architecture/alerts-hygiene.md` |
| Links, device roles, port analytics, flow collector and views | `docs/architecture/topology-traffic-flows.md` |
| REST behaviour, client presence, coverage rule, WebSocket hub | `docs/architecture/api-websocket.md` |
| Pages, auth context, hooks | `docs/architecture/frontend.md` |
| Golden tests, fuzzing, toolchain, Helm, deploy paths | `docs/architecture/testing-build-deploy.md` |

Also: `docs/API.md` (endpoints), `docs/DEPLOYMENT.md`, `docs/CI-CD.md`, `docs/RUNBOOKS.md`, `docs/FLOW-EXPORT.md`.

**Keeping this current:** a change to how a subsystem works updates its topic file in the same PR. This file changes only when a rule, command, checklist or switch does — it is loaded into every session, so keep it under about 15 KB.
