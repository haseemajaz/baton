import type { MacCommand } from "../api";
import { timeAgo, useNow } from "../lib";

const KIND: Record<string, string> = {
  decide: "Answer",
  move: "Move",
  run: "Run",
  merge: "Merge",
  send_back: "Send back",
  discard: "Discard",
  dispatch: "Dispatcher",
  home_preview: "Move check",
  home_move: "Move to the server",
  upload: "Stop copying",
  add: "Add task",
  comment: "Comment",
};

/** placement commands are dropped after 10 minutes instead of waiting for the Mac to come back */
const PLACEMENT = new Set(["home_preview", "home_move", "upload"]);

/**
 * State of the newest command the owner queued for a satellite: queued (and whether the device is
 * offline, so it waits), applied, or failed with the device's answer.
 */
export function CommandState({
  c,
  device = "Mac",
  compact = false,
  onCancel,
}: {
  c: MacCommand;
  device?: string;
  compact?: boolean;
  /** stops waiting for the answer (the command itself stays queued: the Mac may still do it) */
  onCancel?: () => void;
}) {
  const now = useNow(15_000);
  const what = KIND[c.kind] ?? c.kind;
  const text =
    c.state === "queued"
      ? c.running
        ? `${what} is running on ${device}`
        : c.waiting
        ? PLACEMENT.has(c.kind)
          ? `${what} queued for ${device}; ${device} is offline, it is dropped after 10 minutes`
          : `${what} queued for ${device}; ${device} is offline, it runs when ${device} is back`
        : `${what} queued for ${device}`
      : c.state === "applied"
        ? `${what} applied on ${device}${c.acked ? ` ${timeAgo(c.acked, now)}` : ""}`
        : `${what} failed on ${device}: ${c.result}`;
  return (
    <span className="cmdstate" data-state={c.state} data-waiting={c.waiting || undefined} data-testid="command-state" title={c.result || text} role="status">
      <span className="cmdstate__dot" aria-hidden="true" />
      {compact
        ? c.state === "queued"
          ? c.running
            ? `running on ${device}`
            : c.waiting
              ? `waits for ${device}`
              : `queued for ${device}`
          : c.state === "applied"
            ? `applied on ${device}`
            : `failed on ${device}`
        : text}
      {onCancel && c.state === "queued" && (
        <>
          {" "}
          <button type="button" className="btn btn--ghost btn--sm" onClick={onCancel} data-testid="wait-cancel" title={`Stops waiting only: ${device} may still do it`}>
            Stop waiting
          </button>
        </>
      )}
    </span>
  );
}
