import type { SystemInfo } from "@/lib/api";

// Where what this instance shows comes from.
//
// An instance either reads the devices itself, or reads none
// (MIKROTIK_NMS_POLLERS=off). One that reads none is either a copy showing
// stored history, or central: an edge reads the devices and sends what it
// reads here. A central whose edge is quiet shows history too — until the
// edge is back — and has to say so.

// How long an edge's stream may stand still before the instance says so. An
// edge reports every device's reachability each 30 s, so a healthy stream
// moves at least that often.
export const EDGE_QUIET_AFTER_S = 120;

export interface QuietEdge {
  id: string;
  // Seconds since anything arrived from it.
  quietFor: number;
}

export type InstanceFeed =
  // It reads the devices itself.
  | { kind: "polling" }
  // It reads none and no edge sends it anything: stored history.
  | { kind: "stored" }
  // It reads none; every edge it knows is sending.
  | { kind: "fed" }
  // It reads none, and these edges have gone quiet.
  | { kind: "quiet"; edges: QuietEdge[] };

export function instanceFeed(sys: Pick<SystemInfo, "pollers" | "edge_link">): InstanceFeed {
  if (sys.pollers !== "off") return { kind: "polling" };
  const streams = sys.edge_link?.streams ?? [];
  if (streams.length === 0) return { kind: "stored" };
  // An edge has one stream per epoch: its newest says when it last sent.
  const newest = new Map<string, number>();
  for (const s of streams) {
    const had = newest.get(s.edge_id);
    if (had === undefined || s.age_seconds < had) newest.set(s.edge_id, s.age_seconds);
  }
  const quiet: QuietEdge[] = [];
  for (const [id, age] of newest) {
    if (age > EDGE_QUIET_AFTER_S) quiet.push({ id, quietFor: age });
  }
  if (quiet.length === 0) return { kind: "fed" };
  quiet.sort((a, b) => a.id.localeCompare(b.id));
  return { kind: "quiet", edges: quiet };
}

// "12 min", "3 h": how long an edge has been quiet.
export function fmtQuietFor(seconds: number): string {
  if (seconds < 120) return `${Math.round(seconds)} s`;
  if (seconds < 7200) return `${Math.round(seconds / 60)} min`;
  if (seconds < 172_800) return `${Math.round(seconds / 3600)} h`;
  return `${Math.round(seconds / 86_400)} d`;
}

// Where the devices and settings are decided.
//
// An instance decides its own unless it is an edge told to take them from
// central (MIKROTIK_NMS_EDGE_CONFIG=central): then an edit made on it is
// refused, and has to be made on central. The other way round, an edit made
// on central reaches only an edge that takes its configuration from there —
// which central sees by the edge asking for it every few seconds.

// How long ago an edge may last have asked central for its configuration and
// still count as taking it from there (it asks every 5 s; once a minute
// while central gives none).
export const CONFIG_ASKED_WITHIN_S = 120;

export type ConfigAuthority =
  // Changes made here take effect here.
  | { kind: "here" }
  // This instance takes its devices and settings from central.
  | { kind: "central"; url: string }
  // This instance is central, and these edges — which are sending — decide
  // their own: what is changed here does not reach them.
  | { kind: "edges-own"; edges: string[] };

export function configAuthority(sys: Pick<SystemInfo, "pollers" | "edge_link">): ConfigAuthority {
  const link = sys.edge_link;
  if (link?.config?.from_central) return { kind: "central", url: link.outbox?.central_url ?? "" };
  if (sys.pollers !== "off") return { kind: "here" };
  // Central. Only an edge that is sending is judged: of a quiet one nothing
  // is known, and the feed's band says so.
  const sending = new Set<string>();
  for (const s of link?.streams ?? []) {
    if (s.age_seconds <= EDGE_QUIET_AFTER_S) sending.add(s.edge_id);
  }
  for (const g of link?.config_given ?? []) {
    if (g.age_seconds <= CONFIG_ASKED_WITHIN_S) sending.delete(g.edge_id);
  }
  if (sending.size === 0) return { kind: "here" };
  return { kind: "edges-own", edges: [...sending].sort((a, b) => a.localeCompare(b)) };
}

// Whether a device action — an audit, a diagnose pass — can be asked for on
// this instance at all: it reads the devices itself, or its edge does and
// runs them for it. A backend from before the field: by the polling mode.
export function deviceActionsRun(h: { pollers: "local" | "off"; actions?: "here" | "edge" | "none" }): boolean {
  return (h.actions ?? (h.pollers === "off" ? "none" : "here")) !== "none";
}
