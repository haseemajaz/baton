// Two-letter project mark. Hue is derived from the name so it stays stable across screens.

const HUES = [
  ["#5b45f2", "#8a6dff"],
  ["#2f6fe0", "#5aa0ff"],
  ["#b4237f", "#e2559f"],
  ["#0f8f7a", "#2fc4a6"],
  ["#c0620f", "#f0973e"],
  ["#6f3ad6", "#b07cff"],
  ["#1f8aa8", "#4fc3e0"],
] as const;

function hash(s: string): number {
  let h = 0;
  for (let i = 0; i < s.length; i++) h = (h * 31 + s.charCodeAt(i)) >>> 0;
  return h;
}

export function initials(name: string): string {
  const parts = name.split(/[_\-\s]+/).filter(Boolean);
  const a = parts[0]?.[0] ?? "?";
  const b = parts.length > 1 ? (parts[1]?.[0] ?? "") : (parts[0]?.[1] ?? "");
  return (a + b).toUpperCase();
}

export function MonoTile({ name, size = 30 }: { name: string; size?: number }) {
  const [from, to] = HUES[hash(name) % HUES.length]!;
  return (
    <span
      className="mono-tile"
      aria-hidden="true"
      style={{
        width: size,
        height: size,
        borderRadius: Math.round(size / 3),
        fontSize: size < 28 ? 10.5 : 11.5,
        background: `linear-gradient(135deg, ${from}, ${to})`,
      }}
    >
      {initials(name)}
    </span>
  );
}
