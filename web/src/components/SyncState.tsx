import type { SyncStatus } from "../api";
import { timeAgo } from "../lib";

/** One line of git sync state for a server-homed project. */
export function SyncState({ sync, now }: { sync: SyncStatus; now: number }) {
  const diverged = sync.ahead > 0 || sync.behind > 0;
  const tone = sync.paused ? "paused" : diverged ? "pending" : "ok";
  const text = sync.paused
    ? `Sync paused${sync.reason ? `: ${sync.reason}` : ""}`
    : diverged
      ? [sync.ahead > 0 && `${sync.ahead} ahead`, sync.behind > 0 && `${sync.behind} behind`].filter(Boolean).join(" · ")
      : "In sync";
  return (
    <div className="syncline" data-tone={tone} data-testid="sync-state">
      <span className="syncline__dot" aria-hidden="true" />
      <span>{text}</span>
      <span className="muted">· {sync.at ? `synced ${timeAgo(sync.at, now)}` : "never synced"}</span>
    </div>
  );
}
