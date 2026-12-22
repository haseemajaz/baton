import { useEffect, useId, useState, type FormEvent } from "react";
import { api, type Size, type SpendingLimits, type SpendingView } from "../api";
import { invalidate, usd, useQuery } from "../lib";
import { Gauge } from "./DispatchPanel";

const SIZES: Size[] = ["s", "m", "l"];

type Draft = { daily: string; s: string; m: string; l: string; codex: string; monthly: string; projectDaily: string; projects: Record<string, string> };

function toDraft(l: SpendingLimits): Draft {
  return {
    daily: String(l.daily_usd),
    s: String(l.cap_usd.s),
    m: String(l.cap_usd.m),
    l: String(l.cap_usd.l),
    codex: String(l.codex_runs_per_day),
    monthly: String(l.monthly_usd),
    projectDaily: String(l.project_daily_usd ?? 0),
    projects: Object.fromEntries(Object.entries(l.project_usd ?? {}).map(([k, x]) => [k, String(x)])),
  };
}

function fromDraft(d: Draft): SpendingLimits {
  return {
    daily_usd: Number(d.daily),
    cap_usd: { s: Number(d.s), m: Number(d.m), l: Number(d.l) },
    codex_runs_per_day: Number(d.codex),
    monthly_usd: d.monthly.trim() === "" ? 0 : Number(d.monthly),
    project_daily_usd: d.projectDaily.trim() === "" ? 0 : Number(d.projectDaily),
    project_usd: Object.fromEntries(Object.entries(d.projects).filter(([, x]) => x.trim() !== "").map(([k, x]) => [k, Number(x)])),
  };
}

/** Mirrors the server's validation so the form says what is wrong before saving; the server decides. */
export function validateDraft(d: Draft, v: SpendingView): string | null {
  const l = fromDraft(d);
  const bad = (x: number) => !Number.isFinite(x);
  if (bad(l.daily_usd) || l.daily_usd < 0 || l.daily_usd > v.ranges.max_daily_usd)
    return `Daily budget must be between $0 and $${v.ranges.max_daily_usd}.`;
  for (const s of SIZES) {
    const c = l.cap_usd[s];
    if (bad(c) || c <= 0) return `Cap for size ${s} must be above $0.`;
    if (c > l.daily_usd) return `Cap for size ${s} is above the daily budget.`;
  }
  if (!Number.isInteger(l.codex_runs_per_day) || l.codex_runs_per_day < 0 || l.codex_runs_per_day > v.ranges.max_codex_runs)
    return `Codex runs per day must be a whole number from 0 to ${v.ranges.max_codex_runs}.`;
  if (bad(l.monthly_usd) || l.monthly_usd < 0 || l.monthly_usd > v.ranges.max_monthly_usd)
    return `Monthly budget must be between $0 and $${v.ranges.max_monthly_usd}.`;
  if (l.monthly_usd > 0 && l.monthly_usd < l.daily_usd) return "Monthly budget must be 0 (none) or at least the daily budget.";
  const pd = l.project_daily_usd ?? 0;
  if (bad(pd) || pd < 0 || pd > v.ranges.max_daily_usd) return `A project's daily budget must be between $0 and $${v.ranges.max_daily_usd}.`;
  for (const [id, x] of Object.entries(l.project_usd ?? {})) {
    if (bad(x) || x < 0 || x > v.ranges.max_daily_usd) return `The daily budget of ${v.projects?.find((p) => p.id === id)?.name ?? id} must be between $0 and $${v.ranges.max_daily_usd}.`;
  }
  return null;
}

const SOURCE: Record<SpendingView["source"], string> = {
  config: "config defaults",
  override: "set in the browser",
  server: "from the server",
};

function Field({
  label,
  hint,
  value,
  onChange,
  disabled,
  step = "0.5",
  prefix = "$",
  testId,
}: {
  label: string;
  hint: string;
  value: string;
  onChange: (v: string) => void;
  disabled: boolean;
  step?: string;
  prefix?: string;
  testId: string;
}) {
  const id = useId();
  return (
    <div className="spend__field">
      <label htmlFor={id} className="switch__label">
        {label}
      </label>
      <div className="spend__input">
        {prefix && <span aria-hidden="true">{prefix}</span>}
        <input
          id={id}
          className="field num"
          type="number"
          inputMode="decimal"
          min={0}
          step={step}
          value={value}
          onChange={(e) => onChange(e.target.value)}
          disabled={disabled}
          data-testid={testId}
        />
      </div>
      <div className="switch__hint">{hint}</div>
    </div>
  );
}

/**
 * Settings > Spending: the agent budget pooled across the VM and the Mac, per-run caps, Codex runs
 * per day and an optional monthly budget. Edited here on the server (and in the local role); a
 * satellite shows the server's values read-only. Current spend sits next to each limit.
 */
export function SpendingSettings() {
  const q = useQuery(() => api.spending(), []);
  const v = q.data;
  const [draft, setDraft] = useState<Draft | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [saved, setSaved] = useState<string | null>(null);

  // Start from the server's values; keep edits while live refetches come in.
  useEffect(() => {
    // eslint-disable-next-line react-hooks/set-state-in-effect
    if (v && draft === null) setDraft(toDraft(v.effective));
  }, [v, draft]);

  if (!v || !draft) {
    return (
      <section className="card" aria-labelledby="set-spending" data-testid="spending">
        <div className="card__head">
          <h2 id="set-spending">Spending</h2>
        </div>
        {q.error ? <p className="error-note">Could not load spending limits: {q.error}</p> : <div className="skeleton" style={{ height: 220 }} />}
      </section>
    );
  }

  const ro = !v.editable;
  const local = validateDraft(draft, v);
  const changed = JSON.stringify(fromDraft(draft)) !== JSON.stringify(v.effective);
  const set = (k: Exclude<keyof Draft, "projects">) => (x: string) => {
    setSaved(null);
    setDraft({ ...draft, [k]: x });
  };
  const setProject = (id: string) => (x: string) => {
    setSaved(null);
    setDraft({ ...draft, projects: { ...draft.projects, [id]: x } });
  };

  const save = async (e: FormEvent) => {
    e.preventDefault();
    if (local || busy) return;
    setBusy(true);
    setError(null);
    try {
      const next = await api.setSpending(fromDraft(draft));
      setDraft(toDraft(next.effective));
      setSaved("Saved. The dispatcher uses the new limits now.");
      q.reload();
      invalidate();
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  };

  const reset = async () => {
    setBusy(true);
    setError(null);
    try {
      const next = await api.resetSpending();
      setDraft(toDraft(next.effective));
      setSaved("Back to the config defaults.");
      q.reload();
      invalidate();
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  };

  const eff = v.effective;
  const monthPct = eff.monthly_usd > 0 ? (v.spend.month_usd / eff.monthly_usd) * 100 : 0;
  return (
    <section className="card spend" aria-labelledby="set-spending" data-testid="spending">
      <div className="card__head">
        <h2 id="set-spending">Spending</h2>
        <p>
          One pool for agent runs on the VM and the Mac. Amounts are API-equivalent. Limits: {SOURCE[v.source]}.
        </p>
      </div>
      {ro && (
        <p className="muted" style={{ fontSize: 12.5, marginTop: 0 }} data-testid="spending-readonly">
          Read-only here: {v.readonly_reason}.
        </p>
      )}

      <div className="spend__now" aria-label="Spend against the limits">
        <Gauge value={v.spend.day_usd + v.spend.reserved_usd} max={eff.daily_usd} label="Pooled agent spend today against the daily budget" small>
          <div className="runrow__meta" data-testid="spend-today">
            <span>Today</span>
            <span>
              {usd(v.spend.day_usd)}
              {v.spend.reserved_usd > 0 ? ` + ${usd(v.spend.reserved_usd)} reserved` : ""} / {usd(eff.daily_usd, 0)}
            </span>
          </div>
        </Gauge>
        {eff.monthly_usd > 0 ? (
          <Gauge value={v.spend.month_usd} max={eff.monthly_usd} label="Agent spend this month against the monthly budget" small>
            <div className="runrow__meta" data-testid="spend-month">
              <span title={v.time_zone ? `Months start at midnight ${v.time_zone}` : undefined}>This month{monthPct >= v.ranges.monthly_warn_pct && monthPct < 100 ? ` · over ${v.ranges.monthly_warn_pct} %` : monthPct >= 100 ? " · stopped" : ""}</span>
              <span>
                {usd(v.spend.month_usd)} / {usd(eff.monthly_usd, 0)}
              </span>
            </div>
          </Gauge>
        ) : (
          <div className="runrow__meta" data-testid="spend-month">
            <span title={v.time_zone ? `Months start at midnight ${v.time_zone}` : undefined}>This month</span>
            <span>{usd(v.spend.month_usd)} · no monthly budget</span>
          </div>
        )}
        {v.month_missing && v.month_missing.length > 0 && (
          <p className="muted" style={{ fontSize: 12.5, margin: "4px 0" }} role="status" data-testid="spend-month-missing">
            {v.month_missing.join(", ")} {v.month_missing.length === 1 ? "sends" : "send"} no month spend (older Baton build): counted as $0
            this month until updated.
          </p>
        )}
        <div className="runrow__meta">
          <span>Codex runs today</span>
          <span className="num">
            {v.spend.codex_runs} / {eff.codex_runs_per_day}
          </span>
        </div>
      </div>

      <form onSubmit={(e) => void save(e)} className="spend__form" aria-label="Spending limits">
        <Field
          label="Daily agent budget"
          hint={`Pooled across the VM and the Mac. Default ${usd(v.defaults.daily_usd, 0)}.`}
          value={draft.daily}
          onChange={set("daily")}
          disabled={ro || busy}
          testId="spend-daily"
        />
        {SIZES.map((s) => (
          <Field
            key={s}
            label={`Per-run cap, size ${s}`}
            hint={`A run stops at this cost. Default ${usd(v.defaults.cap_usd[s], 0)}.`}
            value={draft[s]}
            onChange={set(s)}
            disabled={ro || busy}
            testId={`spend-cap-${s}`}
          />
        ))}
        <Field
          label="Codex runs per day"
          hint={`Codex is not priced; this counts runs. Default ${v.defaults.codex_runs_per_day}.`}
          value={draft.codex}
          onChange={set("codex")}
          disabled={ro || busy}
          step="1"
          prefix=""
          testId="spend-codex"
        />
        <Field
          label="Monthly agent budget"
          hint={`0 = none. Default ${usd(v.defaults.monthly_usd, 0)}. Telegram alerts at 50, 80 and 100 %; no new run at 100 %.`}
          value={draft.monthly}
          onChange={set("monthly")}
          disabled={ro || busy}
          testId="spend-monthly"
        />
        <Field
          label="Daily budget of one project"
          hint={`No project may spend more than this in a day, whatever the pool has left; 0 = none. Default ${usd(v.defaults.project_daily_usd ?? 0, 0)}. Days start at midnight ${v.time_zone ?? "in the server's zone"}.`}
          value={draft.projectDaily}
          onChange={set("projectDaily")}
          disabled={ro || busy}
          testId="spend-project-daily"
        />
        {(v.projects ?? []).length > 0 && (
          <details className="spend__field" data-testid="spend-projects">
            <summary className="switch__label">Per-project overrides ({Object.values(draft.projects).filter((x) => x.trim() !== "").length})</summary>
            <ul className="spend__projects">
              {(v.projects ?? []).map((p) => (
                <li key={p.id}>
                  <span>
                    {p.name} <span className="muted">today {usd(p.day_usd)}</span>
                  </span>
                  <span className="spend__input">
                    <span aria-hidden="true">$</span>
                    <input
                      className="field num"
                      type="number"
                      min={0}
                      step="0.5"
                      placeholder={String(draft.projectDaily)}
                      aria-label={`Daily budget of ${p.name}`}
                      value={draft.projects[p.id] ?? ""}
                      onChange={(e) => setProject(p.id)(e.target.value)}
                      disabled={ro || busy}
                      data-testid={`spend-project-${p.id}`}
                    />
                  </span>
                </li>
              ))}
            </ul>
            <div className="switch__hint">Leave a field empty to use the default above.</div>
          </details>
        )}
        {!ro && (
          <div className="spend__actions">
            <button className="btn btn--primary btn--sm" type="submit" disabled={busy || !changed || local !== null}>
              Save limits
            </button>
            <button className="btn btn--ghost btn--sm" type="button" onClick={() => void reset()} disabled={busy || v.source !== "override"}>
              Reset to defaults
            </button>
            {local && changed && (
              <span className="error-note" role="alert" data-testid="spend-invalid">
                {local}
              </span>
            )}
            {error && (
              <span className="error-note" role="alert">
                Not saved: {error}
              </span>
            )}
            {saved && !error && (
              <span className="muted" role="status" data-testid="spend-saved">
                {saved}
              </span>
            )}
          </div>
        )}
      </form>
    </section>
  );
}
