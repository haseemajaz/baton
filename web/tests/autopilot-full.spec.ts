import { expect, test, type Page } from "@playwright/test";

// T-51: the Autopilot view in mock mode. Master switch, per-project auto-merge with the production
// line's second confirmation, deny rules shown as locked, Stop all and Resume, Revert, step-up,
// Telegram project creation, and the autopilot verdict in the review panel.

const URL = "/?mock=1&role=server&session=1#/autopilot";
const STEPUP_URL = "/?mock=1&role=server&session=1&stepup=1#/autopilot";
const NOPASSKEY_URL = "/?mock=1&role=server&session=1&nopasskey=1#/autopilot";

const card = (page: Page, project: string) => page.getByTestId("autopilot-project").filter({ has: page.getByRole("heading", { name: project, exact: true }) });

const confirm = async (page: Page, name: RegExp | string, button: string) => {
  const dlg = page.getByRole("dialog", { name });
  await dlg.getByRole("button", { name: button, exact: true }).click();
};

test("the Autopilot view needs the server role", async ({ page }) => {
  await page.goto("/?mock=1#/autopilot");
  await expect(page.getByRole("heading", { name: "Autopilot", level: 1 })).toBeVisible();
  await expect(page.getByText("The autopilot runs on the server")).toBeVisible();
});

test("master switch: pick projects, one confirmation names the effect, results per project, plan routine once", async ({ page }) => {
  await page.goto(URL);
  await expect(page.getByTestId("autopilot-status")).toHaveAttribute("data-state", "off");
  const master = page.getByTestId("autopilot-master");
  await expect(master.getByRole("button", { name: "Turn autopilot on", exact: true })).toBeDisabled();
  await master.getByLabel("Select baton", { exact: true }).check();
  await master.getByLabel("Select knowledge-base").check();
  await master.getByRole("button", { name: "Turn autopilot on for 2 projects" }).click();
  const dlg = page.getByRole("dialog", { name: "Let Baton work without you in 2 projects?" });
  await expect(dlg).toContainText("baton, knowledge-base");
  await expect(dlg).toContainText("passkey check");
  await dlg.getByRole("button", { name: "Turn autopilot on", exact: true }).click();
  const results = page.getByTestId("autopilot-results");
  await expect(results).toContainText("baton: done, plan routine created");
  await expect(results).toContainText("knowledge-base: done, plan routine created");
  await expect(page.getByTestId("autopilot-status")).toHaveAttribute("data-state", "on");
  await expect(card(page, "knowledge-base").getByTestId("autopilot-agents")).toHaveText("Agents allowed");
  // auto-merge is never turned on by the master switch
  await expect(card(page, "baton").getByTestId("autopilot-merge-state")).toHaveText("Auto-merge off");
  await expect(card(page, "knowledge-base").getByTestId("autopilot-merge-state")).toHaveText("Auto-merge off");
  // again: the routine already exists
  await master.getByLabel("Select baton", { exact: true }).check();
  await master.getByRole("button", { name: "Turn autopilot on for 1 project" }).click();
  await confirm(page, "Let Baton work without you in 1 project?", "Turn autopilot on");
  await expect(results).toContainText("plan routine already there");
});

test("auto-merge on a normal branch: one confirmation, limits kept, rules shown as locked, off needs no confirmation", async ({ page }) => {
  await page.goto(URL);
  const baton = card(page, "baton");
  await expect(baton.getByTestId("autopilot-base")).toHaveText("base: main");
  await expect(baton.getByTestId("autopilot-production")).toHaveCount(0);
  await baton.getByText("Rules and limits").click();
  const locked = baton.getByTestId("autopilot-defaults");
  for (const g of ["BACKLOG.md", "AGENTS.md", ".claude/", "migrations/", "go.sum", "Makefile"]) await expect(locked).toContainText(g);
  await expect(baton).toContainText("deletes or renames a test file");
  await baton.getByLabel("Extra deny globs").fill("docs/**\ninternal/secret/");
  await baton.getByLabel("Largest change in lines").fill("150");
  await baton.getByRole("button", { name: "Turn on auto-merge" }).click();
  const dlg = page.getByRole("dialog", { name: "Turn on auto-merge for baton?" });
  await expect(dlg).toContainText("separate review agent approves it");
  await expect(dlg).toContainText("Baton itself does not deploy");
  await expect(dlg.getByTestId("autopilot-production-confirm")).toHaveCount(0);
  await dlg.getByRole("button", { name: "Turn on auto-merge", exact: true }).click();
  await expect(baton.getByTestId("autopilot-merge-state")).toHaveText("Auto-merge on");
  await expect(baton.getByLabel("Largest change in lines")).toHaveValue("150");
  await expect(baton.getByLabel("Extra deny globs")).toHaveValue("docs/**\ninternal/secret/");
  await baton.getByRole("button", { name: "Turn off auto-merge" }).click();
  await expect(baton.getByTestId("autopilot-merge-state")).toHaveText("Auto-merge off");
});

test("a production line needs the second explicit sentence, naming the branch, and shows Your exception", async ({ page }) => {
  await page.goto(URL);
  const lead = card(page, "lead-engine");
  await expect(lead.getByTestId("autopilot-production")).toHaveText("Production line");
  await expect(lead.getByTestId("autopilot-base")).toHaveText("base: server-production-state");
  await lead.getByRole("button", { name: "Turn on auto-merge" }).click();
  const dlg = page.getByRole("dialog", { name: "Turn on auto-merge for lead-engine?" });
  const go = dlg.getByRole("button", { name: "Turn on auto-merge", exact: true });
  await expect(dlg.getByTestId("autopilot-production-confirm")).toContainText(
    "Baton may merge into server-production-state of lead-engine, the production line, without asking you",
  );
  await expect(go).toBeDisabled();
  await dlg.getByRole("checkbox").check();
  await expect(go).toBeEnabled();
  await go.click();
  await expect(lead.getByTestId("autopilot-merge-state")).toHaveText("Auto-merge on");
  await expect(lead.getByTestId("autopilot-production-ack")).toContainText("Your exception");
  await expect(lead.getByTestId("autopilot-production-ack")).toContainText("server-production-state of lead-engine");
  await expect(lead.getByTestId("autopilot-production-ack")).toContainText("confirmed by owner@example.com");
});

test("a base branch whose push runs a pipeline is a production line and says why", async ({ page }) => {
  await page.goto(URL);
  const c = card(page, "pipeline-demo");
  await expect(c.getByTestId("autopilot-base")).toHaveText("base: main");
  await expect(c.getByTestId("autopilot-production")).toHaveText("Production line");
  await expect(c.getByTestId("autopilot-deploy-ci")).toContainText(".forgejo/workflows/deploy.yml");
  await expect(c.getByTestId("autopilot-deploy-ci")).toContainText("may deploy");
  await expect(c.getByTestId("autopilot-ci-heuristic")).toContainText("cannot see a webhook");
  await c.getByRole("button", { name: "Turn on auto-merge" }).click();
  const dlg = page.getByRole("dialog", { name: "Turn on auto-merge for pipeline-demo?" });
  await expect(dlg.getByTestId("autopilot-production-confirm")).toContainText("Baton may merge into main of pipeline-demo, the production line, without asking you");
  await expect(dlg.getByRole("button", { name: "Turn on auto-merge", exact: true })).toBeDisabled();
});

test("the production flag can be set by the owner: main flagged production needs the sentence too", async ({ page }) => {
  await page.goto(URL);
  const baton = card(page, "baton");
  await baton.getByText("Rules and limits").click();
  await baton.getByLabel("Production line").selectOption("yes");
  await baton.getByRole("button", { name: "Turn on auto-merge" }).click();
  const dlg = page.getByRole("dialog", { name: "Turn on auto-merge for baton?" });
  await expect(dlg.getByTestId("autopilot-production-confirm")).toContainText("Baton may merge into main of baton, the production line, without asking you");
  await expect(dlg.getByRole("button", { name: "Turn on auto-merge", exact: true })).toBeDisabled();
});

test("a project whose agents are held cannot get auto-merge", async ({ page }) => {
  await page.goto(URL);
  const brain = card(page, "knowledge-base");
  await expect(brain.getByRole("button", { name: "Turn on auto-merge" })).toBeDisabled();
  await expect(brain).toContainText("Turn autopilot on for this project first.");
});

test("recent runs show the outcome and the reviewer's findings; an auto-merge can be reverted once", async ({ page }) => {
  await page.goto(URL);
  const baton = card(page, "baton");
  const rows = baton.getByTestId("autopilot-recent");
  await expect(rows).toHaveCount(3);
  await expect(rows.nth(0)).toHaveAttribute("data-outcome", "not_approved");
  await expect(rows.nth(0)).toContainText("The reviewer did not approve");
  await rows.nth(0).getByText("Why").click();
  await expect(rows.nth(0).getByLabel("Reviewer findings")).toContainText("ignores the context deadline");
  await expect(rows.nth(2)).toContainText("Touches files that always need you");
  const merged = rows.nth(1);
  await expect(merged).toContainText("Merged by autopilot");
  await expect(merged).toContainText("9f3c2ab710");
  await merged.getByRole("button", { name: "Revert", exact: true }).click();
  const dlg = page.getByRole("dialog", { name: "Revert T-8?" });
  await expect(dlg).toContainText("revert commit");
  await expect(dlg).toContainText("never forced");
  await expect(dlg).toContainText("Nothing is undeployed");
  await dlg.getByRole("button", { name: "Revert the merge" }).click();
  await expect(merged).toContainText("Merge reverted");
  await expect(merged).toContainText("reverted by owner@example.com");
  await expect(merged.getByRole("button", { name: "Revert", exact: true })).toHaveCount(0);
});

test("Stop all: one sentence, then stopped with a banner; resume needs a confirmation and brings it back", async ({ page }) => {
  await page.goto(URL);
  await page.getByTestId("autopilot-master").getByLabel("Select baton", { exact: true }).check();
  await page.getByRole("button", { name: "Turn autopilot on for 1 project" }).click();
  await confirm(page, "Let Baton work without you in 1 project?", "Turn autopilot on");
  await expect(page.getByTestId("autopilot-status")).toHaveAttribute("data-state", "on");
  await page.getByTestId("autopilot-status").getByRole("button", { name: "Stop all", exact: true }).click();
  const dlg = page.getByRole("dialog", { name: "Stop everything now?" });
  await expect(dlg).toContainText("Every running agent is cancelled");
  await expect(dlg).toContainText("resume with your passkey");
  await dlg.getByRole("button", { name: "Stop all", exact: true }).click();
  const status = page.getByTestId("autopilot-status");
  await expect(status).toHaveAttribute("data-state", "stopped");
  await expect(page.getByTestId("autopilot-stopped-note")).toContainText("Resuming needs your passkey");
  // nothing can be switched on while stopped
  await expect(page.getByRole("button", { name: "Turn autopilot on", exact: true })).toBeDisabled();
  await expect(card(page, "baton").getByRole("button", { name: "Turn on auto-merge" })).toBeDisabled();
  await status.getByRole("button", { name: "Resume autopilot" }).click();
  await confirm(page, "Resume the autopilot?", "Resume");
  await expect(status).toHaveAttribute("data-state", "on");
  await expect(page.getByTestId("autopilot-stopped-note")).toHaveCount(0);
});

test("Turn everything off needs only a confirmation and holds every project", async ({ page }) => {
  await page.goto(URL);
  await page.getByTestId("autopilot-master").getByLabel("Select baton", { exact: true }).check();
  await page.getByRole("button", { name: "Turn autopilot on for 1 project" }).click();
  await confirm(page, "Let Baton work without you in 1 project?", "Turn autopilot on");
  await page.getByRole("button", { name: "Turn everything off" }).click();
  const dlg = page.getByRole("dialog", { name: "Turn the autopilot off everywhere?" });
  await expect(dlg).toContainText("Agents are held in every project");
  await dlg.getByRole("button", { name: "Turn everything off" }).click();
  await expect(page.getByTestId("autopilot-status")).toHaveAttribute("data-state", "off");
  await expect(card(page, "baton").getByTestId("autopilot-agents")).toHaveText("Agents held");
});

test("step-up: a switch from a session without a recent passkey check asks for the passkey and then goes through", async ({ page }) => {
  await page.goto(STEPUP_URL);
  const baton = card(page, "baton");
  await baton.getByRole("button", { name: "Turn on auto-merge" }).click();
  await confirm(page, "Turn on auto-merge for baton?", "Turn on auto-merge");
  await expect(baton.getByTestId("autopilot-merge-state")).toHaveText("Auto-merge on");
  expect(await page.evaluate(() => (window as unknown as { __stepUps?: number }).__stepUps)).toBe(1);
  // the check is valid for a while: the next switch does not ask again
  await page.getByTestId("autopilot-master").getByLabel("Select baton", { exact: true }).check();
  await page.getByRole("button", { name: "Turn autopilot on for 1 project" }).click();
  await confirm(page, "Let Baton work without you in 1 project?", "Turn autopilot on");
  await expect(page.getByTestId("autopilot-status")).toHaveAttribute("data-state", "on");
  expect(await page.evaluate(() => (window as unknown as { __stepUps?: number }).__stepUps)).toBe(1);
});

test("a session without a passkey is refused with the reason, and nothing changes", async ({ page }) => {
  await page.goto(NOPASSKEY_URL);
  await page.getByTestId("autopilot-master").getByLabel("Select baton", { exact: true }).check();
  await page.getByRole("button", { name: "Turn autopilot on for 1 project" }).click();
  const dlg = page.getByRole("dialog", { name: "Let Baton work without you in 1 project?" });
  await dlg.getByRole("button", { name: "Turn autopilot on", exact: true }).click();
  await expect(dlg).toContainText("signed in with a passkey");
  await dlg.getByRole("button", { name: "Cancel" }).click();
  await expect(page.getByTestId("autopilot-status")).toHaveAttribute("data-state", "off");
  // turning things off still works without a passkey
  await page.getByRole("button", { name: "Turn everything off" }).click();
  await confirm(page, "Turn the autopilot off everywhere?", "Turn everything off");
  await expect(page.getByTestId("autopilot-status")).toHaveAttribute("data-state", "off");
});

test("Telegram may create projects: off by default, on needs a confirmation, off needs none", async ({ page }) => {
  await page.goto(URL);
  const tg = page.getByTestId("autopilot-telegram-create");
  await expect(page.getByTestId("autopilot-telegram-create-state")).toHaveText("Off");
  await expect(tg).toContainText("0 / 3");
  await tg.getByLabel("Projects created from Telegram per day").fill("2");
  await tg.getByRole("button", { name: "Turn on", exact: true }).click();
  const dlg = page.getByRole("dialog", { name: "Let Telegram create projects?" });
  await expect(dlg).toContainText("up to 2 new projects a day");
  await expect(dlg).toContainText("passkey check");
  await dlg.getByRole("button", { name: "Turn on", exact: true }).click();
  await expect(page.getByTestId("autopilot-telegram-create-state")).toHaveText("On");
  await expect(tg).toContainText("/ 2");
  await tg.getByRole("button", { name: "Turn off", exact: true }).click();
  await expect(page.getByTestId("autopilot-telegram-create-state")).toHaveText("Off");
});

test("the review panel shows what the autopilot decided and the reviewer's findings as text", async ({ page }) => {
  await page.goto("/?mock=1#/board?project=log-viewer");
  await page.getByRole("region", { name: "In review" }).getByRole("button", { name: "Search by device and user" }).click();
  await page.getByTestId("item-detail").getByRole("button", { name: /Review/ }).click();
  const panel = page.getByTestId("review-panel");
  const ap = panel.getByTestId("review-autopilot");
  await expect(ap).toHaveAttribute("data-outcome", "not_approved");
  await expect(ap).toContainText("The reviewer did not approve");
  await expect(ap.getByTestId("review-autopilot-findings")).toContainText("500-line cap is applied after the filter");
  await expect(ap).toContainText("never acted on");
});

test("Autopilot is in the navigation", async ({ page }) => {
  await page.goto("/?mock=1&role=server&session=1#/network");
  await page.getByRole("link", { name: "Autopilot" }).first().click();
  await expect(page.getByRole("heading", { name: "Autopilot", level: 1 })).toBeVisible();
});
