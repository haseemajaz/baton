import type { ProjectStatus } from "../api";

const LABEL: Record<ProjectStatus, string> = {
  working: "Working",
  review: "Needs review",
  idle: "Idle",
};

export function StatusPill({ status }: { status: ProjectStatus }) {
  return (
    <span className="pill" data-status={status}>
      {LABEL[status]}
    </span>
  );
}
