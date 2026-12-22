/** 20-segment progress bar. */
export function SegBar({ value, color, label }: { value: number; color: string; label: string }) {
  const on = Math.round(Math.max(0, Math.min(1, value)) * 20);
  return (
    <div
      className="segbar"
      role="progressbar"
      aria-label={label}
      aria-valuemin={0}
      aria-valuemax={100}
      aria-valuenow={Math.round(value * 100)}
      style={{ ["--seg" as string]: color }}
    >
      {Array.from({ length: 20 }, (_, i) => (
        <i key={i} data-on={i < on} />
      ))}
    </div>
  );
}
