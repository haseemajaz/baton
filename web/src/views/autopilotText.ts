import type { AutopilotOutcome } from "../api";

/** One plain label per outcome the autopilot can record for a run (also used by the review panel). */
export const OUTCOME_LABEL: Record<AutopilotOutcome, string> = {
  merged: "Merged by autopilot",
  gate: "The gate did not pass",
  risky: "Tagged #security or #prod",
  denied: "Touches files that always need you",
  too_big: "Too big for auto-merge",
  capped: "Daily auto-merge cap reached",
  not_approved: "The reviewer did not approve",
  review_failed: "The review could not be done",
  waiting: "Waiting",
  merge_failed: "The merge did not go through",
  needs_confirmation: "Waiting for your confirmation of the production line",
};

/** "merged" is the only good outcome; everything else leaves the run in review for the owner. */
export const outcomeStatus = (o: AutopilotOutcome): "ok" | "failing" | "unset" => (o === "merged" ? "ok" : o === "waiting" || o === "capped" || o === "needs_confirmation" ? "unset" : "failing");
