import { useEffect, useId, useLayoutEffect, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { api, ApiError, type RunLogLine } from "../api";
import { Icon } from "./Icon";
import "./runlog.css";

/** The run whose log is shown. */
export interface LogTarget {
  id: string;
  project: string;
  item_id: string;
}

const FOLLOW_MS = 3_000;
/** Lines kept on the page; older ones go. */
const KEEP = 3_000;
/** How close to the end still counts as reading the newest line, px. */
const AT_END = 48;

const FOCUSABLE = 'a[href], button:not([disabled]), [tabindex]:not([tabindex="-1"])';

const KIND_LABEL: Record<RunLogLine["kind"], string> = { text: "Agent", tool: "Tool", error: "Error", done: "Answer", plain: "Output" };

interface LogState {
  lines: RunLogLine[];
  running: boolean;
  missing: boolean;
  earlier: boolean;
  loaded: boolean;
  error: string | null;
}

const EMPTY: LogState = { lines: [], running: false, missing: false, earlier: false, loaded: false, error: null };

/** Reads the log by offset, again every few seconds while the run runs and the page is visible. */
function useRunLog(id: string): LogState {
  const [state, setState] = useState<LogState>(EMPTY);
  useEffect(() => {
    let alive = true;
    let busy = false;
    let ended = false;
    let timer: number | undefined;
    let offset: number | undefined;
    let cur = EMPTY;
    const show = (next: LogState) => {
      cur = next;
      setState(next);
    };
    const read = async () => {
      window.clearTimeout(timer);
      if (!alive || busy || ended || document.hidden) return; // visibilitychange starts it again
      busy = true;
      let wait = FOLLOW_MS;
      try {
        const r = await api.runLog(id, offset);
        if (!alive) return;
        // Nothing to go on from yet: the next read asks for the end again.
        if (!r.missing) offset = r.next;
        show({
          lines: r.lines.length > 0 ? [...cur.lines, ...r.lines].slice(-KEEP) : cur.lines,
          running: r.running,
          missing: r.missing,
          earlier: cur.earlier || r.earlier || cur.lines.length + r.lines.length > KEEP,
          loaded: true,
          error: null,
        });
        if (r.more) wait = 100;
        else if (!r.running) ended = true;
      } catch (e) {
        if (!alive) return;
        // A refusal stays one; anything else may pass (a restart, the network).
        ended = e instanceof ApiError && e.status >= 400 && e.status < 500 && e.status !== 429;
        show({ ...cur, running: cur.running && !ended, error: e instanceof Error ? e.message : String(e) });
      } finally {
        busy = false;
      }
      if (!ended) timer = window.setTimeout(() => void read(), wait);
    };
    const onVisible = () => void read();
    document.addEventListener("visibilitychange", onVisible);
    void read();
    return () => {
      alive = false;
      window.clearTimeout(timer);
      document.removeEventListener("visibilitychange", onVisible);
    };
  }, [id]);
  return state;
}

/**
 * The log of an agent run: a drawer on desktop, a full-screen sheet on a phone. It stays at the
 * newest line until the reader scrolls up. It may open above the item panel, so it takes Escape and
 * Tab before that panel does.
 */
export function RunLog({ target, onClose }: { target: LogTarget; onClose: () => void }) {
  const log = useRunLog(target.id);
  const ref = useRef<HTMLDivElement>(null);
  const body = useRef<HTMLDivElement>(null);
  const titleId = useId();
  const [follow, setFollow] = useState(true);

  useEffect(() => {
    const opener = document.activeElement;
    ref.current?.focus();
    return () => {
      if (opener instanceof HTMLElement && opener.isConnected) opener.focus();
    };
  }, []);

  const closeRef = useRef(onClose);
  useLayoutEffect(() => {
    closeRef.current = onClose;
  });
  useEffect(() => {
    const onKey = (e: globalThis.KeyboardEvent) => {
      const root = ref.current;
      if (!root) return;
      if (e.key === "Escape") {
        e.stopImmediatePropagation();
        closeRef.current();
        return;
      }
      if (e.key !== "Tab") return;
      e.stopImmediatePropagation();
      const els = [...root.querySelectorAll<HTMLElement>(FOCUSABLE)];
      const at = els.indexOf(document.activeElement as HTMLElement);
      const next = e.shiftKey ? (at <= 0 ? els.length - 1 : at - 1) : at === els.length - 1 ? 0 : at + 1;
      e.preventDefault();
      els[next]?.focus();
    };
    // window, capturing: before the item panel's own handler on document
    window.addEventListener("keydown", onKey, true);
    return () => window.removeEventListener("keydown", onKey, true);
  }, []);

  useLayoutEffect(() => {
    const el = body.current;
    if (el && follow) el.scrollTop = el.scrollHeight;
  }, [log.lines, follow]);

  const status = log.running ? "Running" : log.loaded && !log.error ? "Finished" : "";
  return createPortal(
    <>
      <div className="drawer-backdrop" onClick={onClose} aria-hidden="true" />
      <div ref={ref} className="drawer runlog" role="dialog" aria-modal="true" aria-labelledby={titleId} tabIndex={-1} data-testid="run-log">
        <div className="drawer__head">
          <div style={{ flex: 1, minWidth: 0 }}>
            <h2 id={titleId}>
              Log of {target.project} {target.item_id}
            </h2>
            <div className="drawer__sub">
              <span className="mono">{target.id}</span>
              {status && (
                <span className="badge" role="status" data-testid="run-log-state">
                  {status}
                </span>
              )}
            </div>
          </div>
          <button className="btn btn--ghost" onClick={onClose} aria-label="Close log">
            <Icon name="x" size={18} />
          </button>
        </div>
        <div
          ref={body}
          className="drawer__body runlog__body"
          tabIndex={0}
          role="region"
          aria-label="Log lines"
          onScroll={(e) => {
            const el = e.currentTarget;
            setFollow(el.scrollHeight - el.scrollTop - el.clientHeight < AT_END);
          }}
        >
          {log.earlier && <p className="muted runlog__note">Earlier output is not shown.</p>}
          {!log.loaded && !log.error && <div className="skeleton" style={{ height: 160 }} />}
          {log.loaded && log.lines.length === 0 && !log.error && (
            <p className="empty">
              {log.running ? "No output yet. New lines show here as the agent works." : log.missing ? "There is no log for this run. Old logs are removed." : "The log has no output."}
            </p>
          )}
          <ol className="runlog__lines">
            {log.lines.map((l, i) => (
              // The list only grows at its end; an index is stable until old lines are dropped.
              <li key={i} data-kind={l.kind} data-testid="run-log-line">
                <span className="runlog__kind">{KIND_LABEL[l.kind] ?? "Output"}</span>
                <span className="runlog__text">{l.text}</span>
              </li>
            ))}
          </ol>
          {log.error && (
            <p className="error-note" role="alert">
              {log.error}
            </p>
          )}
        </div>
        {!follow && (
          <button className="btn btn--sm runlog__jump" onClick={() => setFollow(true)}>
            Go to the newest line
          </button>
        )}
      </div>
    </>,
    document.body,
  );
}
