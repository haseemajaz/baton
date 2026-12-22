import { useEffect, useId, useRef, useState, type FormEvent } from "react";
import type { Decision } from "../api";
import { CommandState } from "./CommandState";
import { Icon } from "./Icon";
import { MonoTile } from "./MonoTile";

function age(days: number): string {
  if (days <= 0) return "today";
  if (days === 1) return "1 day";
  return `${days} days`;
}

function optionLetter(s: string): string | null {
  const m = /^\(([a-z])\)/i.exec(s.trim());
  return m?.[1]?.toLowerCase() ?? null;
}

export function DiffView({ diff }: { diff: string }) {
  return (
    <pre className="diff" aria-label="Proposed change">
      {diff.split("\n").map((line, i) => {
        const t = line.startsWith("+++") || line.startsWith("---")
          ? "file"
          : line.startsWith("@@")
            ? "hunk"
            : line.startsWith("+")
              ? "add"
              : line.startsWith("-")
                ? "del"
                : "ctx";
        return (
          <span className="diff__line" data-t={t} key={i}>
            {line || " "}
          </span>
        );
      })}
    </pre>
  );
}

export function DecisionCard({
  d,
  open,
  onToggle,
  onAnswer,
  onClose,
}: {
  d: Decision;
  open: boolean;
  onToggle: () => void;
  /** Resolves to a warning when the answer was saved but a follow-up failed; rejects when nothing was saved. */
  onAnswer: (answer: string) => Promise<string | undefined>;
  /** Removes the card after a saved answer with a warning. */
  onClose: () => void;
}) {
  const [text, setText] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [warning, setWarning] = useState<string | null>(null);
  const bodyId = useId();
  const recLetter = optionLetter(d.recommendation);
  const ref = useRef<HTMLElement>(null);
  useEffect(() => {
    if (open) ref.current?.scrollIntoView({
        block: "nearest",
        behavior: window.matchMedia("(prefers-reduced-motion: reduce)").matches ? "auto" : "smooth",
      });
  }, [open]);

  const answer = async (a: string) => {
    if (!a.trim() || busy || warning !== null) return;
    setBusy(true);
    setError(null);
    try {
      const w = await onAnswer(a.trim());
      if (w) {
        setWarning(w);
        setBusy(false);
      }
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
      setBusy(false);
    }
  };

  const submit = (e: FormEvent) => {
    e.preventDefault();
    void answer(text);
  };

  return (
    <article ref={ref} className="dcard" data-open={open} aria-label={`${d.project} ${d.id}: ${d.title}`}>
      <button className="dcard__toggle" aria-expanded={open} aria-controls={open ? bodyId : undefined} onClick={onToggle}>
        <MonoTile name={d.project} />
        <span>
          <span className="dcard__title">{d.title}</span>
          <span className="dcard__meta">
            {d.project} · <span className="mono">{d.id}</span> · {age(d.age_days)}
            {d.priority === "p1" ? " · p1" : ""}
            {d.where ? ` · on ${d.where}` : ""}
          </span>
        </span>
        <Icon name="chevron" size={16} className="dcard__chev" />
      </button>
      {d.command && (
        <div className="dcard__cmd">
          <CommandState c={d.command} device={d.where} compact={!open} />
        </div>
      )}
      {open && (
        <div className="dcard__body" id={bodyId}>
          {d.context && (
            <div className="dcard__section">
              <div className="dcard__label">Context</div>
              <p className="dcard__text">{d.context}</p>
            </div>
          )}
          {d.diff && (
            <div className="dcard__section">
              <div className="dcard__label">Change</div>
              <DiffView diff={d.diff} />
            </div>
          )}
          <div className="dcard__section">
            <div className="dcard__label">Options</div>
            <div className="options">
              {d.options.map((o) => {
                const rec = recLetter !== null && optionLetter(o) === recLetter;
                return (
                  <button
                    key={o}
                    className="option"
                    data-rec={rec}
                    disabled={busy || warning !== null}
                    onClick={() => void answer(o)}
                  >
                    {o}
                    {rec && <span className="option__rec">Recommended</span>}
                  </button>
                );
              })}
            </div>
          </div>
          {d.recommendation && (
            <div className="dcard__section">
              <div className="dcard__label">Recommendation</div>
              <p className="dcard__text">{d.recommendation}</p>
            </div>
          )}
          <form className="answer" onSubmit={submit}>
            <label className="sr-only" htmlFor={`${bodyId}-a`}>
              Your own answer
            </label>
            <input
              id={`${bodyId}-a`}
              className="field"
              placeholder="Or write your answer"
              value={text}
              onChange={(e) => setText(e.target.value)}
              disabled={busy || warning !== null}
            />
            <button className="btn btn--primary btn--sm" type="submit" disabled={busy || warning !== null || !text.trim()}>
              Answer
            </button>
          </form>
          {error && (
            <p className="error-note" role="alert" style={{ marginTop: 8 }}>
              Not saved: {error}
            </p>
          )}
          {warning !== null && (
            <div role="alert" style={{ marginTop: 8 }}>
              <p className="error-note">Saved, but: {warning}</p>
              <button className="btn btn--ghost btn--sm" type="button" onClick={onClose}>
                Close
              </button>
            </div>
          )}
        </div>
      )}
    </article>
  );
}
