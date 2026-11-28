"use client";

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { AreaChart, Area, XAxis, YAxis, CartesianGrid, Tooltip, ResponsiveContainer } from "recharts";
import { Globe, Loader2, Monitor, Pencil, Play, Plus, Radar, Router, Server, Trash2 } from "lucide-react";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Dialog,
  DialogContent,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import { useAuth } from "@/context/auth";
import {
  api,
  type Device,
  type DeviceAddress,
  type HostProberState,
  type LoopEvent,
  type NetworkClient,
  type PingSample,
  type PingTarget,
  type ProbeFrom,
  type SpeedSample,
  type SpeedTest,
  type TracerouteRun,
  type WifiHistoryEntry,
} from "@/lib/api";
import { useWebSocket } from "@/hooks/use-websocket";
import { deviceStatusLabel } from "@/lib/status";
import { budgetClass, canRunProbes } from "@/lib/device-load";
import { toast } from "sonner";

// ----- status derivation (per wire contract) --------------------------------

type TargetStatus = "ok" | "degraded" | "down" | "away" | "nodata";

// away_since: the watched client is not on the network -> "away" (gray).
// Any other error != "" means the probe could not run -> "no data" (gray).
// 100% loss -> down (red). Any loss or avg RTT above 150 ms -> degraded.
function statusOf(s: PingSample | null | undefined): TargetStatus {
  if (!s) return "nodata";
  if (s.away_since) return "away";
  if (s.error) return "nodata";
  if (s.loss_pct >= 100) return "down";
  if (s.loss_pct > 0 || (s.rtt_avg_ms !== null && s.rtt_avg_ms > 150)) return "degraded";
  return "ok";
}

function StatusBadge({ sample }: { sample: PingSample | null }) {
  switch (statusOf(sample)) {
    case "ok":
      return <Badge className="bg-green-100 text-green-700">ok</Badge>;
    case "degraded":
      return <Badge className="bg-amber-100 text-amber-700">degraded</Badge>;
    case "down":
      return <Badge className="bg-red-100 text-red-700">down</Badge>;
    case "away":
      return (
        <Badge
          className="bg-muted text-muted-foreground"
          title="No switch or access point has listed the client since then, so nothing is pinged."
        >
          away since {formatDateTime(sample!.away_since!)}
        </Badge>
      );
    default:
      return (
        <Badge className="bg-muted text-muted-foreground" title={sample?.error || undefined}>
          no data
        </Badge>
      );
  }
}

// ----- small formatting helpers (duplicated per page, repo pattern) ---------

function formatMs(v: number | null | undefined): string {
  if (v === null || v === undefined) return "—";
  return `${v.toFixed(1)} ms`;
}

function lossColor(pct: number): string {
  if (pct >= 100) return "text-red-600";
  if (pct > 0) return "text-amber-600";
  return "text-green-600";
}

// formatLoss rounds loss_pct for display — backend fallback paths can produce
// repeating decimals like 33.33333333333333.
function formatLoss(pct: number): string {
  const rounded = Math.round(pct * 10) / 10;
  return `${Number.isInteger(rounded) ? rounded.toFixed(0) : rounded.toFixed(1)}%`;
}

// formatMbps renders a measured throughput like "87.4 Mbps"; em-dash for
// failed samples (mbps null).
function formatMbps(v: number | null | undefined): string {
  if (v === null || v === undefined) return "—";
  return `${v.toFixed(1)} Mbps`;
}

function timeAgo(dateStr: string): string {
  const diff = Date.now() - new Date(dateStr).getTime();
  const mins = Math.floor(diff / 60000);
  if (mins < 1) return "just now";
  if (mins < 60) return `${mins}m ago`;
  const hrs = Math.floor(mins / 60);
  if (hrs < 24) return `${hrs}h ${mins % 60}m ago`;
  return `${Math.floor(hrs / 24)}d ago`;
}

// formatDateTime renders an ISO date string as "dd.mm.yyyy HH:mm" in 24h
// format using the user's local timezone.
function formatDateTime(dateStr: string): string {
  const d = new Date(dateStr);
  const dd = String(d.getDate()).padStart(2, "0");
  const mm = String(d.getMonth() + 1).padStart(2, "0");
  const yyyy = d.getFullYear();
  const hh = String(d.getHours()).padStart(2, "0");
  const min = String(d.getMinutes()).padStart(2, "0");
  return `${dd}.${mm}.${yyyy} ${hh}:${min}`;
}

// ----- detail-dialog ranges --------------------------------------------------

type RangeKey = "1h" | "6h" | "24h" | "7d";
const rangeKeys: RangeKey[] = ["1h", "6h", "24h", "7d"];
const rangeMs: Record<RangeKey, number> = {
  "1h": 3_600_000,
  "6h": 6 * 3_600_000,
  "24h": 24 * 3_600_000,
  "7d": 7 * 24 * 3_600_000,
};

// Axis labels: include the day for the longer ranges, plain time otherwise.
function timeLabel(dateStr: string, range: RangeKey): string {
  const d = new Date(dateStr);
  if (range === "24h" || range === "7d") {
    const dd = String(d.getDate()).padStart(2, "0");
    const mm = String(d.getMonth() + 1).padStart(2, "0");
    const hh = String(d.getHours()).padStart(2, "0");
    const min = String(d.getMinutes()).padStart(2, "0");
    return `${dd}.${mm} ${hh}:${min}`;
  }
  return d.toLocaleTimeString();
}

// Speed-test detail ranges. Speed samples are sparse (default schedule is
// every 6h), so the ranges are day-scale and the axis always shows the day.
type SpeedRangeKey = "24h" | "7d" | "30d";
const speedRangeKeys: SpeedRangeKey[] = ["24h", "7d", "30d"];
const speedRangeMs: Record<SpeedRangeKey, number> = {
  "24h": 24 * 3_600_000,
  "7d": 7 * 24 * 3_600_000,
  "30d": 30 * 24 * 3_600_000,
};

function speedTimeLabel(dateStr: string): string {
  const d = new Date(dateStr);
  const dd = String(d.getDate()).padStart(2, "0");
  const mm = String(d.getMonth() + 1).padStart(2, "0");
  const hh = String(d.getHours()).padStart(2, "0");
  const min = String(d.getMinutes()).padStart(2, "0");
  return `${dd}.${mm} ${hh}:${min}`;
}

const quickFillSpeedUrls = [
  // Cloudflare's __down endpoint 403s at bytes >= 100000000, so the largest
  // request it serves is one byte short of 100 MB.
  { label: "Cloudflare 100 MB", url: "https://speed.cloudflare.com/__down?bytes=99999999" },
  // speed.hetzner.de is gone; Hetzner serves test files per datacenter now.
  { label: "Hetzner 100 MB", url: "https://fsn1-speed.hetzner.com/100MB.bin" },
  { label: "Cloudflare 10 MB", url: "https://speed.cloudflare.com/__down?bytes=10000000" },
];

// One row of the correlated event list (wifi + network-health merged).
interface MergedEvent {
  key: string;
  source: "wifi" | "network";
  event: string;
  severity: string;
  text: string;
  recorded_at: string;
}

function eventBadge(ev: MergedEvent) {
  if (ev.source === "wifi") {
    switch (ev.event) {
      case "join":
        return <Badge className="bg-green-100 text-green-700">join</Badge>;
      case "leave":
        return <Badge className="bg-red-100 text-red-700">leave</Badge>;
      case "roam":
        return <Badge className="bg-blue-100 text-blue-700">roam</Badge>;
      default:
        return <Badge variant="secondary">{ev.event}</Badge>;
    }
  }
  const cls = ev.severity === "critical" ? "bg-red-100 text-red-700" : "bg-amber-100 text-amber-700";
  return <Badge className={cls}>{ev.event}</Badge>;
}

const quickAddTargets = [
  { label: "Cloudflare", address: "1.1.1.1" },
  { label: "Google", address: "8.8.8.8" },
];

// ProbeFromChoice picks where a target pings from: the NMS host's own ICMP
// socket, or a RouterOS device (/ping over the API). A toggle pair like the
// range buttons.
function ProbeFromChoice({ value, onChange }: { value: ProbeFrom; onChange: (v: ProbeFrom) => void }) {
  return (
    <div className="flex flex-wrap gap-2" role="group" aria-label="Pings from">
      <Button
        type="button"
        size="sm"
        variant={value === "host" ? "default" : "outline"}
        aria-pressed={value === "host"}
        onClick={() => onChange("host")}
      >
        <Server className="mr-1.5 h-3.5 w-3.5" />
        NMS host
      </Button>
      <Button
        type="button"
        size="sm"
        variant={value === "device" ? "default" : "outline"}
        aria-pressed={value === "device"}
        onClick={() => onChange("device")}
      >
        <Router className="mr-1.5 h-3.5 w-3.5" />
        A RouterOS device
      </Button>
    </div>
  );
}

// proberBlocked: the NMS host cannot ping (its ping sockets are refused or
// missing) — "off" is the instance's polling-off banner's to say.
function proberBlocked(p: HostProberState | null): boolean {
  return !!p && (p.status === "not_permitted" || p.status === "unsupported" || p.status === "error");
}

export default function ConnectivityPage() {
  const { token, user } = useAuth();
  const isAdmin = user?.role === "admin";

  const [targets, setTargets] = useState<PingTarget[]>([]);
  const [devices, setDevices] = useState<Device[]>([]);
  const [clients, setClients] = useState<NetworkClient[]>([]);
  const [running, setRunning] = useState<Set<string>>(new Set());
  const [speedtests, setSpeedtests] = useState<SpeedTest[]>([]);
  // Whether the NMS host can ping; null = not known (yet).
  const [prober, setProber] = useState<HostProberState | null>(null);

  // Add / edit / delete dialog state
  const [addInternetOpen, setAddInternetOpen] = useState(false);
  const [internetForm, setInternetForm] = useState({
    label: "",
    address: "",
    device_id: "",
    src_interface: "",
    src_address: "",
    probe_from: "host" as ProbeFrom,
  });
  const [watchOpen, setWatchOpen] = useState(false);
  const [watchForm, setWatchForm] = useState({
    mac: "",
    freeMac: "",
    label: "",
    device_id: "",
    probe_from: "host" as ProbeFrom,
  });
  const [editTarget, setEditTarget] = useState<PingTarget | null>(null);
  const [editForm, setEditForm] = useState({
    label: "",
    address: "",
    device_id: "",
    enabled: true,
    src_interface: "",
    src_address: "",
    probe_from: "host" as ProbeFrom,
  });
  const [confirmDelete, setConfirmDelete] = useState<PingTarget | null>(null);

  // Interface names of the device selected in the add/edit internet-target
  // dialog — feeds the source-interface <datalist> so vlan88 etc. autocomplete.
  const [ifaceNames, setIfaceNames] = useState<string[]>([]);

  // Speed-test dialog state
  const [speedDialogOpen, setSpeedDialogOpen] = useState(false);
  const [editingSpeed, setEditingSpeed] = useState<SpeedTest | null>(null);
  const [speedForm, setSpeedForm] = useState({
    device_id: "",
    url: "",
    src_address: "",
    label: "",
    enabled: true,
  });
  // The selected device's configured addresses (live from the device) for the
  // source picker. null = not loaded (loading, failed, or no device chosen) —
  // the dialog falls back to a free-text input then.
  const [speedAddrs, setSpeedAddrs] = useState<DeviceAddress[] | null>(null);
  const [speedAddrsError, setSpeedAddrsError] = useState("");

  useEffect(() => {
    setSpeedAddrs(null);
    setSpeedAddrsError("");
    if (!speedDialogOpen || !speedForm.device_id || !token) return;
    let cancelled = false;
    api.devices
      .addresses(token, speedForm.device_id)
      .then((addrs) => {
        if (!cancelled) setSpeedAddrs(addrs);
      })
      .catch((err) => {
        if (!cancelled) setSpeedAddrsError(err instanceof Error ? err.message : "failed to load");
      });
    return () => {
      cancelled = true;
    };
  }, [speedDialogOpen, speedForm.device_id, token]);
  const [confirmDeleteSpeed, setConfirmDeleteSpeed] = useState<SpeedTest | null>(null);
  // Run-now spinners: test ids with a run in flight, resolved by a matching
  // "connectivity.speed" WS sample or the per-test timeout below.
  const [runningSpeed, setRunningSpeed] = useState<Set<string>>(new Set());
  const speedRunTimers = useRef<Map<string, ReturnType<typeof setTimeout>>>(new Map());

  // Detail dialog state
  const [detailTarget, setDetailTarget] = useState<PingTarget | null>(null);
  const [range, setRange] = useState<RangeKey>("6h");
  const [detailLoading, setDetailLoading] = useState(false);
  // Monotonic id of the newest detail fetch; stale responses bail out.
  const detailSeqRef = useRef(0);
  // Chronological (oldest-first) so live samples append at the end.
  const [detailPings, setDetailPings] = useState<PingSample[]>([]);
  const [detailSignals, setDetailSignals] = useState<{ recorded_at: string; signal_dbm: number | null }[]>([]);
  const [detailWifiEvents, setDetailWifiEvents] = useState<WifiHistoryEntry[]>([]);
  const [detailNetEvents, setDetailNetEvents] = useState<LoopEvent[]>([]);

  // Traceroute state for the internet-target detail dialog. Runs are
  // newest-first; selectedTraceId null means "show the newest run" so a
  // freshly-arrived run is displayed without clobbering an explicit choice.
  const [traceRuns, setTraceRuns] = useState<TracerouteRun[]>([]);
  const [selectedTraceId, setSelectedTraceId] = useState<number | null>(null);
  const [traceRunning, setTraceRunning] = useState(false);
  const traceTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  // True while a run started from THIS client is pending. The WS handler only
  // resets the dropdown selection to "newest" for such manual runs — passive
  // viewers reading an older run keep their selection when loss-triggered
  // auto-captures arrive.
  const traceRunPendingRef = useRef(false);
  // Current detail target, readable from timer callbacks without stale closures.
  const detailTargetRef = useRef<PingTarget | null>(null);

  // Speed-test detail dialog (separate seq guard, same stale-response rules
  // as detailSeqRef).
  const [detailSpeed, setDetailSpeed] = useState<SpeedTest | null>(null);
  const [speedRange, setSpeedRange] = useState<SpeedRangeKey>("7d");
  const [speedDetailLoading, setSpeedDetailLoading] = useState(false);
  const speedSeqRef = useRef(0);
  // Chronological (oldest-first) so live samples append at the end.
  const [detailSpeedSamples, setDetailSpeedSamples] = useState<SpeedSample[]>([]);

  useEffect(() => {
    detailTargetRef.current = detailTarget;
  }, [detailTarget]);

  const clearTraceTimer = useCallback(() => {
    if (traceTimerRef.current) {
      clearTimeout(traceTimerRef.current);
      traceTimerRef.current = null;
    }
  }, []);

  // Clear all pending run timeouts on unmount so they don't toast after leave.
  useEffect(() => {
    const timers = speedRunTimers.current;
    return () => {
      timers.forEach((t) => clearTimeout(t));
      timers.clear();
      clearTraceTimer();
    };
  }, [clearTraceTimer]);

  const load = useCallback(() => {
    if (!token) return;
    Promise.all([
      api.connectivity.targets(token),
      api.devices.list(token),
      api.connectivity.speedtests(token),
      api.connectivity.prober(token).catch(() => null),
    ])
      .then(([t, d, st, p]) => {
        setTargets(t ?? []);
        setDevices(d ?? []);
        setSpeedtests(st ?? []);
        setProber(p);
      })
      .catch(console.error);
  }, [token]);

  useEffect(() => {
    load();
    const t = setInterval(load, 30_000);
    return () => clearInterval(t);
  }, [load]);

  // Client list for the watch picker — cached snapshot, loaded once.
  useEffect(() => {
    if (!token) return;
    api.clients
      .cached(token)
      .then((res) => setClients(res.clients ?? []))
      .catch(console.error);
  }, [token]);

  // Interface autocomplete for the source-interface input: refetch whenever
  // the device chosen in the add/edit internet-target dialog changes. Errors
  // are ignored — the field stays a free-form text input either way. A
  // target that pings from the host has no source box.
  const ifaceDeviceId = addInternetOpen
    ? internetForm.probe_from === "device"
      ? internetForm.device_id
      : ""
    : editTarget?.kind === "internet" && editForm.probe_from === "device"
      ? editForm.device_id
      : "";
  useEffect(() => {
    if (!token || !ifaceDeviceId) {
      setIfaceNames([]);
      return;
    }
    let cancelled = false;
    api.devices
      .interfaces(token, ifaceDeviceId)
      .then((ifs) => {
        if (!cancelled) setIfaceNames((ifs ?? []).map((i) => i.name));
      })
      .catch(() => {});
    return () => {
      cancelled = true;
    };
  }, [token, ifaceDeviceId]);

  // Live samples: update the matching target's last_sample (and cached IP for
  // client targets) and, if the detail dialog shows that target, append a point.
  useWebSocket(
    "connectivity.sample",
    useCallback(
      (data: unknown) => {
        const s = data as PingSample;
        if (!s?.target_id) return;
        setTargets((prev) =>
          prev.map((t) =>
            t.id === s.target_id ? { ...t, last_sample: s, address: s.address || t.address } : t,
          ),
        );
        if (detailTarget && detailTarget.id === s.target_id) {
          // Cap matches the fetch limit: a smaller cap would truncate the
          // fetched history (e.g. a 7d range) on the first live append. The
          // array resets on every openDetail/range change, so growth while the
          // dialog is open is one sample per poll cycle.
          setDetailPings((prev) => [...prev, s].slice(-10000));
        }
      },
      [detailTarget],
    ),
  );

  // Speed-test results arrive async (run-now and the scheduled poller both
  // publish here after persisting): update the matching test's last_sample,
  // resolve a pending run-now spinner, and append to an open detail chart.
  useWebSocket(
    "connectivity.speed",
    useCallback(
      (data: unknown) => {
        const s = data as SpeedSample;
        if (!s?.test_id) return;
        setSpeedtests((prev) => prev.map((t) => (t.id === s.test_id ? { ...t, last_sample: s } : t)));
        const timer = speedRunTimers.current.get(s.test_id);
        if (timer) {
          // This client triggered the run — surface the result.
          clearTimeout(timer);
          speedRunTimers.current.delete(s.test_id);
          if (s.error) {
            toast.error(`Speed test failed: ${s.error}`);
          } else {
            toast.success(`Speed test finished: ${formatMbps(s.mbps)}`);
          }
        }
        setRunningSpeed((prev) => {
          if (!prev.has(s.test_id)) return prev;
          const next = new Set(prev);
          next.delete(s.test_id);
          return next;
        });
        if (detailSpeed && detailSpeed.id === s.test_id) {
          setDetailSpeedSamples((prev) => [...prev, s].slice(-5000));
        }
      },
      [detailSpeed],
    ),
  );

  // Traceroute runs (manual and loss-triggered auto-captures alike) — prepend
  // to the open detail dialog and resolve a pending run spinner.
  useWebSocket(
    "connectivity.traceroute",
    useCallback(
      (data: unknown) => {
        const run = data as TracerouteRun;
        if (!run?.target_id) return;
        if (!detailTarget || detailTarget.id !== run.target_id) return;
        setTraceRuns((prev) => [run, ...prev].slice(0, 50));
        // Only jump to the fresh run when this client started one (null
        // selection means "newest"). Otherwise preserve an explicit dropdown
        // choice — loss-triggered auto-captures must not clobber it mid-read.
        if (traceRunPendingRef.current) {
          traceRunPendingRef.current = false;
          setSelectedTraceId(null);
        }
        setTraceRunning(false);
        clearTraceTimer();
      },
      [detailTarget, clearTraceTimer],
    ),
  );

  // ----- detail data ---------------------------------------------------------

  const loadDetail = useCallback(async () => {
    if (!token || !detailTarget) return;
    // Guard against out-of-order responses: switching 7d -> 1h quickly can
    // resolve the light 1h query first, then the stale 7d response would
    // overwrite it. Only the newest request may apply its results.
    const seq = ++detailSeqRef.current;
    setDetailLoading(true);
    const from = new Date(Date.now() - rangeMs[range]).toISOString();
    try {
      if (detailTarget.kind === "client") {
        const tl = await api.connectivity.clientTimeline(token, detailTarget.mac_address, from);
        if (seq !== detailSeqRef.current) return;
        setDetailPings([...(tl.pings ?? [])].reverse());
        setDetailSignals([...(tl.signals ?? [])].reverse());
        setDetailWifiEvents(tl.wifi_events ?? []);
        setDetailNetEvents(tl.network_events ?? []);
      } else {
        const samples = await api.connectivity.samples(token, detailTarget.id, { from, limit: 10000 });
        if (seq !== detailSeqRef.current) return;
        setDetailPings([...(samples ?? [])].reverse());
        setDetailSignals([]);
        setDetailWifiEvents([]);
        setDetailNetEvents([]);
      }
    } catch (e) {
      if (seq === detailSeqRef.current) {
        toast.error(e instanceof Error ? e.message : "Failed to load samples");
      }
    } finally {
      if (seq === detailSeqRef.current) {
        setDetailLoading(false);
      }
    }
  }, [token, detailTarget, range]);

  useEffect(() => {
    loadDetail();
  }, [loadDetail]);

  // Recent traceroute runs for the open internet-target detail dialog.
  useEffect(() => {
    if (!token || !detailTarget || detailTarget.kind !== "internet") return;
    let cancelled = false;
    api.connectivity
      .traceroutes(token, detailTarget.id, 10)
      .then((runs) => {
        if (!cancelled) setTraceRuns(runs ?? []);
      })
      .catch(console.error);
    return () => {
      cancelled = true;
    };
  }, [token, detailTarget]);

  const openDetail = (t: PingTarget) => {
    setDetailPings([]);
    setDetailSignals([]);
    setDetailWifiEvents([]);
    setDetailNetEvents([]);
    setTraceRuns([]);
    setSelectedTraceId(null);
    setTraceRunning(false);
    traceRunPendingRef.current = false;
    clearTraceTimer();
    setRange("6h");
    setDetailTarget(t);
  };

  const closeDetail = () => {
    setDetailTarget(null);
    setTraceRunning(false);
    traceRunPendingRef.current = false;
    clearTraceTimer();
  };

  // ----- speed-test detail ----------------------------------------------------

  const loadSpeedDetail = useCallback(async () => {
    if (!token || !detailSpeed) return;
    // Same stale-response guard as loadDetail, with its own sequence counter.
    const seq = ++speedSeqRef.current;
    setSpeedDetailLoading(true);
    const from = new Date(Date.now() - speedRangeMs[speedRange]).toISOString();
    try {
      const samples = await api.connectivity.speedtestSamples(token, detailSpeed.id, { from, limit: 5000 });
      if (seq !== speedSeqRef.current) return;
      setDetailSpeedSamples([...(samples ?? [])].reverse());
    } catch (e) {
      if (seq === speedSeqRef.current) {
        toast.error(e instanceof Error ? e.message : "Failed to load speed samples");
      }
    } finally {
      if (seq === speedSeqRef.current) {
        setSpeedDetailLoading(false);
      }
    }
  }, [token, detailSpeed, speedRange]);

  useEffect(() => {
    loadSpeedDetail();
  }, [loadSpeedDetail]);

  const openSpeedDetail = (st: SpeedTest) => {
    setDetailSpeedSamples([]);
    setSpeedRange("7d");
    setDetailSpeed(st);
  };

  // Where a sample or a traceroute was taken from, for the charts and the
  // traceroute picker: the NMS host, its device by name, or "a device" (rows
  // from before host pings, or a device since deleted).
  const deviceNameOf = useCallback(
    (id: string) => {
      const d = devices.find((x) => x.id === id);
      return d ? d.identity || d.address : "";
    },
    [devices],
  );
  const sourceOf = useCallback(
    (s: { probe_from: ProbeFrom | ""; device_id: string }) =>
      s.probe_from === "host" ? "NMS host" : deviceNameOf(s.device_id) || "a device",
    [deviceNameOf],
  );

  // Failed probes (error != "") chart as loss 100 / rtt null so outages are
  // visible in the loss chart instead of silently missing — but not a client
  // that is away: nothing was pinged, so the chart has a gap. Each point says
  // where it was taken from: a target moved to the host measures another
  // path from then on.
  const chartData = useMemo(
    () =>
      detailPings.map((s) => ({
        time: timeLabel(s.recorded_at, range),
        rtt: s.error ? null : s.rtt_avg_ms,
        loss: s.away_since ? null : s.error ? 100 : s.loss_pct,
        from: sourceOf(s),
      })),
    [detailPings, range, sourceOf],
  );

  const signalData = useMemo(
    () =>
      detailSignals.map((s) => ({
        time: timeLabel(s.recorded_at, range),
        signal: s.signal_dbm,
      })),
    [detailSignals, range],
  );

  // Failed speed tests chart as null so the line gaps instead of dropping to 0.
  const speedChartData = useMemo(
    () =>
      detailSpeedSamples.map((s) => ({
        time: speedTimeLabel(s.recorded_at),
        mbps: s.error ? null : s.mbps,
      })),
    [detailSpeedSamples],
  );

  // The traceroute run shown in the detail dialog: an explicit selection, or
  // the newest run when none is selected (selectedTraceId null).
  const displayedTraceRun = useMemo(
    () => traceRuns.find((r) => r.id === selectedTraceId) ?? traceRuns[0] ?? null,
    [traceRuns, selectedTraceId],
  );

  const mergedEvents = useMemo<MergedEvent[]>(() => {
    const out: MergedEvent[] = [];
    for (const e of detailWifiEvents) {
      if (e.event === "seen") continue;
      let text: string;
      switch (e.event) {
        case "roam":
          text = `roam → ${e.ap_name || "?"}`;
          break;
        case "join":
          text = `joined ${e.ap_name || "?"}`;
          break;
        case "leave":
          text = `left ${e.ap_name || "?"}${e.reason ? ` (${e.reason})` : ""}`;
          break;
        default:
          text = e.ap_name || e.event;
      }
      if (e.signal) text += ` (signal ${e.signal})`;
      out.push({ key: `w-${e.id}`, source: "wifi", event: e.event, severity: "", text, recorded_at: e.recorded_at });
    }
    for (const e of detailNetEvents) {
      const where = [e.bridge_name, e.port_interface].filter(Boolean).join("/");
      const text = `${where ? `on ${where}` : e.device_name || e.device_id}${e.message ? `: ${e.message}` : ""}`;
      out.push({
        key: `n-${e.id}`,
        source: "network",
        event: e.event_type,
        severity: e.severity,
        text,
        recorded_at: e.recorded_at,
      });
    }
    out.sort((a, b) => new Date(b.recorded_at).getTime() - new Date(a.recorded_at).getTime());
    return out.slice(0, 100);
  }, [detailWifiEvents, detailNetEvents]);

  const latestPing = detailPings[detailPings.length - 1];

  // ----- mutations -----------------------------------------------------------

  const runNow = async (t: PingTarget) => {
    if (!token) return;
    setRunning((prev) => new Set(prev).add(t.id));
    try {
      const s = await api.connectivity.runTarget(token, t.id);
      setTargets((prev) =>
        prev.map((x) => (x.id === t.id ? { ...x, last_sample: s, address: s.address || x.address } : x)),
      );
      if (s.error) {
        toast.error(`Probe failed: ${s.error}`);
      } else {
        toast.success(`${s.address}: ${formatMs(s.rtt_avg_ms)} avg, ${formatLoss(s.loss_pct)} loss`);
      }
    } catch (e) {
      toast.error(e instanceof Error ? e.message : "Failed to run probe");
    } finally {
      setRunning((prev) => {
        const next = new Set(prev);
        next.delete(t.id);
        return next;
      });
    }
  };

  const openAddInternet = (prefill?: { label?: string; address?: string }) => {
    setInternetForm({
      label: prefill?.label ?? "",
      address: prefill?.address ?? "",
      device_id: "",
      src_interface: "",
      src_address: "",
      probe_from: "host",
    });
    setAddInternetOpen(true);
  };

  const submitAddInternet = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!token) return;
    if (!internetForm.address.trim()) {
      toast.error("Address is required");
      return;
    }
    const fromDevice = internetForm.probe_from === "device";
    if (fromDevice && !internetForm.device_id) {
      toast.error("Select the device that runs the probe");
      return;
    }
    try {
      // The device and the source only go with a device-sourced target.
      await api.connectivity.createTarget(token, {
        kind: "internet",
        address: internetForm.address.trim(),
        label: internetForm.label.trim() || undefined,
        probe_from: internetForm.probe_from,
        device_id: fromDevice ? internetForm.device_id : undefined,
        src_interface: fromDevice ? internetForm.src_interface.trim() || undefined : undefined,
        src_address: fromDevice ? internetForm.src_address.trim() || undefined : undefined,
      });
      toast.success("Target added");
      setAddInternetOpen(false);
      load();
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Failed to add target");
    }
  };

  const openWatch = () => {
    setWatchForm({ mac: "", freeMac: "", label: "", device_id: "", probe_from: "host" });
    setWatchOpen(true);
  };

  const submitWatch = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!token) return;
    const mac = (watchForm.freeMac.trim() || watchForm.mac).toUpperCase();
    if (!mac) {
      toast.error("Select a client or enter a MAC address");
      return;
    }
    if (!/^([0-9A-F]{2}[:-]){5}[0-9A-F]{2}$/.test(mac)) {
      toast.error("Invalid MAC address (expected AA:BB:CC:DD:EE:FF)");
      return;
    }
    try {
      await api.connectivity.createTarget(token, {
        kind: "client",
        mac_address: mac,
        label: watchForm.label.trim() || undefined,
        probe_from: watchForm.probe_from,
        device_id: watchForm.probe_from === "device" ? watchForm.device_id || undefined : undefined,
      });
      toast.success("Client watch added");
      setWatchOpen(false);
      load();
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Failed to watch client");
    }
  };

  const openEdit = (t: PingTarget) => {
    // Prefilled with where it pings from now; a host-sourced target keeps
    // its device, which the picker preselects when switched back.
    setEditForm({
      label: t.label,
      address: t.address,
      device_id: t.device_id,
      enabled: t.enabled,
      src_interface: t.src_interface,
      src_address: t.src_address,
      probe_from: t.effective_probe_from ?? "host",
    });
    setEditTarget(t);
  };

  const submitEdit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!token || !editTarget) return;
    const fromDevice = editForm.probe_from === "device";
    if (editTarget.kind === "internet") {
      if (!editForm.address.trim()) {
        toast.error("Address is required");
        return;
      }
      if (fromDevice && !editForm.device_id) {
        toast.error("Select the device that runs the probe");
        return;
      }
    }
    try {
      const data: {
        label: string;
        enabled: boolean;
        probe_from: ProbeFrom;
        device_id?: string;
        address?: string;
        src_interface?: string;
        src_address?: string;
      } = {
        label: editForm.label.trim(),
        enabled: editForm.enabled,
        probe_from: editForm.probe_from,
      };
      // With the host chosen the device is left as stored: it is kept for
      // switching back.
      if (fromDevice) data.device_id = editForm.device_id;
      // For client targets the address is auto-resolved from mac_lookup;
      // never overwrite the cached value from the edit form.
      if (editTarget.kind === "internet") {
        data.address = editForm.address.trim();
        // Empty string clears the probe source on the backend — and the host
        // cannot send from one.
        data.src_interface = fromDevice ? editForm.src_interface.trim() : "";
        data.src_address = fromDevice ? editForm.src_address.trim() : "";
      }
      await api.connectivity.updateTarget(token, editTarget.id, data);
      toast.success("Target updated");
      setEditTarget(null);
      load();
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Failed to update target");
    }
  };

  const doDelete = async () => {
    if (!token || !confirmDelete) return;
    try {
      await api.connectivity.deleteTarget(token, confirmDelete.id);
      toast.success("Target deleted");
      setConfirmDelete(null);
      if (detailTarget?.id === confirmDelete.id) setDetailTarget(null);
      load();
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Failed to delete target");
    }
  };

  // POST returns 202 immediately; the run arrives via "connectivity.traceroute"
  // (handled above). The 60s timer covers a lost broadcast — traceroutes can
  // legitimately take ~45s on a lossy path.
  const runTracerouteNow = async () => {
    if (!token || !detailTarget) return;
    const targetId = detailTarget.id;
    // Newest run known before this run starts — the timeout refetch compares
    // against it to tell a recovered result from a still-running trace.
    const prevNewest = traceRuns[0] ?? null;
    setTraceRunning(true);
    // Arm the pending state BEFORE the POST: an instantly-failing run (e.g.
    // DialOnce failure) can broadcast its WS result before the 202 await
    // resolves, and the handler above needs the timer/pending flag in place.
    traceRunPendingRef.current = true;
    clearTraceTimer();
    traceTimerRef.current = setTimeout(() => {
      traceTimerRef.current = null;
      traceRunPendingRef.current = false;
      setTraceRunning(false);
      // The hub drops slow WS clients, so the result broadcast may have been
      // lost. Refetch before claiming the run is still going — if a run newer
      // than the pre-run newest landed, show it instead of the info toast.
      api.connectivity
        .traceroutes(token, targetId, 10)
        .then((runs) => {
          // Guard: the detail dialog must still show this target.
          if (detailTargetRef.current?.id !== targetId) return;
          const list = runs ?? [];
          if (list.length > 0 && (!prevNewest || list[0].id !== prevNewest.id)) {
            setTraceRuns(list.slice(0, 50));
            return;
          }
          toast.info("Traceroute is taking longer than expected — it will appear here when it finishes.");
        })
        .catch(() => {
          toast.info("Traceroute is taking longer than expected — it will appear here when it finishes.");
        });
    }, 60_000);
    try {
      await api.connectivity.runTraceroute(token, targetId);
    } catch (err) {
      // The run never started — disarm so no stale timeout toast fires.
      clearTraceTimer();
      traceRunPendingRef.current = false;
      setTraceRunning(false);
      // 409 = already in flight / device offline; surface the server message.
      toast.error(err instanceof Error ? err.message : "Failed to start traceroute");
    }
  };

  // Same async pattern as traceroute but with a 150s timeout — a 100 MB
  // download on a slow link plus the device-side fetch easily exceeds 60s.
  const runSpeedNow = async (st: SpeedTest) => {
    if (!token) return;
    setRunningSpeed((prev) => new Set(prev).add(st.id));
    // Register the pending timer BEFORE the POST: an instantly-failing run
    // (e.g. DialOnce failure) can broadcast its WS result before the 202
    // await resolves, and the handler above only surfaces the result toast
    // when it finds a registered timer.
    const existing = speedRunTimers.current.get(st.id);
    if (existing) clearTimeout(existing);
    speedRunTimers.current.set(
      st.id,
      setTimeout(() => {
        speedRunTimers.current.delete(st.id);
        setRunningSpeed((prev) => {
          const next = new Set(prev);
          next.delete(st.id);
          return next;
        });
        toast.info("Speed test is still running — the result will appear when it finishes.");
      }, 150_000),
    );
    try {
      await api.connectivity.runSpeedtest(token, st.id);
    } catch (err) {
      // The run never started — disarm so no stale "still running" toast fires.
      const timer = speedRunTimers.current.get(st.id);
      if (timer) {
        clearTimeout(timer);
        speedRunTimers.current.delete(st.id);
      }
      setRunningSpeed((prev) => {
        const next = new Set(prev);
        next.delete(st.id);
        return next;
      });
      // 409 = already in flight / device offline; surface the server message.
      toast.error(err instanceof Error ? err.message : "Failed to start speed test");
    }
  };

  const openAddSpeed = () => {
    setEditingSpeed(null);
    setSpeedForm({ device_id: "", url: "", src_address: "", label: "", enabled: true });
    setSpeedDialogOpen(true);
  };

  const openEditSpeed = (st: SpeedTest) => {
    setEditingSpeed(st);
    setSpeedForm({
      device_id: st.device_id,
      url: st.url,
      src_address: st.src_address,
      label: st.label,
      enabled: st.enabled,
    });
    setSpeedDialogOpen(true);
  };

  const submitSpeed = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!token) return;
    if (!speedForm.device_id) {
      toast.error("Select the device that runs the download");
      return;
    }
    if (!speedForm.url.trim()) {
      toast.error("URL is required");
      return;
    }
    try {
      if (editingSpeed) {
        await api.connectivity.updateSpeedtest(token, editingSpeed.id, {
          device_id: speedForm.device_id,
          url: speedForm.url.trim(),
          src_address: speedForm.src_address.trim(),
          label: speedForm.label.trim(),
          enabled: speedForm.enabled,
        });
        toast.success("Speed test updated");
      } else {
        await api.connectivity.createSpeedtest(token, {
          device_id: speedForm.device_id,
          url: speedForm.url.trim(),
          src_address: speedForm.src_address.trim() || undefined,
          label: speedForm.label.trim() || undefined,
        });
        toast.success("Speed test added");
      }
      setSpeedDialogOpen(false);
      setEditingSpeed(null);
      load();
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Failed to save speed test");
    }
  };

  const doDeleteSpeed = async () => {
    if (!token || !confirmDeleteSpeed) return;
    try {
      await api.connectivity.deleteSpeedtest(token, confirmDeleteSpeed.id);
      toast.success("Speed test deleted");
      setConfirmDeleteSpeed(null);
      if (detailSpeed?.id === confirmDeleteSpeed.id) setDetailSpeed(null);
      load();
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Failed to delete speed test");
    }
  };

  // ----- derived lists -------------------------------------------------------

  const internetTargets = useMemo(
    () =>
      targets
        .filter((t) => t.kind === "internet")
        .sort((a, b) => (a.label || a.address).localeCompare(b.label || b.address)),
    [targets],
  );

  const clientTargets = useMemo(
    () =>
      targets
        .filter((t) => t.kind === "client")
        .sort((a, b) =>
          (a.label || a.host_name || a.mac_address).localeCompare(b.label || b.host_name || b.mac_address),
        ),
    [targets],
  );

  const sortedSpeedtests = useMemo(
    () =>
      [...speedtests].sort((a, b) => (a.label || a.url).localeCompare(b.label || b.url)),
    [speedtests],
  );

  // Speed-test dialog device picker: hide only confirmed-offline devices (a
  // download from one 409s anyway) — gray "not responding" devices are inside
  // the transient grace window and stay selectable, annotated in the label.
  // The currently-assigned device is always included so an existing test
  // stays editable while its device is down.
  // Only a strong (C3) device is offered as the source of a download: a
  // /tool/fetch pegs a switch's CPU for up to two minutes.
  const speedDeviceOptions = useMemo(
    () => devices.filter((d) => (canRunProbes(d) && d.status !== "offline") || d.id === speedForm.device_id),
    [devices, speedForm.device_id],
  );

  // Ping sources: the strong devices, plus the one already assigned so that
  // an existing target on a weaker device stays editable.
  const probeDeviceOptions = useCallback(
    (currentId: string) => devices.filter((d) => canRunProbes(d) || d.id === currentId),
    [devices],
  );
  const probeDeviceLabel = (d: Device) =>
    canRunProbes(d) ? d.identity || d.address : `${d.identity || d.address} (class ${budgetClass(d)} — weak)`;
  // In the lists: a mark next to a probing device that is not a strong one.
  const weakSourceMark = (deviceId: string) => {
    const d = devices.find((x) => x.id === deviceId);
    if (!d || canRunProbes(d)) return null;
    return (
      <span
        className="ml-1.5 rounded-sm bg-amber-100 px-1 py-px text-[10px] font-medium text-amber-800 dark:bg-amber-500/15 dark:text-amber-300"
        title={`Polled as a class ${budgetClass(d)} device: every probe is work for its CPU. Move this to a router when you can.`}
      >
        {budgetClass(d)}
      </span>
    );
  };
  // The note under a picker whose current choice is a weaker device.
  const weakSourceNote = (deviceId: string) => {
    const d = devices.find((x) => x.id === deviceId);
    if (!d || canRunProbes(d)) return null;
    return (
      <p className="text-xs text-amber-700 dark:text-amber-400">
        {d.identity || d.address} is polled as a class {budgetClass(d)} device, and every probe is work for its CPU. Move
        this to a router when you can.
      </p>
    );
  };

  const okCount = (list: PingTarget[]) => list.filter((t) => t.enabled && statusOf(t.last_sample) === "ok").length;
  // Whether any enabled target pings from the host (the prober notice).
  const hostTargetsEnabled = targets.some((t) => t.enabled && t.effective_probe_from === "host");
  const downNow = targets.filter((t) => t.enabled && statusOf(t.last_sample) === "down").length;
  const degradedNow = targets.filter((t) => t.enabled && statusOf(t.last_sample) === "degraded").length;

  const sortedClients = useMemo(
    () =>
      [...clients].sort((a, b) =>
        (a.host_name || a.dns_name || a.mac_address).localeCompare(b.host_name || b.dns_name || b.mac_address),
      ),
    [clients],
  );

  const clientDisplayName = (t: PingTarget) => t.label || t.host_name || t.mac_address;

  const detailTitle = detailTarget
    ? detailTarget.kind === "client"
      ? clientDisplayName(detailTarget)
      : detailTarget.label || detailTarget.address
    : "";

  // Shared cells: Pings from / Last RTT / Loss / Status / Updated.
  const pingsFromCell = (t: PingTarget) =>
    t.effective_probe_from === "host" ? (
      <TableCell className="text-xs" title={t.probe_from_reason}>
        <span className="inline-flex items-center gap-1">
          <Server className="h-3 w-3 text-muted-foreground" />
          NMS host
        </span>
      </TableCell>
    ) : (
      <TableCell className="text-xs" title={t.probe_from_reason}>
        {t.device_name || (t.kind === "client" ? "auto" : "—")}
        {t.device_id && weakSourceMark(t.device_id)}
      </TableCell>
    );
  const rttCell = (t: PingTarget) => (
    <TableCell className="text-xs font-mono">{formatMs(t.last_sample?.rtt_avg_ms ?? null)}</TableCell>
  );
  const lossCell = (t: PingTarget) => (
    <TableCell className={`text-xs font-mono ${t.last_sample && !t.last_sample.error ? lossColor(t.last_sample.loss_pct) : "text-muted-foreground"}`}>
      {t.last_sample && !t.last_sample.error ? formatLoss(t.last_sample.loss_pct) : "—"}
    </TableCell>
  );
  const statusCell = (t: PingTarget) => (
    <TableCell>
      <span className="inline-flex items-center gap-1.5">
        <StatusBadge sample={t.last_sample} />
        {!t.enabled && <Badge variant="secondary">disabled</Badge>}
      </span>
    </TableCell>
  );
  const updatedCell = (t: PingTarget) => (
    <TableCell
      className="text-xs text-muted-foreground whitespace-nowrap"
      title={t.last_sample ? formatDateTime(t.last_sample.recorded_at) : undefined}
    >
      {t.last_sample ? timeAgo(t.last_sample.recorded_at) : "—"}
    </TableCell>
  );
  const actionsCell = (t: PingTarget) =>
    isAdmin ? (
      <TableCell className="text-right" onClick={(e) => e.stopPropagation()}>
        <div className="flex justify-end gap-1">
          <Button
            variant="ghost"
            size="icon-sm"
            title="Run probe now"
            disabled={running.has(t.id)}
            onClick={() => runNow(t)}
          >
            {running.has(t.id) ? (
              <Loader2 className="h-3.5 w-3.5 animate-spin" />
            ) : (
              <Play className="h-3.5 w-3.5" />
            )}
          </Button>
          <Button variant="ghost" size="icon-sm" title="Edit" onClick={() => openEdit(t)}>
            <Pencil className="h-3.5 w-3.5" />
          </Button>
          <Button variant="ghost" size="icon-sm" title="Delete" onClick={() => setConfirmDelete(t)}>
            <Trash2 className="h-3.5 w-3.5 text-destructive" />
          </Button>
        </div>
      </TableCell>
    ) : null;

  return (
    <div className="space-y-4">
      <div className="flex items-center justify-between">
        <div>
          <h1 className="text-2xl font-bold">Connectivity</h1>
          <p className="text-sm text-muted-foreground">
            Internet-path health and per-client reachability, probed from the NMS host or your RouterOS devices.
          </p>
        </div>
        {isAdmin && (
          <div className="flex gap-2">
            <Button onClick={() => openAddInternet()}>
              <Plus className="mr-1.5 h-4 w-4" />
              Add target
            </Button>
            <Button variant="outline" onClick={openWatch}>
              <Monitor className="mr-1.5 h-4 w-4" />
              Watch client
            </Button>
          </div>
        )}
      </div>

      {/* Stat cards */}
      <div className="grid gap-4 md:grid-cols-4">
        <Card>
          <CardHeader className="pb-2">
            <CardTitle className="text-sm font-medium">Internet targets</CardTitle>
          </CardHeader>
          <CardContent className="flex items-center gap-2">
            <Globe className="h-5 w-5 text-muted-foreground" />
            <div className="text-2xl font-bold">{internetTargets.length}</div>
            <span className="text-xs text-muted-foreground">{okCount(internetTargets)} ok</span>
          </CardContent>
        </Card>
        <Card>
          <CardHeader className="pb-2">
            <CardTitle className="text-sm font-medium">Watched clients</CardTitle>
          </CardHeader>
          <CardContent className="flex items-center gap-2">
            <Monitor className="h-5 w-5 text-muted-foreground" />
            <div className="text-2xl font-bold">{clientTargets.length}</div>
            <span className="text-xs text-muted-foreground">{okCount(clientTargets)} ok</span>
          </CardContent>
        </Card>
        <Card>
          <CardHeader className="pb-2">
            <CardTitle className="text-sm font-medium">Down now</CardTitle>
          </CardHeader>
          <CardContent className="flex items-center gap-2">
            <Radar className={`h-5 w-5 ${downNow > 0 ? "text-red-600" : "text-muted-foreground"}`} />
            <div className={`text-2xl font-bold ${downNow > 0 ? "text-red-600" : ""}`}>{downNow}</div>
          </CardContent>
        </Card>
        <Card>
          <CardHeader className="pb-2">
            <CardTitle className="text-sm font-medium">Degraded now</CardTitle>
          </CardHeader>
          <CardContent className="flex items-center gap-2">
            <Radar className={`h-5 w-5 ${degradedNow > 0 ? "text-amber-600" : "text-muted-foreground"}`} />
            <div className={`text-2xl font-bold ${degradedNow > 0 ? "text-amber-600" : ""}`}>{degradedNow}</div>
          </CardContent>
        </Card>
      </div>

      {/* The host may not ping: its targets record that, with the fix, and
          nothing falls back to a device. */}
      {prober && proberBlocked(prober) && hostTargetsEnabled && (
        <Card>
          <CardContent className="space-y-1 text-sm">
            <p className="font-medium text-amber-700 dark:text-amber-400">
              {prober.status === "not_permitted"
                ? "Host pings are not permitted on the NMS host"
                : "Host pings do not work on the NMS host"}
            </p>
            <p className="font-mono text-xs text-muted-foreground [overflow-wrap:anywhere]">{prober.detail}</p>
            <p className="text-xs text-muted-foreground">Targets that ping from a device are not affected.</p>
          </CardContent>
        </Card>
      )}

      {/* Internet targets */}
      <Card>
        <CardHeader>
          <CardTitle className="text-base">Internet targets</CardTitle>
          <p className="text-xs text-muted-foreground">
            Fixed IPs / hostnames pinged from the NMS host, or from a router when a source VLAN or address is set. Click a
            row for charts.
          </p>
        </CardHeader>
        <CardContent>
          {internetTargets.length === 0 ? (
            <div className="py-8 text-center text-sm text-muted-foreground space-y-3">
              <p>
                No internet targets yet. Add one to track latency and loss toward the outside world.
                Samples appear within one polling cycle (default 30s).
              </p>
              {isAdmin && (
                <div className="flex justify-center gap-2">
                  {quickAddTargets.map((q) => (
                    <Button
                      key={q.address}
                      variant="outline"
                      size="sm"
                      onClick={() => openAddInternet({ label: q.label, address: q.address })}
                    >
                      <Plus className="mr-1 h-3.5 w-3.5" />
                      Add {q.address} ({q.label})
                    </Button>
                  ))}
                </div>
              )}
            </div>
          ) : (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>Label</TableHead>
                  <TableHead>Address</TableHead>
                  <TableHead>Pings from</TableHead>
                  <TableHead>Last RTT</TableHead>
                  <TableHead>Loss</TableHead>
                  <TableHead>Jitter</TableHead>
                  <TableHead>Status</TableHead>
                  <TableHead>Updated</TableHead>
                  {isAdmin && <TableHead className="text-right">Actions</TableHead>}
                </TableRow>
              </TableHeader>
              <TableBody>
                {internetTargets.map((t) => (
                  <TableRow
                    key={t.id}
                    className={`cursor-pointer hover:bg-muted/50 ${t.enabled ? "" : "opacity-60"}`}
                    onClick={() => openDetail(t)}
                  >
                    <TableCell className="text-sm font-medium">{t.label || "—"}</TableCell>
                    <TableCell className="font-mono text-xs">
                      {t.address}
                      {(t.src_interface || t.src_address) && (
                        <div className="text-[10px] text-muted-foreground">
                          {t.src_interface && `via ${t.src_interface}`}
                          {t.src_interface && t.src_address && " · "}
                          {t.src_address && `src ${t.src_address}`}
                        </div>
                      )}
                    </TableCell>
                    {pingsFromCell(t)}
                    {rttCell(t)}
                    {lossCell(t)}
                    <TableCell className="text-xs font-mono">{formatMs(t.last_sample?.jitter_ms ?? null)}</TableCell>
                    {statusCell(t)}
                    {updatedCell(t)}
                    {actionsCell(t)}
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
        </CardContent>
      </Card>

      {/* Watched clients */}
      <Card>
        <CardHeader>
          <CardTitle className="text-base">Watched clients</CardTitle>
          <p className="text-xs text-muted-foreground">
            Clients followed by MAC — the current IP is resolved each cycle and pinged from the NMS host (or from a
            device you choose). Click a row for latency, signal and event history.
          </p>
        </CardHeader>
        <CardContent>
          {clientTargets.length === 0 ? (
            <p className="py-8 text-center text-sm text-muted-foreground">
              No watched clients yet. Watch a client to root-cause dropoffs with correlated latency,
              loss, signal and event timelines. Samples appear within one polling cycle (default 30s).
            </p>
          ) : (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>Client</TableHead>
                  <TableHead>Current IP</TableHead>
                  <TableHead>Pings from</TableHead>
                  <TableHead>Last RTT</TableHead>
                  <TableHead>Loss</TableHead>
                  <TableHead>Status</TableHead>
                  <TableHead>Updated</TableHead>
                  {isAdmin && <TableHead className="text-right">Actions</TableHead>}
                </TableRow>
              </TableHeader>
              <TableBody>
                {clientTargets.map((t) => (
                  <TableRow
                    key={t.id}
                    className={`cursor-pointer hover:bg-muted/50 ${t.enabled ? "" : "opacity-60"}`}
                    onClick={() => openDetail(t)}
                  >
                    <TableCell>
                      <span className="text-sm font-medium">{clientDisplayName(t)}</span>
                      <span className="ml-2 font-mono text-xs text-muted-foreground">{t.mac_address}</span>
                    </TableCell>
                    <TableCell className="font-mono text-xs">{t.address || "—"}</TableCell>
                    {pingsFromCell(t)}
                    {rttCell(t)}
                    {lossCell(t)}
                    {statusCell(t)}
                    {updatedCell(t)}
                    {actionsCell(t)}
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
        </CardContent>
      </Card>

      {/* Speed tests */}
      <Card>
        <CardHeader>
          <div className="flex items-center justify-between">
            <CardTitle className="text-base">Speed tests</CardTitle>
            {isAdmin && (
              <Button size="sm" variant="outline" onClick={openAddSpeed}>
                <Plus className="mr-1 h-3.5 w-3.5" />
                Add speed test
              </Button>
            )}
          </div>
          <p className="text-xs text-muted-foreground">
            The chosen RouterOS device downloads a file and measures throughput. Runs on a schedule
            (every 6h by default — Settings) and on demand. Click a row for history.
          </p>
        </CardHeader>
        <CardContent>
          {sortedSpeedtests.length === 0 ? (
            <p className="py-8 text-center text-sm text-muted-foreground">
              No speed tests yet. Add one to track download throughput over time — scheduled runs
              happen every 6h by default (tunable in Settings), or use Run now for an immediate
              measurement.
            </p>
          ) : (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>Label</TableHead>
                  <TableHead>Device</TableHead>
                  <TableHead>Last speed</TableHead>
                  <TableHead>Updated</TableHead>
                  {isAdmin && <TableHead className="text-right">Actions</TableHead>}
                </TableRow>
              </TableHeader>
              <TableBody>
                {sortedSpeedtests.map((st) => (
                  <TableRow
                    key={st.id}
                    className={`cursor-pointer hover:bg-muted/50 ${st.enabled ? "" : "opacity-60"}`}
                    onClick={() => openSpeedDetail(st)}
                  >
                    <TableCell>
                      <span className="inline-flex items-center gap-1.5">
                        <span className="text-sm font-medium">{st.label || "—"}</span>
                        {!st.enabled && <Badge variant="secondary">disabled</Badge>}
                      </span>
                      <div className="max-w-[320px] truncate font-mono text-[10px] text-muted-foreground" title={st.url}>
                        {st.url}
                      </div>
                    </TableCell>
                    <TableCell className="text-xs">
                      {st.device_name || "—"}
                      {weakSourceMark(st.device_id)}
                      {st.src_address && (
                        <div className="font-mono text-[10px] text-muted-foreground">src {st.src_address}</div>
                      )}
                    </TableCell>
                    <TableCell className="text-xs font-mono">
                      {st.last_sample && !st.last_sample.error && st.last_sample.mbps !== null ? (
                        formatMbps(st.last_sample.mbps)
                      ) : (
                        <span className="inline-flex items-center gap-1.5">
                          <span className="text-muted-foreground">—</span>
                          {st.last_sample?.error && (
                            <Badge className="bg-red-100 text-red-700" title={st.last_sample.error}>
                              failed
                            </Badge>
                          )}
                        </span>
                      )}
                    </TableCell>
                    <TableCell
                      className="text-xs text-muted-foreground whitespace-nowrap"
                      title={st.last_sample ? formatDateTime(st.last_sample.recorded_at) : undefined}
                    >
                      {st.last_sample ? timeAgo(st.last_sample.recorded_at) : "—"}
                    </TableCell>
                    {isAdmin && (
                      <TableCell className="text-right" onClick={(e) => e.stopPropagation()}>
                        <div className="flex justify-end gap-1">
                          <Button
                            variant="ghost"
                            size="icon-sm"
                            title="Run speed test now"
                            disabled={runningSpeed.has(st.id)}
                            onClick={() => runSpeedNow(st)}
                          >
                            {runningSpeed.has(st.id) ? (
                              <Loader2 className="h-3.5 w-3.5 animate-spin" />
                            ) : (
                              <Play className="h-3.5 w-3.5" />
                            )}
                          </Button>
                          <Button variant="ghost" size="icon-sm" title="Edit" onClick={() => openEditSpeed(st)}>
                            <Pencil className="h-3.5 w-3.5" />
                          </Button>
                          <Button
                            variant="ghost"
                            size="icon-sm"
                            title="Delete"
                            onClick={() => setConfirmDeleteSpeed(st)}
                          >
                            <Trash2 className="h-3.5 w-3.5 text-destructive" />
                          </Button>
                        </div>
                      </TableCell>
                    )}
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
        </CardContent>
      </Card>

      {/* Source-interface autocomplete shared by the add/edit target dialogs.
          Rendered once at page level so the id stays unique. */}
      <datalist id="src-iface-options">
        {ifaceNames.map((n) => (
          <option key={n} value={n} />
        ))}
      </datalist>

      {/* Add internet target */}
      {isAdmin && (
        <Dialog open={addInternetOpen} onOpenChange={setAddInternetOpen}>
          <DialogContent>
            <DialogHeader>
              <DialogTitle>Add internet target</DialogTitle>
            </DialogHeader>
            <form className="space-y-4" onSubmit={submitAddInternet}>
              <div className="space-y-2">
                <Label>Label (optional)</Label>
                <Input
                  value={internetForm.label}
                  onChange={(e) => setInternetForm({ ...internetForm, label: e.target.value })}
                  placeholder="e.g. Cloudflare DNS"
                />
              </div>
              <div className="space-y-2">
                <Label>Address</Label>
                <Input
                  value={internetForm.address}
                  onChange={(e) => setInternetForm({ ...internetForm, address: e.target.value })}
                  placeholder="1.1.1.1, 2606:4700:4700::1111, or a hostname"
                  required
                />
              </div>
              <div className="space-y-2">
                <Label>Pings from</Label>
                <ProbeFromChoice
                  value={internetForm.probe_from}
                  onChange={(v) => setInternetForm({ ...internetForm, probe_from: v })}
                />
              </div>
              {internetForm.probe_from === "host" ? (
                <div className="space-y-1">
                  <p className="text-xs text-muted-foreground">
                    Pinged from the NMS host&apos;s own ICMP socket — no device CPU is used. A source VLAN or address
                    needs a device.
                  </p>
                  {proberBlocked(prober) && (
                    <p className="text-xs text-amber-700 dark:text-amber-400">
                      The NMS host cannot ping right now: {prober?.detail}
                    </p>
                  )}
                </div>
              ) : (
                <>
                  <div className="space-y-2">
                    <Label>Probing device</Label>
                    <select
                      className="flex h-8 w-full rounded-md border bg-transparent px-2 text-sm"
                      value={internetForm.device_id}
                      onChange={(e) => setInternetForm({ ...internetForm, device_id: e.target.value })}
                      required
                    >
                      <option value="">Select device…</option>
                      {probeDeviceOptions(internetForm.device_id).map((d) => (
                        <option key={d.id} value={d.id}>
                          {probeDeviceLabel(d)}
                        </option>
                      ))}
                    </select>
                    <p className="text-xs text-muted-foreground">
                      The RouterOS device that runs /ping. Only routers (class C3) are offered: a ping burst every cycle
                      is CPU work for the device that sends it.
                    </p>
                  </div>
                  <div className="space-y-3 rounded-md border p-3">
                    <div className="space-y-2">
                      <Label>Source interface (VLAN)</Label>
                      <Input
                        list="src-iface-options"
                        value={internetForm.src_interface}
                        onChange={(e) => setInternetForm({ ...internetForm, src_interface: e.target.value })}
                        placeholder="e.g. vlan88"
                      />
                    </div>
                    <div className="space-y-2">
                      <Label>Source address</Label>
                      <Input
                        value={internetForm.src_address}
                        onChange={(e) => setInternetForm({ ...internetForm, src_address: e.target.value })}
                        placeholder="e.g. 192.168.88.2"
                        className="font-mono"
                      />
                    </div>
                    <p className="text-xs text-muted-foreground">
                      Optional — probe from a specific VLAN/ISP path instead of the default route.
                    </p>
                  </div>
                </>
              )}
              <Button type="submit" className="w-full">
                Add target
              </Button>
            </form>
          </DialogContent>
        </Dialog>
      )}

      {/* Watch client */}
      {isAdmin && (
        <Dialog open={watchOpen} onOpenChange={setWatchOpen}>
          <DialogContent>
            <DialogHeader>
              <DialogTitle>Watch client</DialogTitle>
            </DialogHeader>
            <form className="space-y-4" onSubmit={submitWatch}>
              <div className="space-y-2">
                <Label>Known client</Label>
                <select
                  className="flex h-8 w-full rounded-md border bg-transparent px-2 text-sm"
                  value={watchForm.mac}
                  onChange={(e) => setWatchForm({ ...watchForm, mac: e.target.value })}
                >
                  <option value="">Select a client…</option>
                  {sortedClients.map((c) => (
                    <option key={c.mac_address} value={c.mac_address}>
                      {`${c.host_name || c.dns_name || c.mac_address} (${c.mac_address}${c.ip_address ? `, ${c.ip_address}` : ""})`}
                    </option>
                  ))}
                </select>
              </div>
              <div className="space-y-2">
                <Label>…or MAC address</Label>
                <Input
                  value={watchForm.freeMac}
                  onChange={(e) => setWatchForm({ ...watchForm, freeMac: e.target.value })}
                  placeholder="AA:BB:CC:DD:EE:FF"
                  className="font-mono"
                />
                <p className="text-xs text-muted-foreground">Takes precedence over the picker when filled.</p>
              </div>
              <div className="space-y-2">
                <Label>Label (optional)</Label>
                <Input
                  value={watchForm.label}
                  onChange={(e) => setWatchForm({ ...watchForm, label: e.target.value })}
                  placeholder="Defaults to the client hostname"
                />
              </div>
              <div className="space-y-2">
                <Label>Pings from</Label>
                <ProbeFromChoice
                  value={watchForm.probe_from}
                  onChange={(v) => setWatchForm({ ...watchForm, probe_from: v })}
                />
              </div>
              {watchForm.probe_from === "host" ? (
                <div className="space-y-1">
                  <p className="text-xs text-muted-foreground">
                    The client&apos;s current IP is looked up each cycle and pinged from the NMS host — no device CPU is
                    used. Its WiFi signal still comes from the access point&apos;s registration table.
                  </p>
                  {proberBlocked(prober) && (
                    <p className="text-xs text-amber-700 dark:text-amber-400">
                      The NMS host cannot ping right now: {prober?.detail}
                    </p>
                  )}
                </div>
              ) : (
                <div className="space-y-2">
                  <Label>Probing device (optional)</Label>
                  <select
                    className="flex h-8 w-full rounded-md border bg-transparent px-2 text-sm"
                    value={watchForm.device_id}
                    onChange={(e) => setWatchForm({ ...watchForm, device_id: e.target.value })}
                  >
                    <option value="">(auto — follow client)</option>
                    {probeDeviceOptions(watchForm.device_id).map((d) => (
                      <option key={d.id} value={d.id}>
                        {probeDeviceLabel(d)}
                      </option>
                    ))}
                  </select>
                  <p className="text-xs text-muted-foreground">
                    Only routers (class C3) can be pinned as the probing device.
                  </p>
                </div>
              )}
              <Button type="submit" className="w-full">
                Watch client
              </Button>
            </form>
          </DialogContent>
        </Dialog>
      )}

      {/* Edit target */}
      {isAdmin && (
        <Dialog open={!!editTarget} onOpenChange={(open) => !open && setEditTarget(null)}>
          <DialogContent>
            <DialogHeader>
              <DialogTitle>
                Edit {editTarget?.kind === "client" ? "client watch" : "internet target"}
              </DialogTitle>
            </DialogHeader>
            <form className="space-y-4" onSubmit={submitEdit}>
              <div className="space-y-2">
                <Label>Label</Label>
                <Input
                  value={editForm.label}
                  onChange={(e) => setEditForm({ ...editForm, label: e.target.value })}
                />
              </div>
              {editTarget?.kind === "internet" && (
                <div className="space-y-2">
                  <Label>Address</Label>
                  <Input
                    value={editForm.address}
                    onChange={(e) => setEditForm({ ...editForm, address: e.target.value })}
                    placeholder="1.1.1.1, 2606:4700:4700::1111, or a hostname"
                    required
                  />
                </div>
              )}
              <div className="space-y-2">
                <Label>Pings from</Label>
                <ProbeFromChoice
                  value={editForm.probe_from}
                  onChange={(v) => setEditForm({ ...editForm, probe_from: v })}
                />
              </div>
              {editForm.probe_from === "host" && (
                <div className="space-y-1">
                  <p className="text-xs text-muted-foreground">
                    {editTarget?.kind === "client"
                      ? "The client's current IP is pinged from the NMS host."
                      : "Pinged from the NMS host's own ICMP socket — no device CPU is used."}
                    {editTarget?.device_name &&
                      ` ${editTarget.device_name} stays stored with it, for switching back.`}
                  </p>
                  {editTarget?.kind === "internet" && (editTarget.src_interface || editTarget.src_address) && (
                    <p className="text-xs text-amber-700 dark:text-amber-400">
                      The source interface and address will be cleared — the NMS host pings over its own route.
                    </p>
                  )}
                  {proberBlocked(prober) && (
                    <p className="text-xs text-amber-700 dark:text-amber-400">
                      The NMS host cannot ping right now: {prober?.detail}
                    </p>
                  )}
                </div>
              )}
              {editForm.probe_from === "device" && (
                <div className="space-y-2">
                  <Label>Probing device{editTarget?.kind === "client" ? " (optional)" : ""}</Label>
                  <select
                    className="flex h-8 w-full rounded-md border bg-transparent px-2 text-sm"
                    value={editForm.device_id}
                    onChange={(e) => setEditForm({ ...editForm, device_id: e.target.value })}
                  >
                    <option value="">
                      {editTarget?.kind === "client" ? "(auto — follow client)" : "Select device…"}
                    </option>
                    {probeDeviceOptions(editForm.device_id).map((d) => (
                      <option key={d.id} value={d.id}>
                        {probeDeviceLabel(d)}
                      </option>
                    ))}
                  </select>
                  {weakSourceNote(editForm.device_id) ?? (
                    <p className="text-xs text-muted-foreground">Only routers (class C3) are offered as probing devices.</p>
                  )}
                </div>
              )}
              {editTarget?.kind === "internet" && editForm.probe_from === "device" && (
                <div className="space-y-3 rounded-md border p-3">
                  <div className="space-y-2">
                    <Label>Source interface (VLAN)</Label>
                    <Input
                      list="src-iface-options"
                      value={editForm.src_interface}
                      onChange={(e) => setEditForm({ ...editForm, src_interface: e.target.value })}
                      placeholder="e.g. vlan88"
                    />
                  </div>
                  <div className="space-y-2">
                    <Label>Source address</Label>
                    <Input
                      value={editForm.src_address}
                      onChange={(e) => setEditForm({ ...editForm, src_address: e.target.value })}
                      placeholder="e.g. 192.168.88.2"
                      className="font-mono"
                    />
                  </div>
                  <p className="text-xs text-muted-foreground">
                    Optional — probe from a specific VLAN/ISP path instead of the default route.
                  </p>
                </div>
              )}
              <label className="flex items-center gap-2 text-sm">
                <input
                  type="checkbox"
                  checked={editForm.enabled}
                  onChange={(e) => setEditForm({ ...editForm, enabled: e.target.checked })}
                />
                Enabled (probed every cycle)
              </label>
              <Button type="submit" className="w-full">
                Save changes
              </Button>
            </form>
          </DialogContent>
        </Dialog>
      )}

      {/* Delete confirm */}
      {isAdmin && (
        <Dialog open={!!confirmDelete} onOpenChange={(open) => !open && setConfirmDelete(null)}>
          <DialogContent>
            <DialogHeader>
              <DialogTitle>Delete target?</DialogTitle>
            </DialogHeader>
            <p className="text-sm">
              Removes{" "}
              <span className="font-medium">
                {confirmDelete
                  ? confirmDelete.kind === "client"
                    ? clientDisplayName(confirmDelete)
                    : confirmDelete.label || confirmDelete.address
                  : ""}
              </span>{" "}
              and all of its recorded samples. This cannot be undone.
            </p>
            <div className="mt-4 flex justify-end gap-2">
              <Button variant="outline" onClick={() => setConfirmDelete(null)}>
                Cancel
              </Button>
              <Button variant="destructive" onClick={doDelete}>
                Delete
              </Button>
            </div>
          </DialogContent>
        </Dialog>
      )}

      {/* Detail dialog */}
      <Dialog open={!!detailTarget} onOpenChange={(open) => !open && closeDetail()}>
        <DialogContent className="sm:max-w-3xl max-h-[85vh] overflow-y-auto">
          <DialogHeader>
            <DialogTitle>{detailTitle}</DialogTitle>
          </DialogHeader>
          {detailTarget && (
            <div className="space-y-4">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <p className="text-xs text-muted-foreground font-mono">
                  {detailTarget.kind === "client"
                    ? `${detailTarget.mac_address}${detailTarget.address ? ` · ${detailTarget.address}` : ""}`
                    : detailTarget.address}
                  {detailTarget.effective_probe_from === "host"
                    ? " · from the NMS host"
                    : detailTarget.device_name && ` · via ${detailTarget.device_name}`}
                </p>
                <div className="flex gap-1">
                  {rangeKeys.map((r) => (
                    <Button
                      key={r}
                      size="sm"
                      variant={range === r ? "default" : "outline"}
                      onClick={() => setRange(r)}
                    >
                      {r}
                    </Button>
                  ))}
                </div>
              </div>

              {latestPing?.away_since ? (
                <p className="text-xs text-muted-foreground">
                  Away: not on the network since {formatDateTime(latestPing.away_since)}. Pings resume once a switch or
                  access point lists the client again.
                </p>
              ) : (
                latestPing?.error && (
                  <p className="text-xs text-muted-foreground">
                    Latest probe error: <span className="font-mono">{latestPing.error}</span>
                  </p>
                )
              )}

              {chartData.length === 0 ? (
                <p className="py-8 text-center text-sm text-muted-foreground">
                  {detailLoading
                    ? "Loading samples…"
                    : "No samples in this range yet. Samples appear within one polling cycle (default 30s)."}
                </p>
              ) : (
                <>
                  <div>
                    <p className="mb-1 text-xs font-medium text-muted-foreground">Round-trip time</p>
                    <ResponsiveContainer width="100%" height={240}>
                      <AreaChart data={chartData}>
                        <CartesianGrid strokeDasharray="3 3" />
                        <XAxis dataKey="time" tick={{ fontSize: 11 }} interval="preserveStartEnd" />
                        <YAxis tick={{ fontSize: 11 }} tickFormatter={(v) => `${v} ms`} />
                        <Tooltip
                          formatter={(value) => formatMs(Number(value))}
                          labelFormatter={(label, payload) => {
                            const from = payload?.[0]?.payload?.from;
                            return from ? `${label} · ${from}` : label;
                          }}
                        />
                        <Area
                          type="monotone"
                          dataKey="rtt"
                          stroke="#5A9CB5"
                          fill="#5A9CB5"
                          fillOpacity={0.2}
                          name="RTT avg"
                          isAnimationActive={false}
                        />
                      </AreaChart>
                    </ResponsiveContainer>
                  </div>
                  <div>
                    <p className="mb-1 text-xs font-medium text-muted-foreground">Packet loss</p>
                    <ResponsiveContainer width="100%" height={140}>
                      <AreaChart data={chartData}>
                        <CartesianGrid strokeDasharray="3 3" />
                        <XAxis dataKey="time" tick={{ fontSize: 11 }} interval="preserveStartEnd" />
                        <YAxis domain={[0, 100]} tick={{ fontSize: 11 }} tickFormatter={(v) => `${v}%`} />
                        <Tooltip formatter={(value) => formatLoss(Number(value))} />
                        <Area
                          type="monotone"
                          dataKey="loss"
                          stroke="#E8590C"
                          fill="#E8590C"
                          fillOpacity={0.2}
                          name="Loss"
                          isAnimationActive={false}
                        />
                      </AreaChart>
                    </ResponsiveContainer>
                  </div>
                </>
              )}

              {/* Traceroute: manual runs + loss-triggered auto-captures, both
                  arriving via the connectivity.traceroute WS topic. */}
              {detailTarget.kind === "internet" && (
                <div className="space-y-2">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <h3 className="text-sm font-medium">Traceroute</h3>
                    <div className="flex items-center gap-2">
                      {traceRuns.length > 0 && (
                        <select
                          className="flex h-8 rounded-md border bg-transparent px-2 text-xs"
                          value={String(displayedTraceRun?.id ?? "")}
                          onChange={(e) => setSelectedTraceId(Number(e.target.value))}
                        >
                          {traceRuns.map((r) => (
                            <option key={r.id} value={r.id}>
                              {formatDateTime(r.recorded_at)} · {sourceOf(r)}
                            </option>
                          ))}
                        </select>
                      )}
                      {isAdmin && (
                        <Button size="sm" variant="outline" disabled={traceRunning} onClick={runTracerouteNow}>
                          {traceRunning ? (
                            <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />
                          ) : (
                            <Play className="mr-1.5 h-3.5 w-3.5" />
                          )}
                          Run
                        </Button>
                      )}
                    </div>
                  </div>
                  {displayedTraceRun && (
                    <p className="text-xs text-muted-foreground">
                      {`Traced from ${displayedTraceRun.probe_from === "host" ? "the NMS host" : sourceOf(displayedTraceRun)}.`}
                    </p>
                  )}
                  {!displayedTraceRun ? (
                    <p className="text-sm text-muted-foreground">
                      No traceroutes yet.{isAdmin ? " Run one to capture the current path." : ""} One is
                      also captured automatically when a probe sees heavy loss (threshold in Settings).
                    </p>
                  ) : displayedTraceRun.error ? (
                    <p className="text-xs text-muted-foreground">
                      Traceroute failed: <span className="font-mono">{displayedTraceRun.error}</span>
                    </p>
                  ) : (
                    <Table>
                      <TableHeader>
                        <TableRow>
                          <TableHead className="w-10">#</TableHead>
                          <TableHead>Address</TableHead>
                          <TableHead>Avg</TableHead>
                          <TableHead>Best – Worst</TableHead>
                          <TableHead>Loss</TableHead>
                          <TableHead>Status</TableHead>
                        </TableRow>
                      </TableHeader>
                      <TableBody>
                        {(displayedTraceRun.hops ?? []).map((h) => (
                          <TableRow key={h.hop} className={h.address ? "" : "text-muted-foreground"}>
                            <TableCell className="text-xs font-mono">{h.hop}</TableCell>
                            <TableCell className="text-xs font-mono">{h.address || "—"}</TableCell>
                            <TableCell className="text-xs font-mono">{formatMs(h.avg_ms)}</TableCell>
                            <TableCell className="text-xs font-mono whitespace-nowrap">
                              {h.best_ms === null && h.worst_ms === null
                                ? "—"
                                : `${formatMs(h.best_ms)} – ${formatMs(h.worst_ms)}`}
                            </TableCell>
                            <TableCell
                              className={`text-xs font-mono ${h.address ? lossColor(h.loss_pct) : ""}`}
                            >
                              {formatLoss(h.loss_pct)}
                            </TableCell>
                            <TableCell className="text-xs text-muted-foreground">{h.status || "—"}</TableCell>
                          </TableRow>
                        ))}
                      </TableBody>
                    </Table>
                  )}
                </div>
              )}

              {detailTarget.kind === "client" && signalData.length > 0 && (
                <div>
                  <p className="mb-1 text-xs font-medium text-muted-foreground">WiFi signal</p>
                  <ResponsiveContainer width="100%" height={140}>
                    <AreaChart data={signalData}>
                      <CartesianGrid strokeDasharray="3 3" />
                      <XAxis dataKey="time" tick={{ fontSize: 11 }} interval="preserveStartEnd" />
                      <YAxis domain={["auto", "auto"]} tick={{ fontSize: 11 }} tickFormatter={(v) => `${v} dBm`} />
                      <Tooltip formatter={(value) => `${value} dBm`} />
                      <Area
                        type="monotone"
                        dataKey="signal"
                        stroke="#FAAC68"
                        fill="#FAAC68"
                        fillOpacity={0.25}
                        name="Signal"
                        isAnimationActive={false}
                      />
                    </AreaChart>
                  </ResponsiveContainer>
                </div>
              )}

              {detailTarget.kind === "client" && (
                <div className="space-y-2">
                  <h3 className="text-sm font-medium">Events</h3>
                  {mergedEvents.length === 0 ? (
                    <p className="text-sm text-muted-foreground">
                      No correlated WiFi or network events in this range.
                    </p>
                  ) : (
                    <div className="space-y-1">
                      {mergedEvents.map((ev) => (
                        <div key={ev.key} className="flex items-center gap-3 rounded-md border p-2 text-xs">
                          <span
                            className="w-44 shrink-0 text-muted-foreground"
                            title={formatDateTime(ev.recorded_at)}
                          >
                            {timeAgo(ev.recorded_at)} · {formatDateTime(ev.recorded_at)}
                          </span>
                          {eventBadge(ev)}
                          <span className="min-w-0 truncate" title={ev.text}>
                            {ev.text}
                          </span>
                        </div>
                      ))}
                    </div>
                  )}
                </div>
              )}
            </div>
          )}
        </DialogContent>
      </Dialog>

      {/* Add / edit speed test */}
      {isAdmin && (
        <Dialog
          open={speedDialogOpen}
          onOpenChange={(open) => {
            setSpeedDialogOpen(open);
            if (!open) setEditingSpeed(null);
          }}
        >
          <DialogContent>
            <DialogHeader>
              <DialogTitle>{editingSpeed ? "Edit speed test" : "Add speed test"}</DialogTitle>
            </DialogHeader>
            <form className="space-y-4" onSubmit={submitSpeed}>
              <div className="space-y-2">
                <Label>Device</Label>
                <select
                  className="flex h-8 w-full rounded-md border bg-transparent px-2 text-sm"
                  value={speedForm.device_id}
                  onChange={(e) => setSpeedForm({ ...speedForm, device_id: e.target.value })}
                  required
                >
                  <option value="">Select device…</option>
                  {speedDeviceOptions.map((d) => (
                    <option key={d.id} value={d.id}>
                      {d.status === "online"
                        ? probeDeviceLabel(d)
                        : `${probeDeviceLabel(d)} (${deviceStatusLabel(d.status)})`}
                    </option>
                  ))}
                </select>
                {weakSourceNote(speedForm.device_id) ?? (
                  <p className="text-xs text-muted-foreground">
                    Only routers (class C3) are offered: the download runs on the device and would peg a switch&apos;s CPU.
                  </p>
                )}
                <p className="text-xs text-muted-foreground">The RouterOS device that runs /tool/fetch.</p>
              </div>
              <div className="space-y-2">
                <Label>URL</Label>
                <Input
                  value={speedForm.url}
                  onChange={(e) => setSpeedForm({ ...speedForm, url: e.target.value })}
                  placeholder="https://speed.cloudflare.com/__down?bytes=99999999"
                  className="font-mono"
                  required
                />
                <div className="flex gap-2">
                  {quickFillSpeedUrls.map((q) => (
                    <Button
                      key={q.url}
                      type="button"
                      variant="outline"
                      size="sm"
                      onClick={() =>
                        setSpeedForm((prev) => ({
                          ...prev,
                          url: q.url,
                          label: prev.label.trim() ? prev.label : q.label,
                        }))
                      }
                    >
                      {q.label}
                    </Button>
                  ))}
                </div>
              </div>
              <div className="space-y-2">
                <Label>Source IP / VLAN (optional)</Label>
                {speedAddrs ? (
                  <select
                    className="flex h-8 w-full rounded-md border bg-transparent px-2 font-mono text-sm"
                    value={speedForm.src_address}
                    onChange={(e) => setSpeedForm({ ...speedForm, src_address: e.target.value })}
                  >
                    <option value="">Default route (no source address)</option>
                    {speedForm.src_address &&
                      !speedAddrs.some((a) => a.ip === speedForm.src_address) && (
                        <option value={speedForm.src_address}>
                          {speedForm.src_address} (not currently configured on this device)
                        </option>
                      )}
                    {speedAddrs.map((a, i) => (
                      <option key={`${a.ip}-${a.interface}-${i}`} value={a.ip}>
                        {a.ip} — {a.interface}
                        {a.vlan_id ? ` (VLAN ${a.vlan_id})` : ""}
                      </option>
                    ))}
                  </select>
                ) : (
                  <Input
                    value={speedForm.src_address}
                    onChange={(e) => setSpeedForm({ ...speedForm, src_address: e.target.value })}
                    placeholder="e.g. 192.168.88.1"
                    className="font-mono"
                  />
                )}
                <p className="text-xs text-muted-foreground">
                  {speedAddrs
                    ? "The device's configured addresses, live — pick the one on the VLAN whose path you want to measure (fetch has no interface option, only src-address). Default route = no source pinning."
                    : speedAddrsError
                      ? `Couldn't list the device's addresses (${speedAddrsError}) — enter a source IP manually, or leave empty for the default route.`
                      : speedForm.device_id
                        ? "Loading the device's addresses…"
                        : "Select a device to list its addresses and VLANs."}
                </p>
              </div>
              <div className="space-y-2">
                <Label>Label (optional)</Label>
                <Input
                  value={speedForm.label}
                  onChange={(e) => setSpeedForm({ ...speedForm, label: e.target.value })}
                  placeholder="e.g. WAN via Starlink"
                />
              </div>
              <p className="text-xs text-muted-foreground">
                The router downloads this file and measures throughput — pick a size your slowest link
                finishes in under 2 minutes. On slow links (LTE/Starlink backup) use the smaller 10 MB
                file instead of 100 MB.
              </p>
              {editingSpeed && (
                <label className="flex items-center gap-2 text-sm">
                  <input
                    type="checkbox"
                    checked={speedForm.enabled}
                    onChange={(e) => setSpeedForm({ ...speedForm, enabled: e.target.checked })}
                  />
                  Enabled (runs on the schedule)
                </label>
              )}
              <Button type="submit" className="w-full">
                {editingSpeed ? "Save changes" : "Add speed test"}
              </Button>
            </form>
          </DialogContent>
        </Dialog>
      )}

      {/* Delete speed test confirm */}
      {isAdmin && (
        <Dialog open={!!confirmDeleteSpeed} onOpenChange={(open) => !open && setConfirmDeleteSpeed(null)}>
          <DialogContent>
            <DialogHeader>
              <DialogTitle>Delete speed test?</DialogTitle>
            </DialogHeader>
            <p className="text-sm">
              Removes{" "}
              <span className="font-medium">
                {confirmDeleteSpeed ? confirmDeleteSpeed.label || confirmDeleteSpeed.url : ""}
              </span>{" "}
              and all of its recorded samples. This cannot be undone.
            </p>
            <div className="mt-4 flex justify-end gap-2">
              <Button variant="outline" onClick={() => setConfirmDeleteSpeed(null)}>
                Cancel
              </Button>
              <Button variant="destructive" onClick={doDeleteSpeed}>
                Delete
              </Button>
            </div>
          </DialogContent>
        </Dialog>
      )}

      {/* Speed-test detail dialog */}
      <Dialog open={!!detailSpeed} onOpenChange={(open) => !open && setDetailSpeed(null)}>
        <DialogContent className="sm:max-w-3xl max-h-[85vh] overflow-y-auto">
          <DialogHeader>
            <DialogTitle>{detailSpeed ? detailSpeed.label || detailSpeed.url : ""}</DialogTitle>
          </DialogHeader>
          {detailSpeed && (
            <div className="space-y-4">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <p className="text-xs text-muted-foreground font-mono">
                  {detailSpeed.device_name && `via ${detailSpeed.device_name} · `}
                  {detailSpeed.url}
                </p>
                <div className="flex gap-1">
                  {speedRangeKeys.map((r) => (
                    <Button
                      key={r}
                      size="sm"
                      variant={speedRange === r ? "default" : "outline"}
                      onClick={() => setSpeedRange(r)}
                    >
                      {r}
                    </Button>
                  ))}
                </div>
              </div>

              {detailSpeedSamples[detailSpeedSamples.length - 1]?.error && (
                <p className="text-xs text-muted-foreground">
                  Latest run error:{" "}
                  <span className="font-mono">{detailSpeedSamples[detailSpeedSamples.length - 1].error}</span>
                </p>
              )}

              {speedChartData.length === 0 ? (
                <p className="py-8 text-center text-sm text-muted-foreground">
                  {speedDetailLoading
                    ? "Loading samples…"
                    : "No samples in this range yet. Scheduled runs happen every 6h by default — or hit Run now on the table."}
                </p>
              ) : (
                <div>
                  <p className="mb-1 text-xs font-medium text-muted-foreground">Download throughput</p>
                  <ResponsiveContainer width="100%" height={240}>
                    <AreaChart data={speedChartData}>
                      <CartesianGrid strokeDasharray="3 3" />
                      <XAxis dataKey="time" tick={{ fontSize: 11 }} interval="preserveStartEnd" />
                      <YAxis tick={{ fontSize: 11 }} tickFormatter={(v) => `${v} Mbps`} />
                      <Tooltip formatter={(value) => formatMbps(Number(value))} />
                      <Area
                        type="monotone"
                        dataKey="mbps"
                        stroke="#5A9CB5"
                        fill="#5A9CB5"
                        fillOpacity={0.2}
                        name="Mbps"
                        isAnimationActive={false}
                        connectNulls={false}
                      />
                    </AreaChart>
                  </ResponsiveContainer>
                </div>
              )}
            </div>
          )}
        </DialogContent>
      </Dialog>
    </div>
  );
}
