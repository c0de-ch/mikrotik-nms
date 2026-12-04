"use client";

import { useEffect, useState } from "react";
import { PauseGlyph } from "@/components/devices/device-load";
import { useAuth } from "@/context/auth";
import { api } from "@/lib/api";
import {
  configAuthority,
  fmtQuietFor,
  instanceFeed,
  type ConfigAuthority,
  type InstanceFeed,
} from "@/lib/edge-link";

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
//
// A second band, of the same kind, says where the devices and settings are
// decided when that is not simply "here" (configAuthority):
//   - on an edge that takes its configuration from central: edits are made
//     there, and refused here;
//   - on central while its edge still decides its own: an edit made here
//     reaches nobody, which nothing else on the page would show.
export function PollingOffBanner() {
  const { token } = useAuth();
  const [feed, setFeed] = useState<InstanceFeed>({ kind: "polling" });
  const [authority, setAuthority] = useState<ConfigAuthority>({ kind: "here" });

  useEffect(() => {
    if (!token) return;
    let cancelled = false;
    const load = () => {
      api
        .system(token)
        .then((sys) => {
          if (cancelled) return;
          setFeed(instanceFeed(sys));
          setAuthority(configAuthority(sys));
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

  const feedBand = feed.kind === "stored" || feed.kind === "quiet";
  if (!feedBand && authority.kind === "here") return null;

  return (
    <>
      {feedBand && <FeedBand feed={feed} />}
      {authority.kind !== "here" && <AuthorityBand authority={authority} />}
    </>
  );
}

const bandClass =
  "flex items-start gap-2 border-b border-border bg-muted/60 px-4 py-2 text-sm leading-6 text-muted-foreground sm:px-6";

const codeClass =
  "rounded bg-background px-1.5 py-0.5 font-mono text-xs text-foreground [overflow-wrap:anywhere]";

function FeedBand({ feed }: { feed: Extract<InstanceFeed, { kind: "stored" | "quiet" }> }) {
  return (
    <div role="status" className={bandClass}>
      <PauseGlyph className="mt-1.5 text-load-hold" />
      {feed.kind === "stored" ? (
        <p className="min-w-0">
          <span className="font-medium text-foreground">Polling is off on this instance.</span>{" "}
          Devices are not contacted and nothing updates — this is stored history. Start the backend
          with <code className={codeClass}>MIKROTIK_NMS_POLLERS=local</code>{" "}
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

// AuthorityBand says where the devices and settings are decided, when that
// is not this instance.
function AuthorityBand({ authority }: { authority: Exclude<ConfigAuthority, { kind: "here" }> }) {
  return (
    <div role="status" className={bandClass}>
      <PauseGlyph className="mt-1.5 text-load-hold" />
      {authority.kind === "central" ? (
        <p className="min-w-0">
          <span className="font-medium text-foreground">
            Devices and settings are managed on central.
          </span>{" "}
          This instance takes its device list, the logins, the settings, ping targets, speed tests
          and DNS servers from{" "}
          {authority.url ? (
            <a
              href={authority.url}
              className="font-medium text-foreground underline underline-offset-2 [overflow-wrap:anywhere]"
            >
              {authority.url}
            </a>
          ) : (
            "central"
          )}{" "}
          every few seconds: change them there. A change made here is refused.
        </p>
      ) : (
        <p className="min-w-0">
          <span className="font-medium text-foreground">
            {authority.edges.length === 1
              ? `Edge ${authority.edges[0]} decides its own devices and settings.`
              : `Edges ${authority.edges.join(", ")} decide their own devices and settings.`}
          </span>{" "}
          What is changed on this instance does not reach{" "}
          {authority.edges.length === 1 ? "it" : "them"}: make the change on the edge, or set the
          edge to take its configuration from here with{" "}
          <code className={codeClass}>MIKROTIK_NMS_EDGE_CONFIG=central</code>.
        </p>
      )}
    </div>
  );
}
