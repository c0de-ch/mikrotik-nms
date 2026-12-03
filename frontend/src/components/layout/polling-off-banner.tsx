"use client";

import { useEffect, useState } from "react";
import { PauseGlyph } from "@/components/devices/device-load";
import { useAuth } from "@/context/auth";
import { api } from "@/lib/api";
import { fmtQuietFor, instanceFeed, type InstanceFeed } from "@/lib/edge-link";

// How often the banner asks where the instance's data comes from: an edge
// that goes quiet, or comes back, shows within half a minute.
const REFRESH_MS = 30_000;

// PollingOffBanner tells everyone on this instance when what they see is not
// being updated. It has no close button on purpose — the state belongs to
// the instance, not to the tab, and hiding it is how someone ends up
// debugging "stale" data for an hour. It stays quiet (muted band):
// informational, not an alarm. Its one mark is the device-load pause glyph in
// the "hold" colour — the instance-wide version of a paused device, so the
// two read as the same state.
//
// Three cases have a band, one has none:
//   - the instance reads no devices and no edge sends it anything
//     (MIKROTIK_NMS_POLLERS=off on a copy of the database): stored history;
//   - it reads none and its edge has gone quiet: stored history until the
//     edge is back, which is nothing this instance can fix;
//   - it reads none and its edge is sending: nothing to say — the data is
//     as current as on an instance that polls;
//   - it reads the devices itself: nothing to say.
export function PollingOffBanner() {
  const { token } = useAuth();
  const [feed, setFeed] = useState<InstanceFeed>({ kind: "polling" });

  useEffect(() => {
    if (!token) return;
    let cancelled = false;
    const load = () => {
      api
        .system(token)
        .then((sys) => {
          if (!cancelled) setFeed(instanceFeed(sys));
        })
        .catch(() => {
          // Unreachable backend: nothing to say about where its data comes from.
        });
    };
    const first = setTimeout(load, 0);
    const timer = setInterval(load, REFRESH_MS);
    return () => {
      cancelled = true;
      clearTimeout(first);
      clearInterval(timer);
    };
  }, [token]);

  if (feed.kind === "polling" || feed.kind === "fed") return null;

  return (
    <div
      role="status"
      className="flex items-start gap-2 border-b border-border bg-muted/60 px-4 py-2 text-sm leading-6 text-muted-foreground sm:px-6"
    >
      <PauseGlyph className="mt-1.5 text-load-hold" />
      {feed.kind === "stored" ? (
        <p className="min-w-0">
          <span className="font-medium text-foreground">Polling is off on this instance.</span>{" "}
          Devices are not contacted and nothing updates — this is stored history. Start the backend
          with{" "}
          <code className="rounded bg-background px-1.5 py-0.5 font-mono text-xs text-foreground [overflow-wrap:anywhere]">
            MIKROTIK_NMS_POLLERS=local
          </code>{" "}
          to poll.
        </p>
      ) : (
        <p className="min-w-0">
          <span className="font-medium text-foreground">
            {feed.edges.length === 1
              ? `Nothing has arrived from edge ${feed.edges[0].id} for ${fmtQuietFor(feed.edges[0].quietFor)}.`
              : `Nothing has arrived from ${feed.edges
                  .map((e) => `edge ${e.id} for ${fmtQuietFor(e.quietFor)}`)
                  .join(", ")}.`}
          </span>{" "}
          This instance reads no devices itself: what you see{" "}
          {feed.edges.length === 1 ? "is" : "of their devices is"} as it was stored until then. An
          edge keeps what it reads meanwhile and sends it once it reaches this instance again.
        </p>
      )}
    </div>
  );
}
