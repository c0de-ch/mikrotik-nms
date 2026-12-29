# Development Guide

This is the contributor / developer guide for **MikroTik NMS** — a web-based
read-only monitoring tool for MikroTik RouterOS devices (Go backend + Next.js
frontend, REST + WebSocket). For deployment and feature docs see the
[README](../README.md); for how each subsystem works, and why,
[`docs/architecture/`](architecture/). The project's rules are in [`CLAUDE.md`](../CLAUDE.md).

## 1. Prerequisites & first-time setup

| Tool | Version | Notes |
|------|---------|-------|
| Go | 1.27.4+ | [`backend/go.mod`](../backend/go.mod): `go 1.26.0` + `toolchain go1.27.4` — an older `go` (1.21+) fetches go1.27.4 by itself; CI, the image and the installers build with exactly 1.27.4 |
| Node.js | 22+ | for the Next.js 16 / React 19 frontend |
| npm | bundled with Node | `npm ci` for reproducible installs |
| make | any | thin wrapper over the `go`/`npm` commands |

```bash
git clone https://github.com/c0de-ch/mikrotik-nms.git
cd mikrotik-nms

# Backend deps are resolved on build via the Go module cache (no extra step).
# Frontend deps:
cd frontend && npm ci && cd ..
```

The backend reads configuration from `MIKROTIK_NMS_*` environment variables
(see the [README env table](../README.md#environment-variables)). The only
**required** one is `MIKROTIK_NMS_JWT_SECRET`. SQLite is embedded
(`modernc.org/sqlite`), so there is no external database to install.

## 2. Repo layout

```
mikrotik-c0de/
├── Makefile                       # build / dev / test / lint targets
├── scripts/dev.sh                 # run backend + frontend concurrently
├── backend/
│   ├── go.mod                     # Go 1.26 (toolchain 1.27.4), chi, goose, modernc sqlite
│   └── cmd/
│   │   ├── mikrotik-nms/main.go   # entrypoint: config → DB → ws hub → poller → http
│   │   └── deploy-agent/          # HMAC webhook deploy daemon
│   └── internal/
│       ├── config/                # env-based config (MIKROTIK_NMS_* prefix)
│       ├── database/
│       │   ├── db.go              # Open(): pragmas + goose migrations
│       │   ├── migrations/        # 001_init.sql … 013_loop_event_ack.sql (embedded)
│       │   └── queries/           # raw-SQL query funcs, one .go file per domain
│       ├── auth/                  # JWT, bcrypt, RequireAuth / RequireRole middleware
│       ├── routeros/              # RouterOS API client pool + log parsing
│       ├── kea/ opnsense/         # external lease/IPAM enrichment clients
│       ├── resolver/              # MAC/IP → hostname resolution
│       ├── poller/                # background polling goroutines (manager.go)
│       ├── topology/              # neighbor → dedup link-graph builder
│       ├── ws/                    # topic-based WebSocket pub/sub hub
│       └── api/                   # chi router + REST handlers (router.go wires them)
└── frontend/
    ├── package.json               # next dev / build / start / lint scripts
    └── src/
        ├── app/
        │   ├── login/             # public login / first-run setup
        │   └── (authenticated)/   # protected route group (sidebar layout)
        │       ├── layout.tsx     # redirects to /login when no token
        │       └── dashboard/ devices/ topology/ traffic/ firmware/ wifi/
        │           clients/ network-health/ vlans/ users/ settings/ export/
        ├── components/            # ui/ (shadcn base-ui) + feature components
        ├── context/auth.tsx       # auth state (login/setup/refresh/logout)
        ├── hooks/use-websocket.ts # shared-connection WS subscription hook
        └── lib/
            ├── api.ts             # typed REST client
            ├── ws.ts              # auto-reconnecting WS client
            ├── status.ts          # device-status presentation helpers
            └── device-load.ts     # class budget / pause / cadence helpers
```

## 3. Running locally

Each command needs the secret/DB env vars; the Make targets bake in dev values.

```bash
# Backend only (binds :8080). MIKROTIK_NMS_JWT_SECRET is required.
make dev-backend
# == cd backend && MIKROTIK_NMS_JWT_SECRET=dev-secret \
#      MIKROTIK_NMS_DB_PATH=mikrotik-nms.db go run ./cmd/mikrotik-nms/

# Frontend only (binds :3000), pointed at the local backend.
make dev-frontend
# == cd frontend && NEXT_PUBLIC_API_URL=http://localhost:8080 \
#      NEXT_PUBLIC_WS_URL=ws://localhost:8080 npm run dev

# Both at once (foreground, kills both on Ctrl-C):
./scripts/dev.sh     # or: make dev
```

Open <http://localhost:3000>. On the **first run with zero users**, the login
page shows the setup flow, which calls `POST /api/v1/auth/setup` to create the
initial **admin** account. That endpoint only works while no users exist; after
that, use the normal login. New users are created from the **Users** page
(admin only).

> `NEXT_PUBLIC_*` values are inlined into the bundle at build time — changing
> them requires a frontend rebuild.

### A dev backend never polls production

`MIKROTIK_NMS_POLLERS` defaults to **`off`**, and `make dev-backend` /
`scripts/dev.sh` leave it there: the backend does no device or UDP I/O at all
(no RouterOS dials, no flow socket), while the central jobs — the hourly
rollups, retention and the topology pass — keep running. A copied production
database therefore shows its history and nothing else — the UI shows a
"Polling is off on this instance" banner, and every on-demand device action
(add-device test, discovery, run-now probes, firmware jobs) answers `503`.

To poll real **lab** devices from a checkout, opt in and name their subnets:

```bash
MIKROTIK_NMS_ALLOWED_TARGET_CIDRS=192.0.2.0/24 make dev-backend-poll
# == MIKROTIK_NMS_POLLERS=local plus the dev secret/DB vars
```

That allow-list fences device dials only. The backend's own pings (plain
internet targets and client watches, sent from this machine) are fenced by
`MIKROTIK_NMS_PROBE_CIDRS`, whose default is everywhere:
`make dev-backend-poll` and `docker-compose.dev.yml` set it to the lab
subnets unless you set it yourself (`MIKROTIK_NMS_PROBE_CIDRS=0.0.0.0/0,::/0`
lets a lab checkout ping the internet). A copied database's targets and
watched clients outside the lab are then never pinged: their samples say the
target is outside `MIKROTIK_NMS_PROBE_CIDRS`.

With `local`, the backend refuses to start while `MIKROTIK_NMS_ALLOWED_TARGET_CIDRS`
is empty and refuses any dial outside it (`403` from the API, `routeros.ErrTargetNotAllowed`
in Go). The fence is `routeros.SetDialPolicy` / `CheckTarget`, consulted by
`Pool.Dial`, `DialOnce`, `Ping`, `ScanSubnet` and `ScanMNDP` — new code that
reaches a device must go through one of those, never `net.Dial`. (The
go-routeros library is vendored in `backend/third_party/go-routeros` with its
own dialers removed: `internal/routeros` opens every API connection itself —
dial policy, timeouts, pinned TLS — and hands it to the library. See that
directory's README for the local changes; `make test` runs its tests too.)

### Host pings on a dev machine

Plain internet targets and client watches ping from the backend's own host
(`internal/icmpprobe`) over unprivileged ICMP "ping" sockets — no capability,
no `setcap`, no root. The kernel allows them to the groups in
`net.ipv4.ping_group_range` (one range for IPv4 and IPv6); most desktops
allow every group already:

```bash
cat /proc/sys/net/ipv4/ping_group_range     # "0 2147483647": nothing to do
# "1 0" (nobody): allow your group until the next reboot …
sudo sysctl -w net.ipv4.ping_group_range="$(id -g) $(id -g)"
# … and persist it in a file of /etc/sysctl.d/ if you want to keep it
```

Linux only (elsewhere a host-sourced target records "not supported"). With
`MIKROTIK_NMS_POLLERS=off` nothing is pinged; with `local` a target must also
lie in `MIKROTIK_NMS_PROBE_CIDRS` (default everywhere, the lab subnets with
`make dev-backend-poll`; `MIKROTIK_NMS_PROBE_CIDRS=127.0.0.0/8` keeps a dev
backend's pings on the machine). The prober's loopback tests skip where ping
sockets are not permitted. `TestNetnsTraceroute` traces through two routers
it builds from network namespaces, in a user namespace of its own
(iproute2's `ip` needed, nothing leaves the machine); it skips where the
kernel or an LSM refuses that — Ubuntu's
`kernel.apparmor_restrict_unprivileged_userns=1` does, unless `go test` runs
under a profile that allows it, as the go snap's does — so run it as root or
in a rootless container there. The call-plan harness uses a fake prober and
sends no ICMP.

## 4. Build / test / lint

| Target | Runs |
|--------|------|
| `make build` | backend binary + frontend `.next` |
| `make build-backend` | `CGO_ENABLED=0 go build -ldflags="-s -w" -o bin/mikrotik-nms ./cmd/mikrotik-nms/` |
| `make build-frontend` | `npm run build` (Next.js production build) |
| `make test` | `cd backend && go test ./...`, then the same in `backend/third_party/go-routeros` (the vendored RouterOS library, its own module) |
| `make fuzz-flow` / `make fuzz-ros` | 60 s of fuzzing the flow decoder (`FuzzDecode`) / the RouterOS API reply reader (`FuzzSentence`); `go test` only replays their seeds |
| `make test-verbose` | `go test -v ./...` |
| `make lint` | `go vet ./...` **and** `npm run lint` (eslint) |
| `make docker-build` / `docker-up` / `docker-down` | Docker Compose lifecycle |
| `make clean` | removes `bin/`, the dev DB, and `frontend/.next` |

Run a **single Go test package** (per [`CLAUDE.md`](../CLAUDE.md)):

```bash
cd backend && go test -v ./internal/topology/ -run TestBuildLinks
```

Frontend lint / build:

```bash
cd frontend && npm run lint
cd frontend && npm run build
```

## 5. Backend how-tos

### Add a DB migration

Migrations are goose SQL files in
[`backend/internal/database/migrations/`](../backend/internal/database/migrations),
embedded via `//go:embed migrations/*.sql` and run with `goose.Up` on every
`database.Open`. Numbering is **zero-padded sequential** (`NNN_description.sql`).
The next file after `013_loop_event_ack.sql` is `014_<name>.sql`.

```sql
-- +goose Up
CREATE TABLE my_table (
    id   TEXT PRIMARY KEY,
    name TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- +goose Down
DROP TABLE IF EXISTS my_table;
```

`PRAGMA foreign_keys=ON` is set, so declare FKs accordingly. SQLite's `DROP
COLUMN` is unavailable on older engines, so additive `ALTER TABLE ... ADD
COLUMN` migrations typically use a table-rebuild in their `-- +goose Down`
(see `007_mac_lookup_wifi_fields.sql` for the pattern).

### Add a query function

Query functions live in
[`backend/internal/database/queries/`](../backend/internal/database/queries),
one file per domain (`devices.go`, `dns.go`, …). There is **no ORM** — raw SQL
against `*sql.DB`. Define the row struct (with `json` tags) and CRUD functions
in the matching file:

```go
func ListDNSServers(db *sql.DB) ([]DNSServer, error) {
    rows, err := db.Query(`SELECT id, name, address, port, enabled, created_at FROM dns_servers ORDER BY created_at`)
    if err != nil {
        return nil, err
    }
    defer rows.Close()
    var servers []DNSServer
    for rows.Next() {
        var s DNSServer
        if err := rows.Scan(&s.ID, &s.Name, &s.Address, &s.Port, &s.Enabled, &s.CreatedAt); err != nil {
            return nil, err
        }
        servers = append(servers, s)
    }
    return servers, rows.Err()
}
```

Always `defer rows.Close()` and return `rows.Err()`. For "not found" on a
delete/update, return `sql.ErrNoRows` so the handler can map it to a 404.

### Add a REST endpoint

Handlers are methods on `*Server` in
[`backend/internal/api/`](../backend/internal/api), one file per domain. Use the
helpers in `helpers.go` — `decodeJSON`, `writeJSON`, `writeError` — and
`r.PathValue("id")` for path params:

```go
func (s *Server) handleCreateDNSServer(w http.ResponseWriter, r *http.Request) {
    var req struct {
        Name    string `json:"name"`
        Address string `json:"address"`
    }
    if err := decodeJSON(r, &req); err != nil {
        writeError(w, http.StatusBadRequest, "invalid request body")
        return
    }
    if req.Address == "" {
        writeError(w, http.StatusBadRequest, "address is required")
        return
    }
    srv := &queries.DNSServer{ID: uuid.NewString(), Name: req.Name, Address: req.Address}
    if err := queries.CreateDNSServer(s.db, srv); err != nil {
        writeError(w, http.StatusInternalServerError, "failed to create DNS server")
        return
    }
    writeJSON(w, http.StatusCreated, srv)
}
```

Wire it in [`router.go`](../backend/internal/api/router.go) under the
`/api/v1` route tree. Authenticated routes go inside the
`r.Use(auth.RequireAuth(cfg.JWTSecret))` group; mutating endpoints go inside a
nested `r.Group` with `r.Use(auth.RequireRole("admin"))`:

```go
r.Get("/dns", s.handleListDNSServers)          // any authenticated user
r.Group(func(r chi.Router) {
    r.Use(auth.RequireRole("admin"))
    r.Post("/dns", s.handleCreateDNSServer)    // admin only
    r.Put("/dns/{id}", s.handleUpdateDNSServer)
})
```

### Add a background poller

Pollers live in [`backend/internal/poller/`](../backend/internal/poller) and are
launched from `Manager.Start()` in
[`manager.go`](../backend/internal/poller/manager.go). Each is a goroutine that
loops on a `time.Ticker` and exits on `ctx.Done()`:

```go
func (m *Manager) myLoop(ctx context.Context) {
    ticker := time.NewTicker(m.cfg.MyInterval)
    defer ticker.Stop()
    m.doMyWork(ctx)            // run once immediately on start
    for {
        select {
        case <-ctx.Done():
            return
        case <-ticker.C:
            m.doMyWork(ctx)
        }
    }
}
```

Add `go m.myLoop(ctx)` to `Start()`. Interval source matters: env-driven
intervals (read from `cfg`) need a backend restart; `app_settings`-driven
intervals are picked up on the next cycle (see the per-poller notes in
[`architecture/pollers.md`](architecture/pollers.md)). Wrap per-device work in a `recover()` guard like
`safePollDevice` so one bad device can't crash the loop.

### Add a WebSocket topic

The hub is [`backend/internal/ws/`](../backend/internal/ws). Topics are plain
strings; there is no registry — publishers and subscribers just agree on the
name. Publish from a poller via the injected `*ws.Hub`:

```go
m.hub.Publish("network.health", map[string]interface{}{
    "bridges":    totalBridges,
    "new_events": totalEvents,
    "polled_at":  cycleStart.Format(time.RFC3339),
})
```

Existing topics: `device.health`, `topology.update`, `traffic.<id>.<iface>`,
`firmware.update`, `upgrade.progress.<jobId>`, `wifi.event`, `network.health`,
`network.health.event`. Clients subscribe by sending
`{"action":"subscribe","topic":"<name>"}`; messages are delivered as
`{"topic":"<name>","data":...}`.

## 6. Frontend how-tos

### Add an authenticated page

Create `frontend/src/app/(authenticated)/<name>/page.tsx`. The route group's
[`layout.tsx`](../frontend/src/app/(authenticated)/layout.tsx) already handles
auth (redirects to `/login` when there is no token) and renders the sidebar, so
the page just reads `token` from `useAuth()` and fetches its data. Add the
sidebar link in
[`components/layout/app-sidebar.tsx`](../frontend/src/components/layout/app-sidebar.tsx).
Start the file with `"use client";`.

### The shadcn / base-ui `render={}` gotcha

This project's shadcn components are built on **base-ui, not Radix**. There is
**no `asChild`** — use the `render={}` prop to compose a trigger with another
component:

```tsx
// Correct (base-ui):
<DialogTrigger render={<Button variant="outline" />}>Add device</DialogTrigger>
<Button render={<a href="http://..." target="_blank" />}>Open WebFig</Button>

// Wrong — asChild does nothing here:
<DialogTrigger asChild><Button>…</Button></DialogTrigger>
```

### Calling the API

Use the typed client in [`lib/api.ts`](../frontend/src/lib/api.ts). It prefixes
`/api/v1`, injects the `Authorization` header, and **auto-refreshes** the access
token on a 401 (deduplicating concurrent refreshes). Most methods take `token`
as the first argument:

```tsx
const { token } = useAuth();
const devices = await api.devices.list(token);
await api.devices.create(token, { name, address /* … */ });
```

Add new endpoints as methods on the exported `api` object, with request/response
`interface`s defined alongside.

### Subscribing to WebSocket topics

Use the [`useWebSocket`](../frontend/src/hooks/use-websocket.ts) hook. It shares
a single `NmsWebSocket` connection across all subscribers (ref-counted) and
auto-reconnects with backoff and token refresh:

```tsx
useWebSocket("device.health", (data) => {
  const update = data as { device_id: string; status: string; cpu_load?: number };
  setDevices((prev) => prev.map((d) => (d.id === update.device_id ? { ...d, ...update } : d)));
});
```

Pass a stable handler (wrap in `useCallback` if it closes over changing state)
to avoid re-subscribing every render.

### Device-status helpers

Always render device status through [`lib/status.ts`](../frontend/src/lib/status.ts)
so the green / red / gray triad stays consistent. Any status that is not
`online` or `offline` (including `unknown`) is shown as **"not responding"**
(gray):

```tsx
import { deviceStatusLabel, deviceStatusBadgeClass, deviceStatusColor } from "@/lib/status";

<Badge variant="outline" className={deviceStatusBadgeClass(d.status)}>
  {deviceStatusLabel(d.status)}
</Badge>
<span className={`h-2 w-2 rounded-full ${deviceStatusColor(d.status)}`} />
```

### Device-load marks

How hard the NMS may poll a device (its CPU class budget), whether its
polling is paused, and how fresh snapshot rates are read as one system. Use
the shared pieces rather than ad-hoc badges:

- [`lib/device-load.ts`](../frontend/src/lib/device-load.ts) — pure helpers:
  `budgetClass` (the effective class, `C1` on the light profile — what the
  cadences and live caps follow), `budgetReason` (`unprobed` / `light` /
  `override`), `counterIntervalSeconds` (the device's own counter cadence:
  class cadence floored by the fleet `interval_seconds` — a weak device is
  read every 60 s, not 15 s), `isPollingPaused`, `liveRefusalText` and the
  time formatters. The class tables mirror `internal/devclass`; keep them in
  step.
- [`components/devices/device-load.tsx`](../frontend/src/components/devices/device-load.tsx)
  — `ClassMeter` (three equal bars, filled up to the budget class;
  monochrome — a weak device is a fact, not a fault), `DeviceClassBadge`,
  `PausedBadge` (the one loud mark) and `DeviceLoadBadges` (both, in that
  order, after the status badge wherever a device is named).
- [`components/traffic/snapshot-age.tsx`](../frontend/src/components/traffic/snapshot-age.tsx)
  — "Updated 12 s ago"; pass `intervalSeconds` (the device's cadence) and
  `paused` when the view is about one device.

Colours are the `--load-meter`, `--load-track` and `--load-hold` tokens in
`globals.css` (Tailwind `bg-load-meter`, `text-load-hold`, …). "Hold" amber
means *this is not moving* — polling paused, or a reading gone stale — and
nothing else.

```tsx
import { DeviceLoadBadges } from "@/components/devices/device-load";

<Badge variant="outline" className={deviceStatusBadgeClass(d.status)}>{deviceStatusLabel(d.status)}</Badge>
<DeviceLoadBadges device={d} />            {/* ▮▯▯ C1  ‖ Paused */}
<DeviceLoadBadges device={d} detail="full" /> {/* ▮▯▯ C1 weak  ‖ Paused until 14:30 */}
```

## 7. Testing patterns

Go tests sit next to the code they cover (`*_test.go` in the same package) —
e.g. `internal/topology/builder_test.go`, `internal/auth/jwt_test.go`,
`internal/poller/port_monitor_test.go`, `internal/database/db_test.go`. The
preferred style is **table-driven** with `t.Run` subtests:

```go
func TestInferDeviceType(t *testing.T) {
    tests := []struct {
        board string
        want  string
    }{
        {"CCR2004-1G-12S+2XS", "router"},
        {"CSS610-8G-2S+IN", "switch"},
        {"cAP ac", "ap"},
        {"", "unknown"},
    }
    for _, tt := range tests {
        t.Run(tt.board, func(t *testing.T) {
            if got := inferDeviceType(tt.board); got != tt.want {
                t.Errorf("inferDeviceType(%q) = %q, want %q", tt.board, got, tt.want)
            }
        })
    }
}
```

Tests that need a database call `dbtest.Open(t)` (`internal/database/dbtest`):
a fresh, fully migrated SQLite file per test, opened through the real
`database.Open`. The migrations run once per test binary and every test gets
a copy — running them per test costs over a second each under the race
detector, which CI uses. (`db_test.go` and the migration tests still migrate
for themselves: the migrations are what they test.) The frontend has no test
runner — `npm run lint` is the frontend gate.

Tests that need a device use `routeros/routerostest`: a fake RouterOS API
endpoint on loopback that accepts a login, records every command with its
words (attribute and query words alike) and answers with scripted rows, a
count for `=count-only=`, or a trap. The hygiene audit's device
personalities (`internal/hygiene/hygienetest`: a clean access point, a clean
48-port switch) script such a fake, and are also run through the real read
catalogue and rules without any socket. Time is always a fake clock — never
a sleep.

## 8. Git workflow

- Work on a **feature branch**, never commit directly to `main`.
- Open a **pull request to `main`**, and **wait for explicit merge approval** —
  do not self-merge.
- Commit / PR titles follow the observed conventional-ish style: a short
  scope-prefixed subject, e.g.

  ```
  Network health: stop flagging loop-protect "off" ports as errors (#32)
  Discovery: deep scan for non-adjacent devices (subnet sweep + unmanaged neighbors) (#31)
  Firmware: stop incomplete checks from blanking known versions + make Check All real (#29)
  ```

  i.e. `<Area>: <imperative summary> (#PR)`.

## 9. Coding conventions

**Backend (Go)**

- **Raw SQL, no ORM.** Keep all SQL in `internal/database/queries/`; handlers
  call query functions, never write SQL inline.
- **Wrap errors with context** at boundaries using `fmt.Errorf("doing X: %w",
  err)` (see `database.Open`); return bare `err` from thin query helpers.
- Handlers map errors to status codes via `writeError`; never leak internal
  error strings — return a short human message and log details server-side.
- Long-running goroutines take a `context.Context` and exit on `ctx.Done()`;
  guard per-item work with `recover()` where a panic must not kill the loop.

**Frontend (TypeScript)**

- `strict` TypeScript — no implicit `any`. Cast WS payloads to an explicit
  shape (`data as { … }`) since `useWebSocket` delivers `unknown`.
- Interactive pages/components are client components (`"use client";`).
- Reach the backend only through `lib/api.ts` and `lib/ws.ts`; do not hit
  `fetch` / `WebSocket` directly from components.
- Use the shadcn/base-ui primitives in `components/ui/` and the `render={}`
  composition prop (never `asChild`).
