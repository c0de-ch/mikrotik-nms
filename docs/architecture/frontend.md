# Frontend

Next.js App Router pages and shared client code. How-tos: [DEVELOPMENT.md](../DEVELOPMENT.md#6-frontend-how-tos).

## Stack

Next.js 16 (App Router) + React 19 + shadcn/ui (base-ui, not Radix) + Tailwind CSS v4.

## Route group

**Route group `(authenticated)/`** — protected layout with sidebar, redirects to `/login` if no token

## Pages

**Pages:** dashboard,

- alerts (`/alerts`: a note when the rules are not simply judged here by the instance that reads the devices — judged from what an edge sends with the notifications left to that edge, waiting for an edge's records to be current again, or not judged at all on a copy (`lib/alert-evaluation.ts`); open alerts with severity, duration, runbook link, Acknowledge and per-device 1 h / 24 h silences; active silences; resolved in the last 7 days; admins manage notification channels — add e-mail/webhook, Test, enable/disable — whose targets are write-only; an alert with a likely cause shows it open, with its findings, suggested fix and rollback steps folded; the sidebar shows the firing count via `useFiringAlertCount`),
- topology (node card-grid view built from neighbor data; the `cytoscape` deps in package.json are currently unused),
- devices (data table + CRUD — Add Device offers API-TLS with the certificate fingerprint; a sortable **Polling** column with the shared device-load badges — `ClassMeter`/`DeviceClassBadge`/`PausedBadge` in `src/components/devices/device-load.tsx`, helpers in `src/lib/device-load.ts` whose class tables mirror `internal/devclass` — plus `?class=` / `?polling=paused` filters next to `?status=`),
- device detail (`/devices/[id]` — a Load card (CPU/mem gauges, uptime, hardware facts, next inventory read) beside the **NMS polling** card (class scale, auto/light profile, gentler-only class override, Pause 1 h / 24 h / Resume, counter cadence + next reads from `device.polling.next_runs`, live-view limits, audit entries), a **Findings** card (`components/devices/findings-card.tsx` + `hygiene.tsx`: `useDeviceHygiene`, `HygieneFindingItem`, `FixSteps`, `FleetHygieneCard`) — the hygiene audit first (last audit / diagnose pass, the findings with why they matter and the suggested fix, read-only checks and "maintenance window" steps marked, **Audit now** / **Diagnose now** for admins with the hourly limit as their tooltip), then what the pollers noticed from `/devices/{id}/findings`; the CPU & NMS load tab ends with the same findings as "Device-side causes" —, a **Connection** dialog and the "TLS pin missing" badge/notice from `components/devices/device-connection.tsx` (helpers in `lib/device-tls.ts`), a **Harden** dialog for admins (`components/devices/hardening-wizard.tsx`, helpers in `lib/hardening.ts`: the device's hardening plan as numbered steps whose commands copy with the password in and show it masked; the password is generated in the browser — 24 letters and digits from `crypto.getRandomValues`, one typed instead must need no quoting — and exists only while the dialog is open; the pasted fingerprint and the password are tried with **Test the new login**, and **Switch** — `PUT /devices/{id}` — is offered only for exactly what passed; then the tighten step and, folded, the way back), and tabs **CPU & NMS load** (first and default; `components/devices/load-tab.tsx`: CPU with post-poll markers, NMS commands and wall time per minute, free memory, shaded gaps with their reason, reboot marks; ranges 1h…30d; CSS token `--load-nms`) / interfaces / neighbors),
- traffic (fleet-wide port analytics with URL-addressable drill-down — `?view=top|devices|flows&device=&iface=&range=`: top talkers ranked by avg/peak/bytes with sparklines, per-device port heatmap + ranked ports, port detail with Internet→port path strip, history chart + avg/peak/p95/volume stats, a behind-this-port panel (FDB clients, VLANs) and a **Top conversations** card when a flow point covers the port, and a Flows tab whose Source toggle switches between **Measured (flow export)** — point picker, measured Sankey, top sources/destinations/conversations/apps, coverage chart, exporter status + setup hints (`fsrc=flows&point=&remote=host|app`) — and **Estimated (port counters)**, the Sankey from port counters + topology (`fsrc=counters`); ranges live|15m|1h|6h|24h|7d|30d; live via WS `traffic.ports` / `flows.flushed`; the port-detail `live` range asks `/devices/{id}/live-limits`, streams at the class period, and where the device may not stream for the user (weak device, pause, lease taken) shows `traffic.ports` snapshot points with "Live view is limited on weak devices — one reading every N s", N = the device's own counter cadence; the Live control reads "Live 15 s" / "Live 60 s" / "Live paused" from `/devices/{id}/live-limits` before anyone clicks; snapshot-age hints turn amber ("hold") when a device is paused or stale, and paused devices add no snapshot points),
- map (`/map`: topology canvas whose link overlay and port grid come from the port-counter snapshot with an "updated N s ago" hint — no device I/O; node positions an admin drags, or a layout an admin picks, are saved for every user in `map_positions` via `/topology/positions` — saved nodes stay put, new ones are laid out around them, "Reset layout" forgets them),
- firmware (bulk upgrade with real-time progress via WS plus the stored job state — `GET /firmware/upgrade/{jobId}` every 3 s while a job runs, since a job whose login is refused ends before the page has subscribed; upgrade / channel / RouterBOARD ask for the RouterOS login in `components/firmware/device-credentials-dialog.tsx` — password cleared on submit, never persisted — then run through `withFreshAuth`; the header shows when the release feed was last fetched),
- wifi (per-AP client list + roam timeline + live event feed),
- clients (the `mac_lookup` cache with "updated N ago", re-read every 60 s; a **Refresh** button starts `POST /clients/refresh` and shows the server's 5-minute limit as a countdown — the page never scans on its own),
- connectivity (internet ping targets — IPv4/IPv6/hostname, optional per-VLAN source — + per-client watches, each pinging from the NMS host or, chosen per target, a C3 device — the "Pings from" column, a notice when the host may not ping, and the source of each chart point and traceroute: latency/loss/jitter charts, wireless signal history, a correlated event timeline of wifi roams + port events for root-causing dropoffs, on-demand/auto-captured traceroutes, and scheduled router-side download speed tests; live via WS `connectivity.*`),
- network-health (a **Configuration hygiene** card with the fleet's audit findings, bridge/STP state + per-port state + recent loop/flap/port events; the fix hints in `lib/health-hints.ts` follow fixed rules — **a device-changing command is shown only for the port the finding names and only when its role is access or wireless**, per-port commands name the port (never a bare `[find]`), steps that interrupt traffic carry `window` and render a "maintenance window" tag),
- vlans (VLAN×device tagged/untagged matrix + per-VLAN port detail + admin-editable VLAN labels),
- users (admin),
- settings (admin: polling intervals, retention, dark mode, Kea Control Agent URL, DNS servers, port-monitoring filter/thresholds, traffic analytics intervals/retention, flow collector knobs + flow-history purge)

## API client

**`src/lib/api.ts`** — typed API client for all REST endpoints

## WebSocket client

**`src/lib/ws.ts`** — WebSocket client with auto-reconnect and topic subscription

## Auth state

**`src/context/auth.tsx`** — auth state management (login, setup, refresh, logout, `reauthenticate`); `src/components/auth/fresh-auth.tsx` (`FreshAuthProvider` in the authenticated layout, `useFreshAuth()` → `withFreshAuth(action)`) runs an action and, on `ApiError.code === "reauth_required"`, asks for the password, logs in again and repeats it once — wrap every call to an endpoint behind `RequireFreshAuth` in it

## WebSocket hook

**`src/hooks/use-websocket.ts`** — React hook for subscribing to WS topics with shared connection; `{ pauseWhenHidden: true }` drops the subscription while the browser tab is hidden (`usePageVisible`) — used by the per-port live stream, whose subscribers make the device sample, so a background tab gives its lease back

## base-ui composition

shadcn/ui in this project uses **base-ui** (not Radix). Use `render={<Component />}` instead of `asChild` for composition.

## JSX whitespace bug

JSX text: Next 16.2's SWC drops the leading space of a **multi-line** text node that contains an HTML entity (`</span> with this⏎device&apos;s …` renders "…</span>with this"). Put an explicit `{" "}` after the element in that case.

## API base URL

Frontend API/WS base is **same-origin by default** (the reverse proxy serves `/api/*`); `NEXT_PUBLIC_API_URL`/`NEXT_PUBLIC_WS_URL` are optional build-time overrides for split-origin deployments only — leave them empty otherwise (a stale baked URL breaks every page with "Failed to fetch"). `next dev` on port 3000 auto-targets `<hostname>:8080`. Network-level fetch failures surface as `ApiError(0, …)` naming the resolved target.
