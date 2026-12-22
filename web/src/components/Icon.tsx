// One authored icon set: 24 px grid, 1.6 stroke, round caps.

export type IconName =
  | "ask"
  | "network"
  | "board"
  | "projects"
  | "timeline"
  | "costs"
  | "knowledge"
  | "settings"
  | "models"
  | "clock"
  | "arrowUp"
  | "plus"
  | "check"
  | "x"
  | "chevron"
  | "link"
  | "play"
  | "stop"
  | "move"
  | "gate"
  | "decision"
  | "brain"
  | "map"
  | "spark"
  | "agents"
  | "pause"
  | "branch"
  | "external"
  | "warn";

const paths: Record<IconName, string> = {
  ask: "M5 5.5h14a1.5 1.5 0 0 1 1.5 1.5v8a1.5 1.5 0 0 1-1.5 1.5h-7.5L7 20v-3.5H5A1.5 1.5 0 0 1 3.5 15V7A1.5 1.5 0 0 1 5 5.5ZM8 10h8M8 13h5",
  network:
    "M12 9.5a2.5 2.5 0 1 0 0 5 2.5 2.5 0 0 0 0-5ZM5 4.5a2 2 0 1 0 0 4 2 2 0 0 0 0-4ZM19 4.5a2 2 0 1 0 0 4 2 2 0 0 0 0-4ZM5 15.5a2 2 0 1 0 0 4 2 2 0 0 0 0-4ZM19 15.5a2 2 0 1 0 0 4 2 2 0 0 0 0-4ZM6.6 7.6l3.4 3M17.4 7.6l-3.4 3M6.6 16.4l3.4-3M17.4 16.4l-3.4-3",
  board: "M4 5h4v14H4zM10 5h4v9h-4zM16 5h4v11h-4z",
  projects: "M4 6.5A1.5 1.5 0 0 1 5.5 5H10l2 2.5h6.5A1.5 1.5 0 0 1 20 9v8.5a1.5 1.5 0 0 1-1.5 1.5h-13A1.5 1.5 0 0 1 4 17.5v-11ZM4 10.5h16",
  timeline: "M4 12h16M7 8v8M12 6v12M17 9v6",
  costs: "M4 19h16M6 16v-4M10 16V8M14 16v-6M18 16V5",
  knowledge: "M5 4.5h9.5A3.5 3.5 0 0 1 18 8v11.5H8.5A3.5 3.5 0 0 1 5 16V4.5ZM5 16a3 3 0 0 1 3-3h10M9 8.5h5",
  settings: "M4 7h9M17 7h3M4 17h3M11 17h9M15 5v4M9 15v4",
  models: "M12 4 3.5 8.5 12 13l8.5-4.5L12 4ZM3.5 12.5 12 17l8.5-4.5M3.5 16.5 12 21l8.5-4.5",
  clock: "M12 4.5a7.5 7.5 0 1 0 0 15 7.5 7.5 0 0 0 0-15ZM12 8v4.5l3 1.8",
  arrowUp: "M12 19V5M6 11l6-6 6 6",
  plus: "M12 5v14M5 12h14",
  check: "M5 12.5l4.5 4.5L19 7.5",
  x: "M6 6l12 12M18 6 6 18",
  chevron: "M9 6l6 6-6 6",
  link: "M10 14a4 4 0 0 0 5.7 0l3-3a4 4 0 0 0-5.7-5.7l-1 1M14 10a4 4 0 0 0-5.7 0l-3 3a4 4 0 0 0 5.7 5.7l1-1",
  play: "M8 5.5v13l10-6.5-10-6.5Z",
  stop: "M7 7h10v10H7z",
  move: "M5 12h14M14 7l5 5-5 5",
  gate: "M12 3.5 5 6.5v5c0 4.2 3 7.6 7 9 4-1.4 7-4.8 7-9v-5l-7-3ZM9 12l2 2 4-4",
  decision: "M12 4v5M12 9 6 15v5M12 9l6 6v5",
  brain: "M9 5a3 3 0 0 0-3 3v.2A3 3 0 0 0 4.5 13 3 3 0 0 0 7 17.8 3 3 0 0 0 12 19V6a3 3 0 0 0-3-1ZM15 5a3 3 0 0 1 3 3v.2a3 3 0 0 1 1.5 4.8 3 3 0 0 1-2.5 4.8A3 3 0 0 1 12 19",
  map: "M9 5 4 7v12l5-2 6 2 5-2V5l-5 2-6-2ZM9 5v12M15 7v12",
  spark: "M12 4v4M12 16v4M4 12h4M16 12h4M6.5 6.5l2.5 2.5M15 15l2.5 2.5M17.5 6.5 15 9M9 15l-2.5 2.5",
  agents:
    "M9 5.5a3 3 0 1 0 0 6 3 3 0 0 0 0-6ZM3.5 19a5.5 5.5 0 0 1 11 0M15.5 5.8a3 3 0 0 1 0 5.4M17 14a5.5 5.5 0 0 1 3.5 5",
  pause: "M9 6v12M15 6v12",
  branch: "M7 4.5v15M7 8.5a2 2 0 1 0 0-4 2 2 0 0 0 0 4ZM17 10.5a2 2 0 1 0 0-4 2 2 0 0 0 0 4ZM17 10.5c0 4-4 4.5-10 6",
  external: "M14 5h5v5M19 5l-8 8M17 14v5H5V7h5",
  warn: "M12 4.5 3.5 19h17L12 4.5ZM12 10v4.5M12 17v.01",
};

export function Icon({ name, size = 20, className }: { name: IconName; size?: number; className?: string }) {
  return (
    <svg
      className={className}
      width={size}
      height={size}
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth={1.6}
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
      focusable="false"
    >
      <path d={paths[name]} />
    </svg>
  );
}

export function Logo({ size = 28, variant = "color" }: { size?: number; variant?: "color" | "white" }) {
  if (variant === "white") {
    return (
      <svg width={size} height={size} viewBox="0 0 32 32" aria-hidden="true" focusable="false">
        <path d="M8.5 23.5 21 11" stroke="#fff" strokeWidth="3" strokeLinecap="round" />
        <circle cx="22.5" cy="9.5" r="3.6" fill="#fff" />
        <circle cx="8" cy="24" r="1.8" fill="#fff" opacity="0.6" />
      </svg>
    );
  }
  return (
    <svg width={size} height={size} viewBox="0 0 32 32" aria-hidden="true" focusable="false">
      <defs>
        <linearGradient id="logo-g" x1="0" y1="0" x2="1" y2="1">
          <stop offset="0" stopColor="#4f3df5" />
          <stop offset="1" stopColor="#8f6bff" />
        </linearGradient>
      </defs>
      <rect width="32" height="32" rx="10" fill="url(#logo-g)" />
      <path d="M9.5 22.5 21 11" stroke="#fff" strokeWidth="3" strokeLinecap="round" />
      <circle cx="22" cy="10" r="3.2" fill="#fff" />
      <circle cx="9" cy="23" r="1.6" fill="#fff" opacity="0.6" />
    </svg>
  );
}
