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
