import type { AlertList } from "@/lib/api";

// What the alerts page says about where the rules are judged, when that is
// not simply "here, by the instance that reads the devices". Pure: the page
// renders it, and it can be reasoned about without one.

export interface EvaluationNote {
  // "warn": the alerts shown are not being kept current right now.
  tone: "muted" | "warn";
  lines: string[];
}

function edgeNames(edges: string[] | undefined): string {
  const names = edges ?? [];
  if (names.length === 0) return "the edge";
  if (names.length === 1) return `edge ${names[0]}`;
  return `edges ${names.slice(0, -1).join(", ")} and ${names[names.length - 1]}`;
}

const COPIED =
  "Polling is off on this instance and nothing is sent to it, so the rules are not judged here: what you see is what the database held when it was copied.";

export function evaluationNote(data: AlertList, ruleLabel: (rule: string) => string): EvaluationNote | null {
  const ev = data.evaluation;
  if (!ev) {
    // A backend from before the field: by the old flag.
    return data.evaluating ? null : { tone: "muted", lines: [COPIED] };
  }
  if (ev.mode === "polling") return null;
  if (ev.mode === "off") return { tone: "muted", lines: [COPIED] };

  const from = edgeNames(ev.edges);
  if (!ev.judging) {
    const why = ev.waiting || "what the rules read is not current";
    return {
      tone: "warn",
      lines: [
        `The rules are not being judged: ${why}. The alerts below stay as they are until what ${from} sends is current again.`,
      ],
    };
  }
  const lines = [
    `The rules are judged here from what ${from} sends. Notifications are sent by the instance that reads the devices, not from here.`,
  ];
  const left = ev.not_judged ?? [];
  if (left.length > 0) {
    lines.push(
      `Not judged here: ${left.map(ruleLabel).join(", ")}. They go by what only the instance that reads the devices holds; an alert of theirs listed here is as it was when the database was copied.`,
    );
  }
  return { tone: "muted", lines };
}

// Where the header says the alerts come from.
export function evaluationSource(data: AlertList): string {
  const ev = data.evaluation;
  if (ev?.mode === "fed") return `judged every 30 seconds from what ${edgeNames(ev.edges)} sends`;
  return "evaluated every 30 seconds from what the pollers store";
}
