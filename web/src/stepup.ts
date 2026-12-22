// Step-up (T-51): the switches that give Baton authority (autopilot on, auto-merge on, Telegram may
// create projects, resume after Stop all) need a passkey assertion from the last five minutes, not
// just a session that was born from a passkey. The server answers 403 "step-up: ..." and this
// helper asks the browser for a passkey, stamps the session and repeats the call once.

import { api, ApiError } from "./api";
import { mockEnabled } from "./mock";
import { getAssertion } from "./webauthn";

export const needsStepUp = (e: unknown): boolean => e instanceof ApiError && e.status === 403 && e.message.startsWith("step-up:");

/** One passkey check for the current session. Throws when the prompt is dismissed or refused. */
export async function stepUp(): Promise<void> {
  const options = await api.stepUpBegin();
  if (mockEnabled) {
    // no authenticator in the mock: the mock server stamps the session
    await api.stepUpFinish({ id: "mock" });
    return;
  }
  const assertion = await getAssertion(options);
  if (!assertion) throw new Error("The passkey check was cancelled; nothing was changed.");
  await api.stepUpFinish(assertion);
}

/** Run fn; when the server asks for a fresh passkey check, do it (onPrompt tells the UI) and run fn again. */
export async function withStepUp<T>(fn: () => Promise<T>, onPrompt?: (asking: boolean) => void): Promise<T> {
  try {
    return await fn();
  } catch (e) {
    if (!needsStepUp(e)) throw e;
  }
  onPrompt?.(true);
  try {
    await stepUp();
  } finally {
    onPrompt?.(false);
  }
  return fn();
}
