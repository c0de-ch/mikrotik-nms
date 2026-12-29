# Golden tests, toolchain, deploy

The simulated-hour golden tests, fuzzing, the pinned Go toolchain and the deploy paths.

## Golden call plans: command

**Golden call plans:** `cd backend && go test ./internal/poller -run TestCallPlan` compares what the scheduled loops send five fake devices in a simulated hour with `internal/poller/testdata/callplan/*.golden`; add `-update` to rewrite them (see [Key patterns](#golden-call-plans-how-they-work) — a changed golden file is a change in what devices are sent)

## Golden call plans: how they work

**Golden call plans** (`backend/internal/poller/callplan_*_test.go`): `TestCallPlans` runs every scheduled device-reading loop, wired as `Manager.Start` wires them, for **one simulated hour** from a restart against five `hygienetest` personalities on `routerostest` fakes (real pool and sessions: the record is what went over the wire; each loop keeps its start delay and sleep on a simulated clock, no jitter, a command takes no time). `testdata/callplan/<id>.golden` (`sw48` and `ap-ac` C1, `sw24` C2, `ap-ax` and `rtr` C3) lists what the device was sent: totals, one line per distinct command with its count and cadence, commands per minute, the first ten minutes.

**A changed golden file is a change in what devices are sent** — review it as the device's side of the PR; rewrite with `go test ./internal/poller -run TestCallPlan -update` (or `UPDATE_GOLDEN=1`). The test also holds each device to a budget (`planBudgets`, never above `devclass.BudgetOf`), requires every `print` to carry a `.proplist` or `=count-only=` (`printsWithoutProplist` lists today's exceptions) and fails on a command a personality has no answer for (teach the fixture). The harness repeats `Manager.Start` and each loop's run function by hand (`(*callPlan).wire`; the central jobs through `Scheduler.Step` on the scheduler `NewManager` built), and `TestCallPlanWiringIsPinned` pins those functions (`wiring.golden`): **a loop added, rewired or given another start delay or sleep must be mirrored in `wire`**.

Not covered: flow collector, speed tests, traceroutes, firmware jobs, live streams, on-demand API paths. Linux only (one loopback address per fake).

## Golden DB state: command

**Golden DB state:** `cd backend && go test ./internal/poller -run TestDBState` compares what the loops store in that same hour with `internal/poller/testdata/dbstate/*.golden`; add `-update` to rewrite them (see [Key patterns](#golden-db-state-how-it-works) — a changed golden file is a change in what the pollers store); `-run TestDBStateV2` does the same for the hour under ingest semantics v2 (`testdata/dbstate-v2/`, see [Ingest semantics](ingest.md#ingest-semantics-v1--v2))

## Golden DB state: how it works

**Golden DB state** (`backend/internal/poller/dbstate_test.go`): `TestDBState` dumps what the loops stored in **the same simulated hour** — `fleetHourOf` runs it once per test binary for both tests (`sync.Once`) — into `testdata/dbstate/<table>.golden`, one file per table a loop writes, each headed by the code that writes it (`dbTables`), plus `tables.golden`: every table of the schema with its row count, the empty ones with the reason (`dbEmptyTables`), and the wall-clock columns. Normalised as each header states: simulated times as offsets (`+00:05:00`), wall-clock times as `<sqlite-now>` (CURRENT_TIMESTAMP) / `<wall-clock>` (Go's `time.Now()`) — `wallClockColumns`, checked against the values, is exactly what v2 ingest semantics (observed_at) changes — UUIDs as `<uuid-n>`, AUTOINCREMENT ids left out where the insert order is random (`unstable`), REAL with three decimals, JSON with sorted keys; a table above 500 rows (`port_stats_1m`) is a summary plus a few series in full.

Seed-only columns and tables are checked unchanged. So that those paths store real rows, the fakes' counters, CPU, free memory and uptime move with the simulated clock (`callplan_motion_test.go`: each port at its personality's `Bps` on average, a few drop/error episodes, values only — the call plans do not change), and the harness installs the device-load observer on the simulated clock (`simObserver`; `device_minutes.nms_cmds` must equal the call plan's commands per minute). **A changed DB-state golden file is a change in what the pollers store** — the refactor PRs of M1 must leave their rows byte-identical (a header may change when the PR moves the write: keep `dbTables`' writer names current); rewrite with `go test ./internal/poller -run TestDBState -update` (or `UPDATE_GOLDEN=1`) and review the diff.

A failure names the table and the columns that changed. **`TestDBStateV2`** runs the same hour as an edge runs it — `MIKROTIK_NMS_INGEST_SEMANTICS=v2` and `MIKROTIK_NMS_EDGE_OUTBOX=on` (`fleetHourV2Of`, its own `sync.Once`; ≈45 s more under `-race`) — into `testdata/dbstate-v2/` (`v2Catalogue`: every wall-clock column but `centralWallClock`'s on the simulated clock): the diff between the two directories is what v2 changes — times, and the columns the minute merge goes by (`rx_packets`/`tx_packets`, `uptime_at`: NULL under v1) — plus the outbox, shown as `edge_outbox.golden`: the hour's records by kind (**a changed count is a change in what an edge sends central**); the hour's outbox is then replayed into a second database (`TestTheHoursOutboxGivesCentralTheSameDatabase`, see [The edge link](edge-link.md#the-uplink)), and `TestIngestV2SendsTheDevicesTheSame` holds the v2 hour's call plans to the v1 hour's, command for command.

## Fuzzing the flow decoder

**Fuzz the flow decoder:** `make fuzz-flow` (60 s of `FuzzDecode`; the seed corpus also runs in plain `go test`)

## Fuzzing the RouterOS reply reader

**Fuzz the RouterOS reply reader:** `make fuzz-ros` (60 s of `FuzzSentence` in `internal/routeros`; its seeds also run in plain `go test`). `make test` and CI also run the vendored library's own tests (`cd backend/third_party/go-routeros && go test ./...`)

## Replaying synthetic flows

**Replay synthetic flows (dev):** `cd backend && go run ./cmd/flowreplay -to 127.0.0.1:2055 -scenario lab` — RouterOS IPFIX from 127.0.0.2 + OPNsense NetFlow v9 from 127.0.0.3 (+ an unknown sender 127.0.0.4) with current timestamps; the backend needs `MIKROTIK_NMS_FLOW_LISTEN` and exporters for those addresses (`-mix` adds a multi-host mix of lab hosts talking to common internet services, `-skip-templates` tests persisted templates, `-dir` replays `MIKROTIK_NMS_FLOW_CAPTURE_DIR` captures)

## Go toolchain

**Go toolchain:** the `toolchain` line of `backend/go.mod` is the one Go every build path uses, each pinning it itself — `deploy/lxc/install.sh` and `deploy/webhook-agent/install.sh` (`GO_VERSION` + the archives' sha256 from `https://go.dev/dl/?mode=json`; `--skip-deps` still installs it), the `golang:` builder of `Dockerfile.backend`, CI (`setup-go` ≥ v6 reads it); all build with `GOTOOLCHAIN=local`. Bump them together: `go test ./internal/toolchain` fails otherwise

## Plain Kubernetes manifests

**K8s:** `kubectl apply -f deploy/k8s/` (edit `secret.yaml`, `ingress.yaml` and the `MIKROTIK_NMS_ALLOWED_TARGET_CIDRS` in `configmap.yaml` first — the backend refuses to start with polling on and an empty allow-list)

## Helm chart

**Helm chart (the central part on a cluster):** `helm lint deploy/helm/mikrotik-nms -f deploy/helm/mikrotik-nms/ci/test-values.yaml` and `helm template mikrotik-nms deploy/helm/mikrotik-nms -f …/ci/test-values.yaml`; **a chart change needs a new `version` in `Chart.yaml`** (CI's `helm.yml` fails the PR otherwise: CD publishes a chart only when its version is new)

## Continuous deploy to the LXC

Continuous deploy to the LXC has two complementary paths: a **HMAC webhook agent** (`backend/cmd/deploy-agent` + `deploy/webhook-agent/`) and a **self-hosted GitHub Actions runner** (`deploy/lxc/runner-install.sh` + `.github/workflows/deploy-lxc.yml`). Both call `install.sh --skip-deps`; the runner path is gated by a narrow sudoers grant to `/usr/local/sbin/mikrotik-nms-deploy` (a wrapper that validates the workspace before forwarding to the installer).
