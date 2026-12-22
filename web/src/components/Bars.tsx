import { useElementSize } from "../lib";
import { useTooltip } from "./Tooltip";

export interface Segment {
  key: string;
  label: string;
  value: number;
  color: string;
}

export interface BarRow {
  key: string;
  label: string;
  total: number;
  segments: Segment[];
}

/** Horizontal stacked bars, one row per entity, 2 px surface gaps between segments. */
export function StackedBars({
  rows,
  format,
  label,
}: {
  rows: BarRow[];
  format: (n: number) => string;
  label: string;
}) {
  const tip = useTooltip();
  const max = Math.max(...rows.map((r) => r.total), 0.0001);
  const tipContent = (r: BarRow) => (
    <>
      <div className="tooltip__title">{r.label}</div>
      {r.segments.map((s) => (
        <div className="tooltip__row" key={s.key}>
          <span>
            <i style={{ background: s.color }} />
            {s.label}
          </span>
          <span>{format(s.value)}</span>
        </div>
      ))}
      <div className="tooltip__row" style={{ marginTop: 4 }}>
        <span>Total</span>
        <b>{format(r.total)}</b>
      </div>
    </>
  );
  return (
    <div className="hbars" role="list" aria-label={label}>
      {rows.map((r) => {
        const width = (r.total / max) * 100;
        return (
          <div
            key={r.key}
            className="hbar"
            role="listitem"
            tabIndex={0}
            aria-label={`${r.label}: ${format(r.total)}, ${r.segments.map((s) => `${s.label} ${format(s.value)}`).join(", ")}`}
            onMouseMove={(e) => tip.show(e, tipContent(r))}
            onMouseLeave={tip.hide}
            onFocus={(e) => tip.showAt(e.currentTarget, tipContent(r))}
            onBlur={tip.hide}
          >
            <span className="hbar__label">{r.label}</span>
            <div className="hbar__track" aria-hidden="true">
              <div className="hbar__fill" style={{ width: `${width}%` }}>
                {r.segments.map((s) =>
                  s.value > 0 ? (
                    <i key={s.key} style={{ flexGrow: s.value, background: s.color }} />
                  ) : null,
                )}
              </div>
            </div>
            <span className="hbar__value">{format(r.total)}</span>
          </div>
        );
      })}
      {tip.node}
    </div>
  );
}

export interface DayBar {
  key: string;
  label: string;
  short: string;
  segments: Segment[];
}

/** Vertical stacked bars per day with a light y grid. */
export function DayBars({
  days,
  height = 180,
  format,
  label,
}: {
  days: DayBar[];
  height?: number;
  format: (n: number) => string;
  label: string;
}) {
  const tip = useTooltip();
  const [ref, size] = useElementSize<HTMLDivElement>();
  const W = size.w || 800;
  const padL = 34;
  const padB = 22;
  const padT = 8;
  const padR = 18;
  const innerH = height - padB - padT;
  const totals = days.map((d) => d.segments.reduce((s, x) => s + x.value, 0));
  const rawMax = Math.max(...totals, 1);
  const step = rawMax <= 5 ? 1 : rawMax <= 10 ? 2 : rawMax <= 25 ? 5 : rawMax <= 50 ? 10 : Math.ceil(rawMax / 50) * 10;
  const max = Math.ceil(rawMax / step) * step;
  const ticks = Array.from({ length: max / step + 1 }, (_, i) => i * step);
  const slot = (W - padL - padR) / Math.max(days.length, 1);
  const bw = Math.min(Math.max(slot - 6, 4), 26);
  const y = (v: number) => padT + innerH - (v / max) * innerH;

  return (
    <div className="tl-chart" ref={ref}>
      <svg viewBox={`0 0 ${W} ${height}`} width={W} height={height} role="img" aria-label={label}>
        {ticks.map((t) => (
          <g key={t}>
            <line className="grid" x1={padL} x2={W - padR} y1={y(t)} y2={y(t)} />
            <text className="axis" x={padL - 8} y={y(t) + 4} textAnchor="end">
              {format(t)}
            </text>
          </g>
        ))}
        {days.map((d, i) => {
          const cx = padL + slot * i + slot / 2;
          let acc = 0;
          const total = totals[i] ?? 0;
          const content = (
            <>
              <div className="tooltip__title">{d.label}</div>
              {d.segments.map((s) => (
                <div className="tooltip__row" key={s.key}>
                  <span>
                    <i style={{ background: s.color }} />
                    {s.label}
                  </span>
                  <span>{format(s.value)}</span>
                </div>
              ))}
            </>
          );
          return (
            <g
              key={d.key}
              onMouseMove={(e) => tip.show(e, content)}
              onMouseLeave={tip.hide}
              style={{ cursor: "default" }}
            >
              <rect x={cx - slot / 2} y={padT} width={slot} height={innerH} fill="transparent" />
              {d.segments.map((s, si) => {
                if (s.value <= 0) return null;
                const y0 = y(acc);
                acc += s.value;
                const y1 = y(acc);
                const top = acc === total;
                const h = Math.max(y0 - y1 - (si > 0 ? 2 : 0), 1);
                return (
                  <rect key={s.key} x={cx - bw / 2} y={y1} width={bw} height={h} rx={top ? 3 : 1} fill={s.color} />
                );
              })}
              {(i % Math.ceil(days.length / 10) === 0 || i === days.length - 1) && (
                <text className="axis" x={cx} y={height - 6} textAnchor={i === days.length - 1 ? "end" : "middle"}>
                  {d.short}
                </text>
              )}
            </g>
          );
        })}
      </svg>
      {tip.node}
    </div>
  );
}
