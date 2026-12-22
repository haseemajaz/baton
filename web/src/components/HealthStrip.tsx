import type { SystemStatus } from "../api";
import { timeAgo, useNow } from "../lib";
import { linkItems } from "./Links";

type Tone = "ok" | "warn" | "bad" | "off";

interface Item {
  label: string;
  /** set when several items share a label (open problems); defaults to the label */
  key?: string;
  tone: Tone;
  detail: string;
  /** spoken status, so colour is never the only signal */
  status: string;
}

const AGE = (ts: string | null, now: number) => (ts ? now - new Date(ts).getTime() : Infinity);
const MIN = 60_000;

function weekday(ts: string): string {
  return new Date(ts).toLocaleString("en-GB", { weekday: "short", hour: "2-digit", minute: "2-digit" });
}

export function healthItems(s: SystemStatus, now: number): Item[] {
  const scanAge = AGE(s.scan.last, now);
  const ingestAge = AGE(s.ingest.last, now);
  const hookAge = AGE(s.hooks.last_event, now);
  const d = s.dispatch;
  const base: Item[] = [
    {
      label: "Serve",
      tone: "ok",
      status: "running",
      detail: `v${s.serve.version} · up ${timeAgo(s.serve.started, now).replace(" ago", "")}`,
    },
    {
      label: "Scan",
      tone: scanAge < 30 * MIN ? "ok" : scanAge < 3 * 60 * MIN ? "warn" : "bad",
      status: scanAge < 30 * MIN ? "ok" : "late",
      detail: `last ${timeAgo(s.scan.last, now)}`,
    },
    {
      label: "Ingest",
      tone: !s.ingest.ok ? "bad" : ingestAge < 5 * MIN ? "ok" : "warn",
      status: !s.ingest.ok ? "failing" : ingestAge < 5 * MIN ? "ok" : "late",
      detail: `${s.ingest.ok ? "ok" : "failed"} · ${timeAgo(s.ingest.last, now)}`,
    },
    {
      label: "Hooks",
      tone: !s.hooks.installed ? "bad" : hookAge < 24 * 60 * MIN ? "ok" : "warn",
      status: !s.hooks.installed ? "not installed" : "installed",
      detail: s.hooks.installed ? `last event ${timeAgo(s.hooks.last_event, now)}` : "run baton hooks install",
    },
    {
      label: "Weekly",
      tone: s.weekly.last_ok === false ? "bad" : s.weekly.last === null ? "off" : "ok",
      status: s.weekly.last_ok === false ? "last run failed" : s.weekly.last === null ? "never ran" : "ok",
      detail: s.weekly.next
        ? `next ${weekday(s.weekly.next)}${s.weekly.last_ok === false ? " · last failed" : ""}`
        : s.weekly.last
          ? `last ${timeAgo(s.weekly.last, now)}`
          : "not scheduled",
    },
    {
      label: "Dispatch",
      tone: !d.enabled ? "off" : d.paused ? "warn" : d.reason ? "warn" : "ok",
      status: !d.enabled ? "disabled" : d.paused ? "paused" : d.reason || "active",
      detail: !d.enabled ? "disabled in config" : d.paused ? "paused" : d.reason || "active",
    },
  ];
  const problems: Item[] = (s.alerts ?? []).map((a) => ({
    label: "Problem",
    key: a.name,
    tone: "bad",
    status: "open",
    detail: `${a.message} · ${timeAgo(a.since, now)}`,
  }));
  const links = linkItems(s.links, now).map(({ label, tone, detail, status }) => ({ label, tone, detail, status }));
  return [...problems, ...base, ...(s.server ? serverItems(s, now) : []), ...links];
}

/** Server-role items; only built when /api/system carries `server`. */
function serverItems(s: SystemStatus, now: number): Item[] {
  const items: Item[] = [];
  if (s.forgejo) {
    const f = s.forgejo;
    items.push({
      label: "Forgejo sync",
      tone: !f.ok ? "bad" : f.last_sync === null ? "off" : "ok",
      status: !f.ok ? "failing" : f.last_sync === null ? "never synced" : "ok",
      detail: `${f.ok ? "ok" : "failed"} · ${f.last_sync ? timeAgo(f.last_sync, now) : "never"}`,
    });
  }
  if (s.syncthing) {
    const st = s.syncthing;
    const fine = ["idle", "scanning", "syncing"].includes(st.state);
    items.push({
      label: "Syncthing",
      tone: fine ? "ok" : "bad",
      status: st.state,
      detail: `${st.state}${st.last ? ` · ${timeAgo(st.last, now)}` : ""}`,
    });
  }
  if (s.satellites) {
    const sats = s.satellites;
    const newest = sats.reduce((m, x) => Math.max(m, x.last_seen ? new Date(x.last_seen).getTime() : 0), 0);
    const stale = sats.some((x) => AGE(x.last_seen, now) > 15 * MIN);
    items.push({
      label: "Satellites",
      tone: sats.length === 0 ? "off" : stale ? "warn" : "ok",
      status: sats.length === 0 ? "none paired" : stale ? "not seen lately" : "ok",
      detail: sats.length === 0 ? "none paired" : `${sats.map((x) => x.name).join(", ")} · ${newest ? timeAgo(new Date(newest).toISOString(), now) : "never seen"}`,
    });
  }
  return items;
}

export function HealthStrip({ s }: { s: SystemStatus | undefined }) {
  const now = useNow(15_000);
  if (!s) {
    return (
      <ul className="health" aria-label="System health" aria-busy="true">
        {Array.from({ length: 6 }, (_, i) => (
          <li key={i} className="skeleton" style={{ height: 50 }} />
        ))}
      </ul>
    );
  }
  return (
    <ul className="health" aria-label="System health" data-server={s.server || s.links ? "true" : undefined}>
      {healthItems(s, now).map((it) => (
        <li key={it.key ?? it.label} className="health__item" data-tone={it.tone} title={`${it.label}: ${it.detail}`}>
          <span className="health__dot" aria-hidden="true" />
          <span className="health__label">
            {it.label}
            <span className="sr-only">: {it.status}</span>
          </span>
          <span className="health__detail">{it.detail}</span>
        </li>
      ))}
    </ul>
  );
}
