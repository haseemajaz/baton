import { useEffect, useRef, useState } from "react";
import type { ProjectRow } from "../api";
import { invalidate } from "../lib";
import { agentsKindOf, bulkKindOf, checkMove, runBulk, viaMac, type BulkKind, type BulkResult, type MoveCheck } from "../placement";
import { ConfirmButton } from "./ConfirmButton";

const KINDS: BulkKind[] = ["copy", "stop", "move", "allow", "hold"];

const noun = (n: number) => `${n} ${n === 1 ? "project" : "projects"}`;

const BUTTON: Record<BulkKind, (n: number) => string> = {
  copy: (n) => `Copy details for ${noun(n)}`,
  stop: (n) => `Stop copying for ${n}`,
  move: (n) => `Move ${n} to the server`,
  allow: (n) => `Allow agents for ${noun(n)}`,
  hold: (n) => `Hold agents for ${noun(n)}`,
};

const TITLE: Record<BulkKind, (n: number) => string> = {
  copy: (n) => `Copy the details of ${noun(n)} to the server?`,
  stop: (n) => `Stop copying details for ${noun(n)}?`,
  move: (n) => `Move ${noun(n)} to the server?`,
  allow: (n) => `Allow agents to start work on their own in ${noun(n)}?`,
  hold: (n) => `Hold agents in ${noun(n)}?`,
};

const SENTENCE: Record<BulkKind, string> = {
  copy: "For each project listed, one after the other: items without paths or code, runs and gate results go to your server so you can see them there. Code, diffs and file paths never leave this Mac. You can stop copying at any time.",
  stop: "For each project listed, one after the other, uploads stop: only totals reach the server from now on. You can copy details again at any time.",
  allow:
    "For each project listed, the dispatcher on the server may start Ready @agent items on its own from now on, within its limits and never for #security or #prod; with \"Tasks from Telegram may start on their own\" on, tasks filed from Telegram there start too. This needs your passkey sign-in. You can hold the agents again at any time.",
  hold: "For each project listed, the server starts no agent on its own from now on; a run already going finishes and you can still press Run yourself. You can allow the agents again at any time.",
  move: "Baton first checks each project listed and moves only those that pass, one after the other: it pushes the branches once to the server's Forgejo and never forces; from then on the server holds the backlog and runs the agents. This Mac keeps its copies and syncs. Agents stay held until you allow them. A project whose check is refused or fails is left untouched, with the reason shown.",
};

/** The names of every project a bulk action will touch, inside the confirmation. */
function NameList({ rows, checks }: { rows: ProjectRow[]; checks?: Record<string, MoveCheck> }) {
  return (
    <ul className="bulk__names" data-testid="bulk-names">
      {rows.map((p) => {
        const c = checks?.[p.id];
        return (
          <li key={p.id} data-check={c?.state}>
            <b>{p.name}</b>
            {c?.state === "checking" && <span className="muted"> checking…</span>}
            {c?.state === "ready" && (
              <span className="muted">
                {" "}
                ready: pushes {c.preview.branches.length ? c.preview.branches.join(", ") : "no branch"} to {c.preview.target || c.preview.remote || "Forgejo"}
                {c.preview.adopt ? " (adopts the existing repo)" : ""}
              </span>
            )}
            {(c?.state === "refused" || c?.state === "failed") && (
              <span className="error-note">
                {" "}
                {c.state}: {c.reasons.join("; ")}
              </span>
            )}
          </li>
        );
      })}
    </ul>
  );
}

/** Dialog body of a bulk move: checks each project in turn (a read-only preview) and reports into `onChecks`. */
function MoveChecks({ rows, checks, onChecks }: { rows: ProjectRow[]; checks: Record<string, MoveCheck>; onChecks: (c: Record<string, MoveCheck>) => void }) {
  useEffect(() => {
    let alive = true;
    const ctl = new AbortController(); // closing the dialog stops waiting for the Mac's answers
    const signal = ctl.signal;
    void (async () => {
      let acc: Record<string, MoveCheck> = Object.fromEntries(rows.map((p) => [p.id, { state: "checking" } as MoveCheck]));
      onChecks(acc);
      const record = (p: ProjectRow, c: MoveCheck) => {
        if (!alive) return;
        acc = { ...acc, [p.id]: c };
        onChecks(acc);
      };
      if (rows.every(viaMac)) {
        // the Mac answers all queued checks in one go: ask for them together instead of one poll cycle each
        await Promise.all(rows.map(async (p) => record(p, await checkMove(p.id, { signal }))));
        return;
      }
      for (const p of rows) {
        const c = await checkMove(p.id, { signal });
        if (!alive) return;
        record(p, c);
      }
    })();
    return () => {
      alive = false;
      ctl.abort();
    };
    // the rows are fixed while the dialog is open
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);
  return <NameList rows={rows} checks={checks} />;
}

function Results({
  results,
  total,
  waitingFor,
  onDismiss,
  onStop,
}: {
  results: BulkResult[];
  total: number;
  waitingFor: string | null;
  onDismiss: () => void;
  onStop: () => void;
}) {
  const ok = results.filter((r) => r.status === "ok").length;
  const running = results.length < total;
  return (
    <section className="bulk__results" aria-label="Result of the bulk change" data-testid="bulk-results" role="status">
      <div className="bulk__summary">
        <b>
          {running ? `Working: ${results.length} of ${total} done` : `${ok} of ${total} done${ok === total ? "" : `, ${total - ok} not changed`}`}
        </b>
        {running && waitingFor && (
          <span className="muted" data-testid="bulk-waiting">
            {" "}
            Waiting for {waitingFor}
          </span>
        )}
        {running && waitingFor && (
          <button type="button" className="btn btn--ghost btn--sm" onClick={onStop} data-testid="wait-cancel" title="Stops waiting only: the Mac may still do it">
            Stop waiting
          </button>
        )}
        {!running && (
          <button type="button" className="btn btn--ghost btn--sm" onClick={onDismiss}>
            Dismiss
          </button>
        )}
      </div>
      <ul>
        {results.map((r) => (
          <li key={r.id} data-status={r.status}>
            <b>{r.name}</b> <span className={r.status === "ok" ? "ok-note" : "error-note"}>{r.status}</span>
            <span className="muted"> {r.message}</span>
            {r.warnings.length > 0 && (
              <ul className="error-note">
                {r.warnings.map((w) => (
                  <li key={w}>{w}</li>
                ))}
              </ul>
            )}
          </li>
        ))}
      </ul>
    </section>
  );
}

/**
 * Bulk placement: one action per kind for the selected, visible rows, one confirmation that lists every
 * affected project by name, run one project after another with a result for each (ok, refused with the
 * server's reason, or failed). A move is checked per project first; the confirmation shows each check.
 */
export function BulkPlacement({
  selected,
  onClear,
  onDone,
}: {
  /** the selected rows that are visible */
  selected: ProjectRow[];
  onClear: () => void;
  /** ids that changed, so the caller can drop them from the selection */
  onDone: (okIds: string[]) => void;
}) {
  const [results, setResults] = useState<BulkResult[]>([]);
  const [total, setTotal] = useState(0);
  const [checks, setChecks] = useState<Record<string, MoveCheck>>({});
  /** the project whose Mac has not answered yet */
  const [waitingFor, setWaitingFor] = useState<string | null>(null);

  const ctl = useRef<AbortController | null>(null);
  useEffect(() => () => ctl.current?.abort(), []); // leaving the view stops waiting for the Mac

  const byKind = (k: BulkKind) => selected.filter((p) => (k === "allow" || k === "hold" ? agentsKindOf(p) : bulkKindOf(p)) === k);

  const run = async (kind: BulkKind, rows: ProjectRow[]) => {
    setResults([]);
    setTotal(rows.length);
    ctl.current = new AbortController();
    const out = await runBulk(
      kind,
      rows,
      checks,
      (r) => {
        setWaitingFor(null);
        setResults((cur) => [...cur, r]);
      },
      (p) => setWaitingFor(`${p.where ?? "the Mac"}: ${p.name}`),
      ctl.current.signal,
    );
    setWaitingFor(null);
    invalidate(true);
    onDone(out.filter((r) => r.status === "ok").map((r) => r.id));
  };

  const ready = (rows: ProjectRow[]) => rows.filter((p) => checks[p.id]?.state === "ready").length;
  const checking = (rows: ProjectRow[]) => rows.some((p) => checks[p.id] === undefined || checks[p.id]?.state === "checking");

  return (
    <>
      {results.length > 0 || total > 0 ? <Results
          results={results}
          total={total}
          waitingFor={waitingFor}
          onStop={() => ctl.current?.abort()}
          onDismiss={() => {
            setResults([]);
            setTotal(0);
          }}
        /> : null}
      {selected.length > 0 && (
        <div className="bulk" role="region" aria-label="Change several projects" data-testid="bulk-bar">
          <span className="bulk__count">
            <b>{selected.length}</b> selected
          </span>
          <div className="bulk__actions">
            {KINDS.map((k) => {
              const rows = byKind(k);
              if (rows.length === 0) return null;
              return (
                <ConfirmButton
                  key={k}
                  label={BUTTON[k](rows.length)}
                  title={TITLE[k](rows.length)}
                  sentence={SENTENCE[k]}
                  confirmLabel={
                    k === "move" ? `Move ${ready(rows)} now` : k === "copy" ? "Copy details" : k === "stop" ? "Stop copying" : k === "allow" ? "Allow agents" : "Hold agents"
                  }
                  confirmDisabled={k === "move" && (checking(rows) || ready(rows) === 0)}
                  danger={false}
                  small={false}
                  onConfirm={() => run(k, rows)}
                >
                  {k === "move" ? <MoveChecks rows={rows} checks={checks} onChecks={setChecks} /> : <NameList rows={rows} />}
                </ConfirmButton>
              );
            })}
            <button type="button" className="btn btn--ghost" onClick={onClear}>
              Clear selection
            </button>
          </div>
        </div>
      )}
    </>
  );
}
