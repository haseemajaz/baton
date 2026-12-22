import { api, type Links, type SystemStatus } from "../api";
import { useNow, useQuery } from "../lib";

export type LinkTone = "ok" | "warn" | "bad" | "off";

/** One link of this instance: a satellite, the VM agent runner, or (on the Mac) the server. */
export interface LinkItem {
  key: string;
  label: string;
  tone: LinkTone;
  /** "online, seen 12 s ago", "offline since 02:40", "on", "connected" */
  detail: string;
  status: string;
}

/** "12 s ago", "4 min ago", "3 h ago", "2 d ago". */
export function agoShort(ts: string, now: number): string {
  const s = Math.max(0, Math.round((now - new Date(ts).getTime()) / 1000));
  if (s < 60) return `${s} s ago`;
  const m = Math.round(s / 60);
  if (m < 60) return `${m} min ago`;
  const h = Math.round(m / 60);
  if (h < 24) return `${h} h ago`;
  return `${Math.round(h / 24)} d ago`;
}

/** "02:40" today, "Mon 02:40" within a week, "12 Dec" before. */
export function clock(ts: string, now: number): string {
  const d = new Date(ts);
  const age = now - d.getTime();
  const time = d.toLocaleTimeString("en-GB", { hour: "2-digit", minute: "2-digit" });
  if (age < 20 * 3600_000 && new Date(now).getDate() === d.getDate()) return time;
  if (age < 6 * 86400_000) return `${d.toLocaleDateString("en-GB", { weekday: "short" })} ${time}`;
  return d.toLocaleDateString("en-GB", { day: "numeric", month: "short" });
}

const RUNNER_TONE = { on: "ok", off: "off", unreachable: "bad" } as const;

export function linkItems(l: Links | undefined, now: number): LinkItem[] {
  if (!l) return [];
  const out: LinkItem[] = [];
  for (const s of l.satellites ?? []) {
    const detail = s.online
      ? `online, seen ${s.last_seen ? agoShort(s.last_seen, now) : "now"}`
      : s.last_seen
        ? `offline since ${clock(s.last_seen, now)}`
        : "never connected";
    out.push({ key: `sat-${s.id}`, label: s.name, tone: s.online ? "ok" : "bad", detail, status: s.online ? "online" : "offline" });
  }
  if (l.runner) {
    const r = l.runner;
    out.push({
      key: "runner",
      label: "VM agent runner",
      tone: RUNNER_TONE[r.state] ?? "off",
      detail: r.detail ? `${r.state} · ${r.detail}` : r.state,
      status: r.state,
    });
  }
  if (l.server) {
    const sv = l.server;
    const connected = sv.state === "connected";
    const when = connected ? sv.last_ok : sv.last_fail;
    out.push({
      key: "server",
      label: "Server",
      tone: connected ? "ok" : sv.state === "unknown" ? "off" : "bad",
      detail: sv.state === "unknown" ? "no sync yet" : `${sv.state}${when ? ` · ${agoShort(when, now)}` : ""}`,
      status: sv.state,
    });
  }
  return out;
}

/**
 * Top-bar link status (server and satellite roles): each satellite, the VM agent runner, or the
 * server. Polls /api/system every 30 s, since a device going quiet sends no event.
 */
export function LinkStatus() {
  const now = useNow(15_000);
  const tick = Math.floor(now / 30_000);
  const sys = useQuery<SystemStatus>(() => api.system(), [tick]);
  const items = linkItems(sys.data?.links, now);
  if (items.length === 0) return null;
  return (
    <ul className="links" aria-label="Links" data-testid="links">
      {items.map((it) => (
        <li
          key={it.key}
          className="links__item"
          data-tone={it.tone}
          data-testid="link"
          title={it.key === "server" && sys.data?.links?.server?.error ? `${it.label}: ${sys.data.links.server.error}` : `${it.label}: ${it.detail}`}
        >
          <span className="links__dot" aria-hidden="true" />
          <b>{it.label}:</b> <span>{it.key === "runner" ? it.status : it.detail}</span>
        </li>
      ))}
    </ul>
  );
}

/** Where a run or session runs: "VM", "Mac", "this machine". Nothing in the local role. */
export function WhereBadge({ where, testId = "where" }: { where: string | undefined; testId?: string }) {
  if (!where) return null;
  const vm = where === "VM";
  return (
    <span className="badge wbadge" data-where={vm ? "vm" : "device"} data-testid={testId} title={vm ? "Runs on the server VM" : `Runs on ${where}`}>
      <span className="sr-only">runs on </span>
      {where}
    </span>
  );
}
