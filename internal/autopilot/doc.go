// Package autopilot lets Baton land finished runs without the owner's click, per project and only
// where he opted in with a passkey session (T-51): an independent review agent judges the diff,
// and only an "approve" with every other gate green merges through the same code as the Merge
// button. See "Autopilot (T-51)" in the orchestrator design spec. Nothing here deploys, and a
// work project is never covered.
package autopilot
