import { expect, test, type Page } from "@playwright/test";

// Routines (T-45) in mock mode: the list with last runs and report text, create, edit, pause, run now,
// delete, the passkey refusal, the Work note, and the daily digest switch on the Telegram card.

const LOCAL = "/?mock=1#/routines";
const SERVER = "/?mock=1&role=server&session=1";
const TG_TOKEN = "123456789:AAAbbbCCCdddEEEfffGGGhhhIIIjjjKKKlll";

const card = (page: Page, name: string) => page.getByTestId("routine").filter({ has: page.getByRole("heading", { name, exact: true }) });

test("Routines: list with schedule, caps, last runs and the report text", async ({ page }) => {
  await page.goto(LOCAL);
  await expect(page.getByRole("heading", { name: "Routines", level: 1 })).toBeVisible();
  await expect(page.getByTestId("routine")).toHaveCount(3);

  const weekly = card(page, "Weekly research");
  await expect(weekly).toContainText("trading-bot");
  await expect(weekly).toContainText("Saturdays at 10:00");
  await expect(weekly).toContainText("caps $3.00/run, $6.00/day");
  await weekly.getByTestId("routine-run").first().locator("summary").click();
  await expect(weekly.getByTestId("routine-result")).toContainText("The demo account closed the week flat");

  const planner = card(page, "Backlog planner");
  await expect(planner).toContainText("hourly, 06:15 to 23:15");
  await expect(planner).toContainText("keeps 3 ready, at most 2 new per run");
  await expect(planner.getByTestId("routine-run").first()).toContainText("filed: Add retry to the export");

  // the built-in digest: paused in a local Baton, cannot be edited or deleted
  const digest = card(page, "Daily digest");
  await expect(digest.getByTestId("routine-paused")).toBeVisible();
  await expect(digest.getByRole("button", { name: "Edit" })).toBeVisible();
  await expect(digest.getByRole("button", { name: "Delete Daily digest" })).toHaveCount(0);
  // no passkey note without a login
  await expect(page.getByTestId("routine-passkey-note")).toHaveCount(0);
});

test("Routines: create, edit, pause, run now and delete", async ({ page }) => {
  await page.goto(LOCAL);
  await page.getByRole("button", { name: "New routine" }).click();
  const form = page.getByTestId("routine-form");
  await form.getByLabel("Name").fill("Dependency report");
  await form.getByLabel("Project").selectOption({ label: "alpha" });
  await form.getByLabel("Repeats").selectOption("daily");
  await form.locator('input[type="time"]').first().fill("07:30");
  await form.getByLabel("Instructions").fill("List outdated dependencies.");
  await form.getByRole("button", { name: "Create routine" }).click();

  const mine = card(page, "Dependency report");
  await expect(mine).toContainText("daily at 07:30");
  await expect(mine).toContainText("No run yet.");

  // edit: switch to a plan
  await mine.getByRole("button", { name: "Edit" }).click();
  await page.getByTestId("routine-form").getByLabel("Kind").selectOption("plan");
  await page.getByTestId("routine-form").getByRole("spinbutton", { name: "Keep ready" }).fill("4");
  await page.getByTestId("routine-form").getByRole("button", { name: "Save" }).click();
  await expect(mine).toContainText("keeps 4 ready, at most 2 new per run");

  // run now: running, then done with a text
  await mine.getByRole("button", { name: "Run now" }).click();
  await expect(mine.getByTestId("routine-run").first()).toHaveAttribute("data-state", "running");
  await expect(mine.getByTestId("routine-run").first()).toHaveAttribute("data-state", "done", { timeout: 10_000 });
  await mine.getByTestId("routine-run").first().locator("summary").click();
  await expect(mine.getByTestId("routine-result")).toContainText("Queue was full.");

  // pause and resume
  await mine.getByRole("button", { name: "Pause" }).click();
  await expect(mine.getByTestId("routine-paused")).toBeVisible();
  await mine.getByRole("button", { name: "Resume" }).click();
  await expect(mine.getByTestId("routine-paused")).toHaveCount(0);

  // delete asks first
  await mine.getByRole("button", { name: "Delete Dependency report" }).click();
  const dialog = page.getByRole("dialog", { name: "Delete Dependency report?" });
  await expect(dialog).toContainText("tasks it filed stay");
  await dialog.getByRole("button", { name: "Delete routine" }).click();
  await expect(page.getByTestId("routine")).toHaveCount(3);
});

test("Routines: an hourly window needs its end time", async ({ page }) => {
  await page.goto(LOCAL);
  await page.getByRole("button", { name: "New routine" }).click();
  const form = page.getByTestId("routine-form");
  await form.getByLabel("Name").fill("Hourly without end");
  await form.getByLabel("Project").selectOption({ label: "alpha" });
  await form.getByLabel("Repeats").selectOption("hourly");
  await form.locator('input[type="time"]').nth(1).fill("");
  await form.getByRole("button", { name: "Create routine" }).click();
  // the browser's own required check stops an empty end time before the server is asked
  expect(await form.locator('input[type="time"]').nth(1).evaluate((el: HTMLInputElement) => el.validationMessage)).not.toBe("");
  await expect(page.getByTestId("routine")).toHaveCount(3);
});

test("Routines: a Work project is marked as kept out of Telegram", async ({ page }) => {
  await page.goto(LOCAL);
  await page.getByRole("button", { name: "New routine" }).click();
  const form = page.getByTestId("routine-form");
  await form.getByLabel("Name").fill("Shop report");
  await form.getByLabel("Project").selectOption({ label: "shop" });
  await expect(form).toContainText("nothing about it is sent to Telegram");
  await form.locator('input[type="time"]').first().fill("09:00");
  await form.getByRole("button", { name: "Create routine" }).click();
  await expect(card(page, "Shop report")).toContainText("not sent to Telegram");
});

test("Routines (server role): changes need a passkey session, run now does not", async ({ page }) => {
  await page.goto(`${SERVER}&routines=nopasskey#/routines`);
  await expect(page.getByTestId("routine-passkey-note")).toContainText("needs a session signed in with a passkey");
  // the digest is on by default on the server
  await expect(card(page, "Daily digest").getByTestId("routine-paused")).toHaveCount(0);
  await expect(card(page, "Daily digest")).toContainText("daily at 20:00");

  await card(page, "Weekly research").getByRole("button", { name: "Pause" }).click();
  await expect(card(page, "Weekly research").getByRole("alert")).toContainText("needs a session signed in with a passkey");
  await expect(card(page, "Weekly research").getByTestId("routine-paused")).toHaveCount(0);

  await page.getByRole("button", { name: "New routine" }).click();
  const form = page.getByTestId("routine-form");
  await form.getByLabel("Name").fill("Refused");
  await form.getByLabel("Project").selectOption({ label: "alpha" });
  await form.getByRole("button", { name: "Create routine" }).click();
  await expect(form.getByRole("alert")).toContainText("needs a session signed in with a passkey");
  await form.getByRole("button", { name: "Cancel" }).click();

  // Run now is not a change of the routine
  await card(page, "Weekly research").getByRole("button", { name: "Run now" }).click();
  await expect(card(page, "Weekly research").getByTestId("routine-run").first()).toHaveAttribute("data-state", "done", { timeout: 10_000 });
});

test("Telegram card: the daily digest switch", async ({ page }) => {
  await page.goto(`${SERVER}&fresh=1#/settings`);
  const tg = page.getByRole("article", { name: "telegram connector" });
  await tg.getByTestId("secret-input").fill(TG_TOKEN);
  await tg.getByTestId("secret-save").click();
  await tg.getByRole("button", { name: "Find my chat ID" }).click();
  await tg.getByRole("button", { name: "I sent it, find my chat" }).click();
  await tg.getByRole("button", { name: "Use chat Owner @owner" }).click();

  const sw = tg.getByTestId("telegram-digest-switch");
  await expect(tg.getByTestId("telegram-digest")).toContainText("Send the daily digest at 20:00");
  await expect(sw).toBeChecked();
  await sw.uncheck();
  await expect(sw).not.toBeChecked();
  // the Routines view shows the same state
  await page.evaluate(() => (window.location.hash = "#/routines"));
  await expect(card(page, "Daily digest").getByTestId("routine-paused")).toBeVisible();
  await page.evaluate(() => (window.location.hash = "#/settings"));
  await expect(page.getByRole("article", { name: "telegram connector" }).getByTestId("telegram-digest-switch")).not.toBeChecked();
  await page.getByRole("article", { name: "telegram connector" }).getByTestId("telegram-digest-switch").check();
  await expect(page.getByRole("article", { name: "telegram connector" }).getByTestId("telegram-digest-switch")).toBeChecked();
});

test("Routines: the built-in digest can only change its time", async ({ page }) => {
  await page.goto(`${SERVER}#/routines`);
  const digest = card(page, "Daily digest");
  await digest.getByRole("button", { name: "Edit" }).click();
  const form = page.getByTestId("routine-form");
  await expect(form.getByLabel("Name")).toHaveCount(0);
  await expect(form.getByLabel("Kind")).toHaveCount(0);
  await form.locator('input[type="time"]').fill("21:30");
  await form.getByRole("button", { name: "Save" }).click();
  await expect(digest).toContainText("daily at 21:30");
  await expect(page.getByTestId("routine-form")).toHaveCount(0);
});

test("Routines: a project with held agents is said to run the routine anyway", async ({ page }) => {
  await page.goto(`${SERVER}#/routines`);
  await page.getByRole("button", { name: "New routine" }).click();
  const form = page.getByTestId("routine-form");
  await form.getByLabel("Project").selectOption({ label: "held-project" });
  await expect(form.getByTestId("routine-held-note")).toContainText("Agents held for this project: this report runs anyway");
  await form.getByLabel("Kind").selectOption("plan");
  await expect(form.getByTestId("routine-held-note")).toContainText("this plan runs anyway");
  await expect(form.getByTestId("routine-held-note")).toContainText("tasks it files still wait");
  await form.getByRole("combobox", { name: /^Project/ }).selectOption({ label: "alpha" });
  await expect(form.getByTestId("routine-held-note")).toHaveCount(0);
  // a plan limits the size of the tasks it files, m unless changed
  await expect(form.getByLabel("Largest task size")).toHaveValue("m");
});

test("Routines: Run now with no free agent slot says so", async ({ page }) => {
  await page.goto(`${LOCAL}`.replace("?mock=1", "?mock=1&routines=busy"));
  const weekly = card(page, "Weekly research");
  await weekly.getByRole("button", { name: "Run now" }).click();
  await expect(weekly.getByRole("alert")).toContainText("no free agent slot");
  await expect(weekly.getByTestId("routine-run").first()).toHaveAttribute("data-state", "skipped");
});

test("Routines: the nav entry exists, and a satellite has none", async ({ page }) => {
  await page.goto("/?mock=1#/autopilot");
  await expect(page.getByRole("navigation", { name: "Automation" }).getByRole("link", { name: "Routines" })).toBeVisible();
  await page.goto("/?mock=1&sat=1#/autopilot");
  await expect(page.getByRole("navigation", { name: "Sections" }).getByRole("link", { name: "Projects" })).toBeVisible();
  await expect(page.getByRole("navigation", { name: "Automation" }).getByRole("link", { name: "Routines" })).toHaveCount(0);
});

test("Routines: spread planners that share a start time (T-72)", async ({ page }) => {
  await page.goto("/?mock=1&routines=crowded#/routines");
  await expect(page.getByTestId("routine")).toHaveCount(6);
  await page.getByRole("button", { name: "Spread start times" }).click();
  await expect(page.getByTestId("routine-spread-preview").locator("li")).toHaveCount(2);
  await expect(page.getByTestId("routine-spread-preview")).toContainText("Autopilot plan: trading-bot: 08:00 → 06:00");
  await page.getByRole("button", { name: "Move 2 routine(s)" }).click();
  await expect(card(page, "Autopilot plan: trading-bot")).toContainText("daily at 06:00");
  await expect(card(page, "Autopilot plan: alpha")).toContainText("daily at 08:00");
  // nothing left to spread: the button is gone
  await expect(page.getByRole("button", { name: "Spread start times" })).toHaveCount(0);
});

test("Routines: no spread button when every planner has its own time", async ({ page }) => {
  await page.goto(LOCAL);
  await expect(page.getByTestId("routine")).toHaveCount(3);
  await expect(page.getByRole("button", { name: "Spread start times" })).toHaveCount(0);
});
