import type { ReactNode } from "react";
import type { Pulse as PulseData } from "../api";
import { delta, pct, usd } from "../lib";

function Delta({ cur, prev, higherIsGood }: { cur: number; prev: number; higherIsGood: boolean }) {
  const d = delta(cur, prev);
  if (!d) return null;
  const good = d.dir === "flat" ? "flat" : String((d.dir === "up") === higherIsGood);
  return (
    <span className="delta" data-good={good} aria-label={`${d.text} vs last week`}>
      {d.text}
    </span>
  );
}

function Stat({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="stat">
      <dt className="stat__label">{label}</dt>
      <dd className="stat__value">{children}</dd>
    </div>
  );
}

export function Pulse({ p, action }: { p: PulseData | undefined; action?: ReactNode }) {
  return (
    <section className="panel" aria-labelledby="pulse-h">
      <div className="panel__head">
        <h2 id="pulse-h">Pulse</h2>
        <span className="muted" style={{ fontSize: 12.5 }}>
          This week vs last
        </span>
        {action}
      </div>
      {!p ? (
        <div className="pulse" aria-hidden="true">
          {[0, 1, 2, 3].map((i) => (
            <div key={i} className="skeleton" style={{ height: 46 }} />
          ))}
        </div>
      ) : (
        <dl className="pulse" style={{ margin: 0 }}>
          <Stat label="Items done">
            {p.done_week}
            <Delta cur={p.done_week} prev={p.done_prev} higherIsGood />
          </Stat>
          <Stat label="API-equivalent cost">
            {usd(p.cost_week, 0)}
            <Delta cur={p.cost_week} prev={p.cost_prev} higherIsGood={false} />
          </Stat>
          <Stat label="Cost per done item">{usd(p.cost_per_done)}</Stat>
          <Stat label="Gate pass rate">{pct(p.gate_pass_rate)}</Stat>
        </dl>
      )}
    </section>
  );
}
